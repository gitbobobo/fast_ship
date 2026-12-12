// Package codestats 对代码仓做裸克隆 + scc 统计 + 近 30 天逐日增删。
//
// 不变量：
//   - 凭证只经 GIT_CONFIG_* 环境变量进入 git，绝不写进 .git/config，也绝不出
//     现在命令行参数（ps 可见）。
//   - 仅当默认分支 HEAD 变化、或调用方声明的已落库统计 SHA（Spec.KnownStatsSHA）
//     与远端 HEAD 不一致时才重算统计；两者都一致时只做 ls-remote + 本地
//     rev-parse 比较，不做 fetch。
//   - 统计缓存（cache.go）是裸仓内可丢弃副本：命中同 HEAD 零重算（覆盖落库
//     失败重试），小幅提交走增量（只重算变更文件/区间），任何损坏静默回落
//     全量；check-attr 有批次失败的部分不落缓存。
//   - git 子进程在独立进程组里跑，超时按组 SIGKILL（git_unix.go），容器里
//     不留孤儿孙进程；Dockerfile 侧另由 tini 作 PID 1 收割。
//   - 本包不接触任何加密/凭证来源；调用方按集成凭证拼好 Spec 传入。
//
// scc processor 是包级全局状态，整段调用经 sccMu 串行化；采集轮在服务层
// 串行驱动，同一仓库不会被并发 Sync。
package codestats

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Spec 一次采集目标。CloneURL 与 Header 由调用方按集成凭证拼好；
// 本包不接触任何加密/凭证来源，也不得把 Header 写进任何仓库配置。
type Spec struct {
	RepoKey     string // 目录名用：<integrationID>/<owner>/<repo>（小写）
	CloneURL    string // 例 https://github.com/owner/repo.git
	HeaderName  string // 例 "Authorization"
	HeaderValue string // 例 "Basic xxx" / "token xxx"；空串 = 无凭证（本地测试）
	// CACertPEM 集成配的自定义 CA（PEM）；空串 = 用系统 CA。git 只认文件
	// 路径，Sync 内落成临时文件并经 GIT_SSL_CAINFO 传给本轮所有 git 调用。
	CACertPEM string
	// KnownStatsSHA 调用方已落库的统计对应提交（库里 stats_sha）。与远端 HEAD
	// 一致且本地 ref 也已到远端时整段跳过；不一致则即使本地 ref 已是最新也
	// 重算——fetch 推进了 ref 但统计没落库的窗口（进程被杀、写库失败）靠它自愈，
	// 否则旧快照会一直被当成最新结果。
	KnownStatsSHA string
}

// Language 一门语言的代码量明细（scc 结果原样，Files 是文件数）。
type Language struct {
	Name    string `json:"name"`
	Code    int64  `json:"code"`
	Comment int64  `json:"comment"`
	Blank   int64  `json:"blank"`
	Files   int    `json:"files"`
}

// DailyChange 一天的增删行数（物理行：含注释与空行；UTC 日）。
type DailyChange struct {
	Date      string `json:"date"`
	Additions int64  `json:"additions"`
	Deletions int64  `json:"deletions"`
}

// Result 一次成功统计的完整产出。
type Result struct {
	DefaultBranch string
	HeadSHA       string
	Languages     []Language
	CodeLines     int64
	Daily         []DailyChange // 固定 WindowDays 条（含今天，UTC），可直接覆盖落库
	SizeBytes     int64
}

// SyncOutcome 一次 Sync 的结果：HeadChanged=false 时 Result 为 nil（统计未重算）。
type SyncOutcome struct {
	Cloned      bool
	HeadChanged bool
	Result      *Result
}

var (
	ErrRepoTooLarge = errors.New("codestats: 仓库过大")
	ErrNoGit        = errors.New("codestats: 未找到 git 可执行文件")
)

// Options 采集器配置；零值字段取默认。
type Options struct {
	RootDir      string // 例 <data>/repos
	MaxRepoBytes int64  // 默认 2<<30
	WindowDays   int    // 默认 30
	Now          func() time.Time
	// GitRun 可注入的 git 调用（测试用假实现）；nil 时走 os/exec。
	GitRun func(ctx context.Context, dir string, env []string, args ...string) (stdout []byte, err error)
}

// Collector 按仓库串行采集；实例无状态，可长期持有。
type Collector struct {
	opts Options
	// stdinGit 需要 stdin 的 git 调用（update-index --index-info、
	// cat-file --batch-check）：只在默认 runner 下可用。注入的 GitRun 契约
	// 不带 stdin，此时置空，增量路径整体回落全量，保证假实现兼容。
	stdinGit func(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error)
}

// New 组装采集器并填默认值。RootDir 一律绝对化：git 的工作目录与目标路径
// 都基于它，相对路径（默认配置的 ./data/fast_ship.db 推出 data/repos）会让
// git 在 RootDir 下再套一层，克隆落到 data/repos/data/repos/...，后续
// rev-parse 与清理都找不到。
func New(opts Options) *Collector {
	if opts.MaxRepoBytes <= 0 {
		opts.MaxRepoBytes = 2 << 30
	}
	if opts.WindowDays <= 0 {
		opts.WindowDays = 30
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	c := &Collector{opts: opts}
	if c.opts.GitRun == nil {
		c.opts.GitRun = runGit
		c.stdinGit = runGitWithStdin
	}
	if abs, err := filepath.Abs(c.opts.RootDir); err == nil {
		c.opts.RootDir = abs
	}
	return c
}

// Sync 幂等：目录不存在则克隆；已存在则仅当远端 HEAD 变化时 fetch 并重算
// 统计与 WindowDays 天 numstat。git 不可用返回 ErrNoGit（可 errors.Is 判定，
// 经默认 runGit 从 exec 错误收敛）；仓库超过 MaxRepoBytes 删掉克隆并返回
// ErrRepoTooLarge。其余错误一律带面向用户的中文短句。
func (c *Collector) Sync(ctx context.Context, spec Spec) (SyncOutcome, error) {
	if err := spec.validate(); err != nil {
		return SyncOutcome{}, err
	}
	if c.opts.RootDir == "" {
		return SyncOutcome{}, errors.New("codestats: 未配置克隆根目录")
	}

	dir := filepath.Join(c.opts.RootDir, spec.RepoKey+".git")
	envAuth := gitEnvAuth(spec)
	caEnvVars, caCleanup, err := caEnv(spec)
	if err != nil {
		return SyncOutcome{}, fmt.Errorf("写入集成 CA 证书失败: %w", err)
	}
	defer caCleanup()
	envAuth = append(envAuth, caEnvVars...)

	// 远端默认分支与 HEAD：一次 ls-remote 拿齐（--symref 解析 HEAD 指向）。
	branch, remoteSHA, err := c.remoteHead(ctx, spec.CloneURL, envAuth)
	if err != nil {
		return SyncOutcome{}, fmt.Errorf("解析默认分支失败: %w", err)
	}

	cloned := false
	if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
		cloned = true
		if err := c.cloneBare(ctx, spec.CloneURL, branch, dir, envAuth); err != nil {
			return SyncOutcome{}, fmt.Errorf("克隆仓库失败: %w", err)
		}
	}

	// 已有克隆：本地分支与远端 HEAD 一致，且调用方已落库的统计就是这个
	// 提交，才算未变化、整段跳过（不 fetch）。
	if !cloned && spec.KnownStatsSHA == remoteSHA &&
		c.revParseSilent(ctx, dir, "refs/heads/"+branch) == remoteSHA {
		return SyncOutcome{Cloned: false, HeadChanged: false, Result: nil}, nil
	}
	if !cloned {
		if _, err := c.git(ctx, dir, envAuth, "fetch", "--no-tags", "origin",
			"+refs/heads/"+branch+":refs/heads/"+branch); err != nil {
			return SyncOutcome{}, fmt.Errorf("拉取更新失败: %w", err)
		}
	}

	sha := c.revParseSilent(ctx, dir, "refs/heads/"+branch)
	if sha == "" {
		return SyncOutcome{Cloned: cloned}, fmt.Errorf("解析本地 HEAD 失败: %s", branch)
	}

	// 体积闸门：count-objects -v 的 size+size-pack（KiB）。超限删掉克隆，
	// 让磁盘不被无人统计的仓库占住。
	sizeBytes, err := c.dirSizeBytes(ctx, dir)
	if err != nil {
		return SyncOutcome{Cloned: cloned}, fmt.Errorf("统计仓库体积失败: %w", err)
	}
	if sizeBytes > c.opts.MaxRepoBytes {
		_ = c.Remove(spec.RepoKey)
		return SyncOutcome{Cloned: cloned}, fmt.Errorf("仓库 %.0f MB 超过 %.0f MB 上限，已跳过: %w",
			float64(sizeBytes)/(1<<20), float64(c.opts.MaxRepoBytes)/(1<<20), ErrRepoTooLarge)
	}

	// 读缓存：两半任一无效都静默回落全量；命中则免全树导出与全历史扫描。
	cache := loadRepoCache(dir)

	cc, err := c.countCode(ctx, dir, sha, cache)
	if err != nil {
		return SyncOutcome{Cloned: cloned}, err
	}
	daily, dailyUpdated, _, err := c.dailyChanges(ctx, dir, sha, cache)
	if err != nil {
		return SyncOutcome{Cloned: cloned}, fmt.Errorf("统计逐日变更失败: %w", err)
	}

	// 只把本轮新产出且完整的部分写进缓存：checkAttrs 有批次失败的部分不落
	// 缓存，避免把不完整的排除口径固化；两半都纯命中缓存时跳过写盘。
	cacheDirty := false
	if cc.Complete && !cc.CacheHit {
		cache.Code = codeCache{Valid: true, HeadSHA: sha, Files: cc.Files}
		cacheDirty = true
	}
	if dailyUpdated != nil {
		cache.Daily = *dailyUpdated
		cacheDirty = true
	}
	if cacheDirty {
		storeRepoCache(dir, cache)
	}

	return SyncOutcome{
		Cloned:      cloned,
		HeadChanged: true,
		Result: &Result{
			DefaultBranch: branch,
			HeadSHA:       sha,
			Languages:     cc.Languages,
			CodeLines:     cc.CodeLines,
			Daily:         daily,
			SizeBytes:     sizeBytes,
		},
	}, nil
}

// Remove 删除某个 RepoKey 的克隆（幂等），并清理变空的祖先目录
// （integrationID / owner 层级）。
func (c *Collector) Remove(repoKey string) error {
	if err := validateRepoKey(repoKey); err != nil {
		return err
	}
	dir := filepath.Join(c.opts.RootDir, repoKey+".git")
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("codestats: 删除克隆目录失败: %w", err)
	}
	// 祖先目录逐级上溯到 RootDir 为止，空则删（多删一个空目录无副作用）。
	root := filepath.Clean(c.opts.RootDir)
	for parent := filepath.Dir(dir); parent != root && strings.HasPrefix(parent, root+string(filepath.Separator)); parent = filepath.Dir(parent) {
		if err := os.Remove(parent); err != nil {
			break // 非空即停
		}
	}
	return nil
}

// List 返回 RootDir 下现存的 RepoKey（三层 <integration>/<owner>/<repo>.git）；
// 行走时顺手清掉没有任何克隆的空祖先目录。
func (c *Collector) List() ([]string, error) {
	root := filepath.Clean(c.opts.RootDir)
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("codestats: 枚举克隆目录失败: %w", err)
	}
	var keys []string
	for _, integ := range entries {
		if !integ.IsDir() {
			continue
		}
		integDir := filepath.Join(root, integ.Name())
		owners, err := os.ReadDir(integDir)
		if err != nil {
			continue
		}
		for _, owner := range owners {
			if !owner.IsDir() {
				continue
			}
			ownerDir := filepath.Join(integDir, owner.Name())
			repos, err := os.ReadDir(ownerDir)
			if err != nil {
				continue
			}
			for _, repo := range repos {
				if !repo.IsDir() || !strings.HasSuffix(repo.Name(), ".git") {
					continue
				}
				keys = append(keys, path.Join(integ.Name(), owner.Name(), strings.TrimSuffix(repo.Name(), ".git")))
			}
			c.removeDirIfEmpty(ownerDir)
		}
		c.removeDirIfEmpty(integDir)
	}
	sort.Strings(keys)
	return keys, nil
}

// removeDirIfEmpty 目录为空则删除（清理空祖先目录；非空/失败静默跳过）。
func (c *Collector) removeDirIfEmpty(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > 0 {
		return
	}
	_ = os.Remove(dir)
}

// validate 校验 Spec 基本形状；RepoKey 的路径安全性单独交给 validateRepoKey。
func (s Spec) validate() error {
	if err := validateRepoKey(s.RepoKey); err != nil {
		return err
	}
	if s.CloneURL == "" {
		return errors.New("codestats: 缺少克隆地址")
	}
	return nil
}

// validateRepoKey RepoKey 是文件系统相对路径的来源，段必须非空且不含
// ..（防御脏数据把克隆写到克隆根之外）。
func validateRepoKey(repoKey string) error {
	if repoKey == "" {
		return errors.New("codestats: 缺少仓库键")
	}
	for _, seg := range strings.Split(repoKey, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("codestats: 仓库键不合法: %q", repoKey)
		}
	}
	return nil
}

// git 统一入口：可注入假实现或走 os/exec。
func (c *Collector) git(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	return c.opts.GitRun(ctx, dir, env, args...)
}

// remoteHead 解析默认分支名与 HEAD SHA：`git ls-remote --symref <url> HEAD`
// 首行 `ref: refs/heads/<branch>\tHEAD`，次行 `<sha>\tHEAD`。
func (c *Collector) remoteHead(ctx context.Context, cloneURL string, env []string) (branch, sha string, err error) {
	out, err := c.git(ctx, "", env, "ls-remote", "--symref", cloneURL, "HEAD")
	if err != nil {
		return "", "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimRight(line, "\r")
		if after, ok := strings.CutPrefix(line, "ref: "); ok {
			if fields := strings.Fields(after); len(fields) > 0 && strings.HasPrefix(fields[0], "refs/heads/") {
				branch = strings.TrimPrefix(fields[0], "refs/heads/")
			}
			continue
		}
		if fields := strings.Fields(line); len(fields) == 2 && fields[1] == "HEAD" && isCommitSHA(fields[0]) {
			sha = fields[0]
		}
	}
	if branch == "" || sha == "" {
		return "", "", errors.New("响应中缺少 HEAD 指向或 SHA")
	}
	return branch, sha, nil
}

// cloneBare 建裸克隆：只跟默认分支（--single-branch --branch），目录名固定
// <RootDir>/<repoKey>.git。
func (c *Collector) cloneBare(ctx context.Context, cloneURL, branch, dir string, env []string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return fmt.Errorf("codestats: 创建克隆目录失败: %w", err)
	}
	_, err := c.git(ctx, c.opts.RootDir, env,
		"clone", "--bare", "--single-branch", "--branch", branch, cloneURL, dir)
	return err
}

// revParseSilent 解析指定 ref；ref 缺失（默认分支切换过）返回空串不打错。
func (c *Collector) revParseSilent(ctx context.Context, dir, ref string) string {
	out, err := c.git(ctx, dir, gitEnvPlain(), "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// dirSizeBytes 用 `git count-objects -v` 的 size + size-pack（KiB）估算裸克隆
// 体积：两个数字覆盖松散对象与打包对象，代价是一次本地调用（不遍历目录）。
func (c *Collector) dirSizeBytes(ctx context.Context, dir string) (int64, error) {
	out, err := c.git(ctx, dir, gitEnvPlain(), "count-objects", "-v")
	if err != nil {
		return 0, err
	}
	var kib int64
	for _, line := range strings.Split(string(out), "\n") {
		name, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		name = strings.TrimSpace(name)
		if name != "size" && name != "size-pack" {
			continue
		}
		if n, perr := strconv.ParseInt(strings.TrimSpace(value), 10, 64); perr == nil {
			kib += n
		}
	}
	return kib * 1024, nil
}

// codeCount 一次代码量统计的完整产出：单文件明细（hex 键，供缓存）、聚合
// 语言与总行数，以及本轮排除判定是否完整（checkAttrs 无批次失败）。
type codeCount struct {
	Files     map[string]cachedFileStat
	Languages []Language
	CodeLines int64
	Complete  bool
	CacheHit  bool
}

// 增量统计闸门：变更路径数或待计数 blob 总字节超限即回落全量，保证增量
// 这条快路径的代价有上界（两个阈值都远小于 musiver 型仓库的小时增量）。
const (
	incrementalMaxChangedPaths = 2000
	incrementalMaxBlobBytes    = 64 << 20
)

// countCode 统计指定提交的代码量，三条路径同口径（共用 countFileStats 扫描
// 与 aggregateFiles 聚合）：
//  1. 缓存命中（同 HEAD 且有效）：零重算直接聚合，覆盖「统计已算好但上一轮
//     落库失败」的重试窗口——缓存是可丢弃副本，不依赖数据库是否落库。
//  2. 增量：上一提交的缓存有效时只重算变更文件。
//  3. 全量（冷建或任一闸门不满足时的回退）。
//
// 排除判定基于 .gitattributes 的 linguist 标注（check-attr 对该提交的树
// 分批判定）+ 纯路径规则，全量与增量一致。
func (c *Collector) countCode(ctx context.Context, dir, sha string, cache *repoCache) (codeCount, error) {
	if cache.Code.Valid && cache.Code.HeadSHA == sha {
		langs, total := aggregateFiles(cache.Code.Files)
		return codeCount{Files: cache.Code.Files, Languages: langs, CodeLines: total, Complete: true, CacheHit: true}, nil
	}
	if cache.Code.Valid && cache.Code.HeadSHA != "" {
		if cc, done, err := c.incrementalCountCode(ctx, dir, sha, cache.Code); done {
			return cc, err
		}
	}
	return c.fullCountCode(ctx, dir, sha)
}

// fullCountCode 全量路径：临时 GIT_INDEX_FILE 把提交树平铺到工作区（不碰
// 裸仓主索引）→ 按排除规则清理 → scc 单文件模式扫描。产出同时供下次增量
// 使用。
func (c *Collector) fullCountCode(ctx context.Context, dir, sha string) (codeCount, error) {
	workspace, err := os.MkdirTemp("", "codestats-work-")
	if err != nil {
		return codeCount{}, fmt.Errorf("codestats: 创建工作区失败: %w", err)
	}
	defer os.RemoveAll(workspace)

	if err := c.exportCommitTree(ctx, dir, sha, workspace); err != nil {
		return codeCount{}, err
	}

	paths, err := listWorkspaceFiles(workspace)
	if err != nil {
		return codeCount{}, fmt.Errorf("codestats: 遍历工作区失败: %w", err)
	}
	attrs, complete := c.checkAttrs(ctx, dir, sha, paths)
	// 排除命中的文件删掉；vendor/node_modules 整目录删除（scc 自己遍历
	// 工作区，目录必须真的不存在）。
	for _, p := range paths {
		if attrs.excluded(p) {
			_ = os.Remove(filepath.Join(workspace, filepath.FromSlash(p)))
		}
	}
	pruneExcludedDirs(workspace)

	files, err := countFileStats(workspace)
	if err != nil {
		return codeCount{}, err
	}
	// 统一编码成缓存键（hex 无损）：增量合并按同一键空间增删。
	// 若仓库含非 UTF-8 路径，scc 的 JSON 输出会把非法字节替换成 U+FFFD，
	// 无法与 git 原始路径字节无损对应——本次聚合结果照常返回，但不落有效缓存。
	if !allPathsUTF8(paths) {
		complete = false
	}
	keyed := make(map[string]cachedFileStat, len(files))
	for p, st := range files {
		keyed[cachePathKey(p)] = st
	}
	langs, total := aggregateFiles(keyed)
	return codeCount{Files: keyed, Languages: langs, CodeLines: total, Complete: complete}, nil
}

// incrementalCountCode 增量路径：对上一提交的缓存套用 `git diff --raw` 的
// 变更集，只重算需要计数的文件。返回 done=false 表示任一前提不成立/闸门
// 超限/命令失败，调用方回落全量；done=true 且 err 非 nil 表示内部错误。
func (c *Collector) incrementalCountCode(ctx context.Context, dir, sha string, prev codeCache) (codeCount, bool, error) {
	if c.stdinGit == nil {
		return codeCount{}, false, nil // 注入 GitRun：无 stdin 能力，回落全量
	}
	prevSHA := prev.HeadSHA

	// --no-renames：重命名拆成删+加，路径与新 OID 直接可用；--abbrev=64
	// 拿全 OID（SHA-256 仓也是全长度）。prevSHA 被 gc 掉时命令失败 → 全量。
	out, err := c.git(ctx, dir, gitEnvPlain(),
		"diff", "--raw", "--no-renames", "-z", "--abbrev=64", prevSHA, sha)
	if err != nil {
		return codeCount{}, false, nil
	}
	entries, err := parseRawDiffZ(out)
	if err != nil {
		return codeCount{}, false, nil
	}
	if len(entries) > incrementalMaxChangedPaths {
		return codeCount{}, false, nil
	}

	// 从旧缓存拷一份，按变更集增删：旧条先删（删除/类型变化/重命名旧路径
	// 都不再有效），新增或修改的常规文件待重算。
	files := make(map[string]cachedFileStat, len(prev.Files))
	for k, v := range prev.Files {
		files[k] = v
	}
	var candidates []string
	distinctOIDs := make(map[string]bool)
	for _, e := range entries {
		// 排除规则本身变了或出现非 UTF-8 路径（scc JSON 会替换非法字节）：
		// 回落全量，避免增量路径键失配。
		if base := path.Base(e.path); base == ".gitattributes" || !utf8.ValidString(e.path) {
			return codeCount{}, false, nil
		}
		delete(files, cachePathKey(e.path))
		if e.newMode != "100644" && e.newMode != "100755" {
			continue // 删除、symlink、gitlink：不入 scc，旧条已删
		}
		if pathExcluded(e.path) {
			continue // 纯路径排除：不进工作区也不进缓存
		}
		candidates = append(candidates, e.path)
		distinctOIDs[e.newOID] = true
	}

	if len(candidates) > 0 {
		byPath := make(map[string]diffEntry, len(entries))
		for _, e := range entries {
			byPath[e.path] = e
		}
		// 待计数路径实际导出总字节闸门：按唯一 OID 批量查一次大小，再按待导出
		// 路径累加（同一大 blob 复制到多路径时按实际导出量计费）。
		oids := make([]string, 0, len(distinctOIDs))
		for oid := range distinctOIDs {
			oids = append(oids, oid)
		}
		sizes, err := c.blobSizes(ctx, dir, oids)
		if err != nil {
			return codeCount{}, false, nil
		}
		var totalBytes int64
		for _, p := range candidates {
			totalBytes += sizes[byPath[p].newOID]
		}
		if totalBytes > incrementalMaxBlobBytes {
			return codeCount{}, false, nil
		}

		// linguist 标注复用同一 checkAttrs；有批次失败时结果照常返回，
		// 但 Complete=false 不落缓存。
		attrs, attrsComplete := c.checkAttrs(ctx, dir, sha, candidates)
		var countables []string
		for _, p := range candidates {
			if !attrs[p] {
				countables = append(countables, p)
			}
		}

		if len(countables) > 0 {
			stats, err := c.countChangedFiles(ctx, dir, sha, countables, byPath)
			if errors.Is(err, errIncrementalFallback) {
				return codeCount{}, false, nil
			}
			if err != nil {
				return codeCount{}, true, err
			}
			for p, st := range stats {
				files[cachePathKey(p)] = st
			}
		}
		if !attrsComplete {
			langs, total := aggregateFiles(files)
			return codeCount{Files: files, Languages: langs, CodeLines: total, Complete: false}, true, nil
		}
	}

	langs, total := aggregateFiles(files)
	return codeCount{Files: files, Languages: langs, CodeLines: total, Complete: true}, true, nil
}

// errIncrementalFallback 增量路径的前提不成立（无法与全量口径对齐）：
// 调用方回落全量，不把仓库记 failed——增量只是快路径，不是唯一路径。
var errIncrementalFallback = errors.New("codestats: 增量前提不成立")

// countChangedFiles 只导出待计数文件到临时工作区并跑 scc 单文件扫描：
// 临时 GIT_INDEX_FILE + update-index --index-info 灌入变更条目及目标提交的
// 全部 .gitattributes（保证 working-tree-encoding / eol 等检出属性与全量
// 导出一致），再用 checkout-index --stdin -z 只把变更文件落盘（零全树
// read-tree 开销）。需要 stdin 能力（调用前已验）。
func (c *Collector) countChangedFiles(ctx context.Context, dir, sha string, countables []string, byPath map[string]diffEntry) (map[string]cachedFileStat, error) {
	workspace, err := os.MkdirTemp("", "codestats-inc-")
	if err != nil {
		return nil, fmt.Errorf("codestats: 创建工作区失败: %w", err)
	}
	defer os.RemoveAll(workspace)

	indexFile, cleanupIndex, err := tempIndexFile()
	if err != nil {
		return nil, fmt.Errorf("codestats: 创建临时索引失败: %w", err)
	}
	defer cleanupIndex()
	env := append(gitEnvPlain(), "GIT_INDEX_FILE="+indexFile)

	var payload bytes.Buffer
	inIndex := make(map[string]bool, len(countables))
	for _, p := range countables {
		e := byPath[p]
		payload.WriteString(e.newMode)
		payload.WriteString(" blob ")
		payload.WriteString(e.newOID)
		payload.WriteByte('\t')
		payload.WriteString(p)
		payload.WriteByte(0)
		inIndex[p] = true
	}
	// 把目标提交树中的 .gitattributes 也灌入临时索引（不落工作区），确保
	// checkout-index 对变更文件应用与全量检出一致的编码/换行等属性转换。
	// 取不到就放弃增量（回落全量）：缺了它 checkout-index 会跳过
	// working-tree-encoding / eol 转换，本次结果与全量口径不同，而这份
	// 偏差还会被写进缓存继续沿用。
	attrRaw, err := c.git(ctx, dir, gitEnvPlain(), "ls-tree", "-r", "-z", sha)
	if err != nil {
		return nil, errIncrementalFallback
	}
	for _, rec := range bytes.Split(attrRaw, []byte{0}) {
		tab := bytes.IndexByte(rec, '\t')
		if tab < 0 {
			continue
		}
		p := string(rec[tab+1:])
		if path.Base(p) != ".gitattributes" || inIndex[p] {
			continue
		}
		payload.Write(rec)
		payload.WriteByte(0)
		inIndex[p] = true
	}
	if _, err := c.stdinGit(ctx, dir, env, payload.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return nil, fmt.Errorf("灌入增量索引失败: %w", err)
	}
	var checkoutPaths bytes.Buffer
	for _, p := range countables {
		checkoutPaths.WriteString(p)
		checkoutPaths.WriteByte(0)
	}
	if _, err := c.stdinGit(ctx, dir, env, checkoutPaths.Bytes(), "--work-tree="+workspace,
		"checkout-index", "--stdin", "-z", "--prefix="+workspace+"/"); err != nil {
		return nil, fmt.Errorf("导出变更文件失败: %w", err)
	}
	// 导出的全部是常规 blob；遍历一遍删非常规文件只是双保险，代价小。
	pruneNonRegularFiles(workspace)
	return countFileStats(workspace)
}

func allPathsUTF8(paths []string) bool {
	for _, p := range paths {
		if !utf8.ValidString(p) {
			return false
		}
	}
	return true
}

// blobSizes 用 cat-file --batch-check 批量拿 blob 字节数（需要 stdin 能力）。
func (c *Collector) blobSizes(ctx context.Context, dir string, oids []string) (map[string]int64, error) {
	if c.stdinGit == nil {
		return nil, errors.New("codestats: 无 stdin git 能力")
	}
	var payload strings.Builder
	for _, oid := range oids {
		payload.WriteString(oid)
		payload.WriteByte('\n')
	}
	out, err := c.stdinGit(ctx, dir, gitEnvPlain(), []byte(payload.String()),
		"cat-file", "--batch-check=%(objectname) %(objectsize)")
	if err != nil {
		return nil, err
	}
	sizes := make(map[string]int64, len(oids))
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		oid, sizeStr, found := strings.Cut(line, " ")
		if !found {
			return nil, fmt.Errorf("codestats: cat-file 输出版面异常: %q", line)
		}
		size, perr := strconv.ParseInt(sizeStr, 10, 64)
		if perr != nil {
			// missing/异常对象：增量前提不成立，上层回落全量。
			return nil, fmt.Errorf("codestats: cat-file 查询异常: %q", line)
		}
		sizes[oid] = size
	}
	if len(sizes) != len(oids) {
		return nil, fmt.Errorf("codestats: cat-file 响应缺失：%d/%d", len(sizes), len(oids))
	}
	return sizes, nil
}

// exportCommitTree 全量导出：临时 GIT_INDEX_FILE 把提交树灌进索引（不污染
// 裸仓主索引），checkout-index 连同 --work-tree 把索引内容平铺到工作区
// （bare 仓库无工作树，必须显式覆盖），再删掉符号链接等非常规文件。
func (c *Collector) exportCommitTree(ctx context.Context, dir, sha, workspace string) error {
	indexFile, cleanupIndex, err := tempIndexFile()
	if err != nil {
		return fmt.Errorf("codestats: 创建临时索引失败: %w", err)
	}
	defer cleanupIndex()
	env := append(gitEnvPlain(), "GIT_INDEX_FILE="+indexFile)

	if _, err := c.git(ctx, dir, env, "read-tree", sha); err != nil {
		return fmt.Errorf("导出提交树失败: %w", err)
	}
	if _, err := c.git(ctx, dir, env, "--work-tree="+workspace,
		"checkout-index", "-a", "--prefix="+workspace+"/"); err != nil {
		return fmt.Errorf("导出提交树失败: %w", err)
	}
	// 导出后先删掉符号链接等非常规文件：scc 自己遍历目录，跟链接既能读到
	// 导出目录之外的内容（仓库里 .sccignore 指向 /dev/zero 就能把串行采集
	// 卡住），也能把树外文件算进代码量。没链接的仓库只是多一次遍历。
	pruneNonRegularFiles(workspace)
	return nil
}

// tempIndexFile 返回一个不存在的临时索引路径（git 会自行创建；预创建的
// 空文件反而会被 update-index 拒绝），随 cleanup 删除所在临时目录。
func tempIndexFile() (string, func(), error) {
	dir, err := os.MkdirTemp("", "codestats-idx-")
	if err != nil {
		return "", nil, err
	}
	return filepath.Join(dir, "index"), func() { _ = os.RemoveAll(dir) }, nil
}

// checkAttrsCheckBatch 单批路径数：check-attr 路径走命令行参数（GitRun 契约
// 不带 stdin），分批避开 ARG_MAX 上限。
const checkAttrsBatchSize = 400

// checkAttrs 对路径集合分批跑 `git check-attr --source=<sha> -z --all --`；
// 属性查询失败按无标注处理——排除规则仍有纯路径兜底，不让属性查询失败
// 打断整轮统计。返回的 complete=false 表示至少一批失败：本轮结果可用，
// 但调用方不得把它写进有效缓存（不完整的排除结果不能被固化）。
func (c *Collector) checkAttrs(ctx context.Context, dir, sha string, paths []string) (attrExclusions, bool) {
	set := make(attrExclusions)
	complete := true
	for start := 0; start < len(paths); start += checkAttrsBatchSize {
		end := start + checkAttrsBatchSize
		if end > len(paths) {
			end = len(paths)
		}
		args := append([]string{"check-attr", "--source=" + sha, "-z", "--all", "--"}, paths[start:end]...)
		out, err := c.git(ctx, dir, gitEnvPlain(), args...)
		if err != nil {
			// 只放弃失败的那一批：已解析的批次照样生效（否则单批 E2BIG、
			// 或宿主 git 不支持 --source 时，整仓的 linguist 标注会静默失效，
			// 排除口径还会随批次数抖动）。
			complete = false
			continue
		}
		set.merge(newAttrExclusions(out))
	}
	return set, complete
}

// diffEntry 一条 `git diff --raw --no-renames -z --abbrev=64` 记录：
// :<旧mode> <新mode> <旧OID> <新OID> <status>\0<path>\0。删除时新 mode 是
// 全零；symlink/gitlink 由 mode 区分。
type diffEntry struct {
	oldMode string
	newMode string
	oldOID  string
	newOID  string
	status  string
	path    string
}

// parseRawDiffZ 解析 raw diff 的 NUL 分隔记录流。路径按 NUL 原样取（无引号
// 无转义）；版面被截断时返回 error，调用方回落全量，不吞半份数据。
func parseRawDiffZ(out []byte) ([]diffEntry, error) {
	var entries []diffEntry
	i := 0
	readNul := func() (string, bool) {
		if i >= len(out) {
			return "", false
		}
		j := i
		for j < len(out) && out[j] != 0 {
			j++
		}
		if j >= len(out) {
			return "", false
		}
		s := string(out[i:j])
		i = j + 1
		return s, true
	}
	for i < len(out) {
		header, ok := readNul()
		if !ok {
			return nil, fmt.Errorf("raw diff 记录在偏移 %d 处被截断", i)
		}
		if !strings.HasPrefix(header, ":") {
			return nil, fmt.Errorf("raw diff 记录缺少冒号前缀: %q", header)
		}
		fields := strings.Fields(header[1:])
		if len(fields) != 5 {
			return nil, fmt.Errorf("raw diff 头行字段数异常: %q", header)
		}
		path, ok := readNul()
		if !ok {
			return nil, fmt.Errorf("raw diff 路径在偏移 %d 处被截断", i)
		}
		entries = append(entries, diffEntry{
			oldMode: fields[0],
			newMode: fields[1],
			oldOID:  fields[2],
			newOID:  fields[3],
			status:  fields[4],
			path:    path,
		})
	}
	return entries, nil
}

// numstatEntry 一条待归日的增删记录（路径的属性标注后补判定）。
type numstatEntry struct {
	date     string
	adds     int64
	dels     int64
	repoPath string
}

// firstParentChainLimit 有界 first-parent 链查找的上限：增量逐日只服务
// 「上一轮也是本采集器算的」场景，prevSHA 与 HEAD 的间隔通常只有几小时；
// 超出上限按不在链上处理，回落全量重建（正确性不受影响，只多一次全量）。
const firstParentChainLimit = 5000

// dailyChanges 近 WindowDays 天逐日增删，与 countCode 同样三路：缓存命中
// 零重算、增量只扫 prevSHA..sha 段、全量扫整窗口历史。缓存里存原始 UTC
// 日（未来日不提前折算），输出时再折到今天。complete=false 表示本轮结果
// 可用但 checkAttrs 有批次失败，不落缓存。
func (c *Collector) dailyChanges(ctx context.Context, dir, sha string, cache *repoCache) ([]DailyChange, *dailyCache, bool, error) {
	now := c.opts.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	start := today.AddDate(0, 0, -(c.opts.WindowDays - 1))
	startStr, todayStr := start.Format("2006-01-02"), today.Format("2006-01-02")
	prev := cache.Daily

	if prev.Valid && prev.WindowDays >= c.opts.WindowDays && prev.WindowStart <= startStr {
		// 缓存命中：同一提交零重算，直接组装输出。
		if prev.HeadSHA == sha {
			byDate := cloneByDate(prev.ByDate, startStr)
			return assembleDaily(byDate, start, todayStr, c.opts.WindowDays), nil, true, nil
		}
		// 增量：prevSHA 必须在 sha 的 first-parent 链上（防 force-push 换
		// 历史），且区间未动 .gitattributes（排除口径才会一致）。
		if prev.HeadSHA != "" {
			onChain, err := c.firstParentContains(ctx, dir, prev.HeadSHA, sha)
			if err == nil && onChain && !c.diffTouchesGitattributes(ctx, dir, prev.HeadSHA, sha) {
				if daily, updated, complete, err := c.incrementalDailyChanges(ctx, dir, sha, prev, start, startStr, todayStr); err == nil {
					return daily, updated, complete, nil
				}
			}
		}
	}

	// 全量（冷建或增量任一前提不满足的回退）：固定到 sha 而非浮动 ref，
	// 避免遍历与统计之间 ref 又前进。
	out, err := c.git(ctx, dir, gitEnvPlain(),
		"log", "--first-parent", "--numstat", "-z",
		"--since-as-filter=@"+strconv.FormatInt(start.Unix(), 10),
		"--pretty=format:%H%x09%ct", sha)
	if err != nil {
		return nil, nil, false, err
	}
	records, err := parseNumstatZRaw(out)
	if err != nil {
		// 解析失败不落半份数据：错数比报错难查得多，宁可让该仓记 failed。
		return nil, nil, false, err
	}
	byDate, complete := c.resolveNumstatRecords(ctx, dir, sha, records, startStr, nil)
	updated := &dailyCache{
		Valid:       complete,
		HeadSHA:     sha,
		WindowDays:  c.opts.WindowDays,
		WindowStart: startStr,
		ByDate:      byDate,
	}
	return assembleDaily(byDate, start, todayStr, c.opts.WindowDays), updated, complete, nil
}

// incrementalDailyChanges 把 prevSHA..sha 段的 numstat 合并进旧缓存聚合，
// 清理过期日后产出窗口输出与更新后的缓存。
func (c *Collector) incrementalDailyChanges(ctx context.Context, dir, sha string, prev dailyCache, start time.Time, startStr, todayStr string) ([]DailyChange, *dailyCache, bool, error) {
	out, err := c.git(ctx, dir, gitEnvPlain(),
		"log", "--first-parent", "--numstat", "-z",
		"--since-as-filter=@"+strconv.FormatInt(start.Unix(), 10),
		"--pretty=format:%H%x09%ct", prev.HeadSHA+".."+sha)
	if err != nil {
		return nil, nil, false, err
	}
	records, err := parseNumstatZRaw(out)
	if err != nil {
		return nil, nil, false, err
	}
	byDate, complete := c.resolveNumstatRecords(ctx, dir, sha, records, startStr, prev.ByDate)
	updated := &dailyCache{
		Valid:       complete,
		HeadSHA:     sha,
		WindowDays:  c.opts.WindowDays,
		WindowStart: startStr,
		ByDate:      byDate,
	}
	return assembleDaily(byDate, start, todayStr, c.opts.WindowDays), updated, complete, nil
}

// resolveNumstatRecords 路径/属性过滤后把记录聚合进 byDate（base 为 nil 时
// 新建；否则在副本上合并，供增量沿用旧窗口），保留原始 UTC 日、丢弃过期日。
// 返回聚合与排除判定是否完整。
func (c *Collector) resolveNumstatRecords(ctx context.Context, dir, sha string, records []numstatRecord, startStr string, base map[string]DailyChange) (map[string]DailyChange, bool) {
	entries := make([]numstatEntry, 0, len(records))
	var pathSet []string
	seenPaths := make(map[string]bool, len(records))
	for _, rec := range records {
		if rec.path == "" || pathExcluded(rec.path) {
			continue
		}
		if !seenPaths[rec.path] {
			seenPaths[rec.path] = true
			pathSet = append(pathSet, rec.path)
		}
		entries = append(entries, numstatEntry{
			date:     rec.day,
			adds:     rec.adds,
			dels:     rec.dels,
			repoPath: rec.path,
		})
	}
	// linguist 属性标注对 numstat 路径同样生效（按当前提交的树判定；已删除
	// 路径查不到标注时仍有纯路径规则兜底）。
	attrSet, complete := c.checkAttrs(ctx, dir, sha, pathSet)

	var byDate map[string]DailyChange
	if base == nil {
		byDate = make(map[string]DailyChange, c.opts.WindowDays)
	} else {
		byDate = cloneByDate(base, startStr)
	}
	for _, e := range entries {
		if attrSet[e.repoPath] || e.date < startStr {
			continue
		}
		entry := byDate[e.date]
		entry.Date = e.date
		entry.Additions += e.adds
		entry.Deletions += e.dels
		byDate[e.date] = entry
	}
	return byDate, complete
}

// firstParentContains 校验 target 是否在 head 的有界 first-parent 链上：
// rev-list 精确按行匹配。不用 merge-base --is-ancestor/--boundary——实测
// --boundary 的输出会混入第二父，误判链归属。
func (c *Collector) firstParentContains(ctx context.Context, dir, target, head string) (bool, error) {
	out, err := c.git(ctx, dir, gitEnvPlain(),
		"rev-list", "--first-parent", "--max-count="+strconv.Itoa(firstParentChainLimit), head)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == target {
			return true, nil
		}
	}
	return false, nil
}

// diffTouchesGitattributes 区间内任一路径的基名是 .gitattributes（根或任意
// 子目录）即排除口径可能变化。必须带 --no-renames：若把 .gitattributes
// 原样改名为普通文件，开启重命名检测时 --name-only 只输出新路径会漏判。
// 命令失败按「可能改动」处理，回落全量。
func (c *Collector) diffTouchesGitattributes(ctx context.Context, dir, prevSHA, sha string) bool {
	out, err := c.git(ctx, dir, gitEnvPlain(), "diff", "--name-only", "--no-renames", "-z", prevSHA, sha)
	if err != nil {
		return true
	}
	for _, p := range strings.Split(string(out), "\x00") {
		if p == ".gitattributes" || strings.HasSuffix(p, "/.gitattributes") {
			return true
		}
	}
	return false
}

// isCommitSHA 提交头行判定：40 位（SHA-1）或 64 位（SHA-256 对象格式）十六
// 进制。只认 40 位会把 SHA-256 仓库整仓判为「响应中缺少 HEAD」。
func isCommitSHA(field string) bool {
	if len(field) != 40 && len(field) != 64 {
		return false
	}
	for _, r := range field {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// parseInt64 宽松解析 numstat 数字；异常按 0（不因脏行丢整条统计）。
func parseInt64(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// numstatRecord 一条 -z numstat 记录：UTC 归日日 + 物理行 + 当前路径。
type numstatRecord struct {
	day  string
	adds int64
	dels int64
	path string
}

// parseNumstatZ 解析并额外把未来日折到 todayStr（兼容既有调用方语义）；
// 缓存路径用 parseNumstatZRaw 拿原始日。
func parseNumstatZ(out []byte, todayStr string) ([]numstatRecord, error) {
	records, err := parseNumstatZRaw(out)
	if err != nil {
		return nil, err
	}
	for i := range records {
		if records[i].day > todayStr {
			records[i].day = todayStr
		}
	}
	return records, nil
}

// parseNumstatZRaw 解析 `git log --numstat -z --pretty=format:%H%x09%ct` 的输出，
// 保留原始 UTC 日（未来日不提前折算，由输出组装时再折到今天）。
// 版面（实测 git 2.50）：每个提交先是 `<sha>\t<ct>`；有变更时以 `\n` 收尾、
// 随后逐条 `加\t删\t<path>\0`（重命名是 `加\t删\t\0<旧>\0<新>\0`，取新路径），
// 提交以单独一个 `\0` 收尾；无变更时格式行直接以 `\0` 收尾。二进制行的
// 加/删是 `-`，跳过（没有行数可算）。
//
// 末尾是个特例：输出里的最后一个块没有块分隔，最老的提交若还恰好是空提交，
// 末尾就停在头行上（`<sha>\t<ct>` 后面什么都没有）。这条被单测
// `TestCodestatsDailyHandlesEmptyOldestCommit` 用真实 git 锁住——把它当截断
// 会让健康仓库每轮都记 failed。
//
// 这个版面是 git 的未文档化输出：任何偏差（宿主 git 版本换了分隔、输出被
// 截断）都返回 error 而不是静默 break——静默丢掉后续记录会给出偏小的增删数
// 且毫无告警，比让该仓记 failed 难查得多。
func parseNumstatZRaw(out []byte) ([]numstatRecord, error) {
	var records []numstatRecord
	i := 0
	// readNul 读一个 NUL 结尾的字符串（路径原样字节，可含制表符/换行）。
	// 找不到收尾 NUL 说明输出被截断，按失败返回而不是吃掉半条路径。
	readNul := func() (string, bool) {
		if i >= len(out) {
			return "", false
		}
		j := i
		for j < len(out) && out[j] != 0 {
			j++
		}
		if j >= len(out) {
			return "", false
		}
		s := string(out[i:j])
		i = j + 1
		return s, true
	}
	// readField 读一个制表符结尾的字段（加/删两列）。
	readField := func() (string, bool) {
		j := i
		for j < len(out) && out[j] != '\t' && out[j] != 0 {
			j++
		}
		if j >= len(out) || out[j] != '\t' {
			return "", false
		}
		s := string(out[i:j])
		i = j + 1
		return s, true
	}

	for i < len(out) {
		// 提交头行：到第一个 '\n'（有变更）或 '\0'（无变更）为止。
		j := i
		for j < len(out) && out[j] != '\n' && out[j] != 0 {
			j++
		}
		if j >= len(out) {
			// 最老的那个提交是空提交（无 diff）时，git 的末尾就是这个头行本身，
			// 后面什么都不跟（实测 git 2.50）。这是合法版面，不是截断：当成
			// 「最后一个块没有记录」收尾。
			break
		}
		header := string(out[i:j])
		hasEntries := out[j] == '\n'
		i = j + 1

		day := ""
		if fields := strings.Split(header, "\t"); len(fields) == 2 && isCommitSHA(fields[0]) {
			if sec, perr := strconv.ParseInt(fields[1], 10, 64); perr == nil {
				// 原始 UTC 日：未来日（时钟漂移）保留在缓存里，输出时再折今天。
				day = time.Unix(sec, 0).UTC().Format("2006-01-02")
			}
		}
		if !hasEntries {
			continue
		}
		for i < len(out) {
			if out[i] == 0 { // 提交块结束；输出末尾的最后一个块没有这个分隔
				i++
				break
			}
			adds, ok := readField()
			if !ok {
				return nil, fmt.Errorf("numstat 记录在偏移 %d 处缺少新增列", i)
			}
			dels, ok := readField()
			if !ok {
				return nil, fmt.Errorf("numstat 记录在偏移 %d 处缺少删除列", i)
			}
			pathStr, ok := readNul()
			if !ok {
				return nil, fmt.Errorf("numstat 记录在偏移 %d 处缺少路径", i)
			}
			if pathStr == "" { // 重命名：旧路径、新路径
				if _, ok := readNul(); !ok {
					return nil, fmt.Errorf("numstat 重命名记录在偏移 %d 处缺少旧路径", i)
				}
				if pathStr, ok = readNul(); !ok {
					return nil, fmt.Errorf("numstat 重命名记录在偏移 %d 处缺少新路径", i)
				}
			}
			if day == "" || pathStr == "" || adds == "-" || dels == "-" {
				continue
			}
			records = append(records, numstatRecord{
				day:  day,
				adds: parseInt64(adds),
				dels: parseInt64(dels),
				path: pathStr,
			})
		}
	}
	return records, nil
}

// pruneNonRegularFiles 删掉工作区里的非普通文件（符号链接、设备文件等）。
// git 按模式如实还原符号链接，scc 遍历时不区分链接，所以必须在统计前删掉。
func pruneNonRegularFiles(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			_ = os.Remove(p)
		}
		return nil
	})
}

// listWorkspaceFiles 相对路径（/ 分隔）清单；只收普通文件（符号链接已由
// pruneNonRegularFiles 物理删掉，这里的过滤是双保险）。
func listWorkspaceFiles(root string) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	return paths, err
}

// pruneExcludedDirs 删掉工作区里的 vendor/node_modules 目录（scc 自己遍历
// 工作区，目录必须真的不存在）。
func pruneExcludedDirs(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if d.Name() == "vendor" || d.Name() == "node_modules" {
			_ = os.RemoveAll(p)
			return filepath.SkipDir
		}
		return nil
	})
}
