// Package codestats 对代码仓做裸克隆 + scc 统计 + 近 30 天逐日增删。
//
// 不变量：
//   - 凭证只经 GIT_CONFIG_* 环境变量进入 git，绝不写进 .git/config，也绝不出
//     现在命令行参数（ps 可见）。
//   - 仅当默认分支 HEAD 变化、或调用方声明的已落库统计 SHA（Spec.KnownStatsSHA）
//     与远端 HEAD 不一致时才重算统计；两者都一致时只做 ls-remote + 本地
//     rev-parse 比较，不做 fetch。
//   - 本包不接触任何加密/凭证来源；调用方按集成凭证拼好 Spec 传入。
//
// scc processor 是包级全局状态，整段调用经 sccMu 串行化；采集轮在服务层
// 串行驱动，同一仓库不会被并发 Sync。
package codestats

import (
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
	if opts.GitRun == nil {
		opts.GitRun = runGit
	}
	if abs, err := filepath.Abs(opts.RootDir); err == nil {
		opts.RootDir = abs
	}
	return &Collector{opts: opts}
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

	langs, codeLines, err := c.countCode(ctx, dir, sha)
	if err != nil {
		return SyncOutcome{Cloned: cloned}, err
	}
	daily, err := c.dailyChanges(ctx, dir, branch, sha)
	if err != nil {
		return SyncOutcome{Cloned: cloned}, fmt.Errorf("统计逐日变更失败: %w", err)
	}

	return SyncOutcome{
		Cloned:      cloned,
		HeadChanged: true,
		Result: &Result{
			DefaultBranch: branch,
			HeadSHA:       sha,
			Languages:     langs,
			CodeLines:     codeLines,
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

// countCode 统计指定提交的代码量：导出提交树到临时工作区 → 按排除规则清理
// → scc 统计。排除判定基于 .gitattributes 的 linguist 标注（check-attr 对该
// 提交的树分批判定）+ 纯路径规则。
func (c *Collector) countCode(ctx context.Context, dir, sha string) ([]Language, int64, error) {
	workspace, err := os.MkdirTemp("", "codestats-work-")
	if err != nil {
		return nil, 0, fmt.Errorf("codestats: 创建工作区失败: %w", err)
	}
	defer os.RemoveAll(workspace)

	// 导出：read-tree 把提交树灌进裸仓库的索引，checkout-index 连同
	// --work-tree 覆盖把索引内容平铺到工作区（bare 仓库无工作树，必须显式
	// 覆盖；core.bare 保持 true，仓库配置不被改动）。
	if _, err := c.git(ctx, dir, gitEnvPlain(), "read-tree", sha); err != nil {
		return nil, 0, fmt.Errorf("导出提交树失败: %w", err)
	}
	if _, err := c.git(ctx, dir, gitEnvPlain(), "--work-tree="+workspace,
		"checkout-index", "-a", "--prefix="+workspace+"/"); err != nil {
		return nil, 0, fmt.Errorf("导出提交树失败: %w", err)
	}
	// 导出后先删掉符号链接等非常规文件：scc 自己遍历目录，跟链接既能读到
	// 导出目录之外的内容（仓库里 .sccignore 指向 /dev/zero 就能把串行采集
	// 卡住），也能把树外文件算进代码量。没链接的仓库只是多一次遍历。
	pruneNonRegularFiles(workspace)

	paths, err := listWorkspaceFiles(workspace)
	if err != nil {
		return nil, 0, fmt.Errorf("codestats: 遍历工作区失败: %w", err)
	}
	attrs := c.checkAttrs(ctx, dir, sha, paths)
	// 排除命中的文件删掉；vendor/node_modules 整目录删除（scc 自己遍历
	// 工作区，目录必须真的不存在）。
	for _, p := range paths {
		if attrs.excluded(p) {
			_ = os.Remove(filepath.Join(workspace, filepath.FromSlash(p)))
		}
	}
	pruneExcludedDirs(workspace)

	return countLanguages(workspace)
}

// checkAttrsCheckBatch 单批路径数：check-attr 路径走命令行参数（GitRun 契约
// 不带 stdin），分批避开 ARG_MAX 上限。
const checkAttrsBatchSize = 400

// checkAttrs 对路径集合分批跑 `git check-attr --source=<sha> -z --all --`；
// 属性查询失败按无标注处理——排除规则仍有纯路径兜底，不让属性查询失败
// 打断整轮统计。
func (c *Collector) checkAttrs(ctx context.Context, dir, sha string, paths []string) attrExclusions {
	set := make(attrExclusions)
	for start := 0; start < len(paths); start += checkAttrsBatchSize {
		end := start + checkAttrsBatchSize
		if end > len(paths) {
			end = len(paths)
		}
		args := append([]string{"check-attr", "--source=" + sha, "-z", "--all", "--"}, paths[start:end]...)
		out, err := c.git(ctx, dir, gitEnvPlain(), args...)
		if err != nil {
			return attrExclusions{}
		}
		set.merge(newAttrExclusions(out))
	}
	return set
}

// numstatEntry 一条待归日的增删记录（路径的属性标注后补判定）。
type numstatEntry struct {
	date     string
	adds     int64
	dels     int64
	repoPath string
}

// dailyChanges 近 WindowDays 天逐日增删：`git log --first-parent --numstat`
// 按提交行（<sha>\t<committer 时间戳>）解析，物理行 = 加+删（二进制 `-`
// 行跳过），路径走同一份排除规则，按 UTC committer date 归日。缺日补 0，
// 输出固定 WindowDays 条、升序含今天。
func (c *Collector) dailyChanges(ctx context.Context, dir, branch, sha string) ([]DailyChange, error) {
	now := c.opts.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	start := today.AddDate(0, 0, -(c.opts.WindowDays - 1))
	todayStr := today.Format("2006-01-02")

	// --since-as-filter：遍历史时按提交日期过滤而不是在首个旧提交处停止
	// 遍历——committer 时间非单调（rebase/cherry-pick、时钟偏移）的仓库
	// 否则会漏算窗口内但排在旧提交之后的变更。%ct 是 committer 的 Unix
	// 时间戳，UTC 归日与窗口边界一致。
	out, err := c.git(ctx, dir, gitEnvPlain(),
		"log", "--first-parent", "--numstat",
		"--since-as-filter=@"+strconv.FormatInt(start.Unix(), 10),
		"--pretty=format:%H%x09%ct", "refs/heads/"+branch)
	if err != nil {
		return nil, err
	}

	var entries []numstatEntry
	var pathSet []string
	seenPaths := make(map[string]bool)
	currentDay := ""
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		switch {
		case len(fields) == 2 && isCommitSHA(fields[0]):
			// 提交头行：按 committer 时间戳归 UTC 日；未来时间按今天兜底
			//（时钟漂移不落进不存在的桶）。
			sec, perr := strconv.ParseInt(fields[1], 10, 64)
			if perr != nil {
				currentDay = ""
				continue
			}
			day := time.Unix(sec, 0).UTC().Format("2006-01-02")
			if day > todayStr {
				day = todayStr
			}
			currentDay = day
		case len(fields) >= 3 && currentDay != "":
			if fields[0] == "-" || fields[1] == "-" {
				continue // 二进制文件无行数
			}
			repoPath := renamePath(fields[2])
			if repoPath == "" || pathExcluded(repoPath) {
				continue
			}
			if !seenPaths[repoPath] {
				seenPaths[repoPath] = true
				pathSet = append(pathSet, repoPath)
			}
			entries = append(entries, numstatEntry{
				date:     currentDay,
				adds:     parseInt64(fields[0]),
				dels:     parseInt64(fields[1]),
				repoPath: repoPath,
			})
		}
	}

	// linguist 属性标注对 numstat 路径同样生效（按当前提交的树判定；已删除
	// 路径查不到标注时仍有纯路径规则兜底）。
	attrSet := c.checkAttrs(ctx, dir, sha, pathSet)

	byDate := make(map[string]*DailyChange, c.opts.WindowDays)
	for _, e := range entries {
		if attrSet[e.repoPath] || e.date < start.Format("2006-01-02") || e.date > todayStr {
			continue
		}
		entry := byDate[e.date]
		if entry == nil {
			entry = &DailyChange{Date: e.date}
			byDate[e.date] = entry
		}
		entry.Additions += e.adds
		entry.Deletions += e.dels
	}

	daily := make([]DailyChange, 0, c.opts.WindowDays)
	for offset := 0; offset < c.opts.WindowDays; offset++ {
		date := start.AddDate(0, 0, offset).Format("2006-01-02")
		if entry, ok := byDate[date]; ok {
			daily = append(daily, *entry)
			continue
		}
		daily = append(daily, DailyChange{Date: date})
	}
	return daily, nil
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

// renamePath 从 numstat 的路径字段还原当前路径：`a.go => b.go` 与
// `dir/{old => new}/f.txt` 两种形态，取改名后的路径。
func renamePath(field string) string {
	const arrow = " => "
	idx := strings.LastIndex(field, arrow)
	if idx < 0 {
		return field
	}
	left, right := field[:idx], field[idx+len(arrow):]
	prefix := ""
	if brace := strings.LastIndex(left, "{"); brace >= 0 {
		prefix = left[:brace]
	}
	if brace := strings.LastIndex(right, "}"); brace >= 0 {
		return prefix + right[:brace] + right[brace+1:]
	}
	return prefix + right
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
