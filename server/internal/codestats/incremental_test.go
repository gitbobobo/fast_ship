package codestats

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// srcRepo 步进式源仓库构建器：文件内容、symlink、提交日期全部可控。
type srcRepo struct {
	t   *testing.T
	dir string
}

func newSrcRepo(t *testing.T) *srcRepo {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	s := &srcRepo{t: t, dir: dir}
	s.git("init", "-q", "-b", "main")
	return s
}

func (s *srcRepo) git(args ...string) {
	s.t.Helper()
	runGitIn(s.t, s.dir, nil, args...)
}

func (s *srcRepo) ident() []string {
	return []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}
}

// commitDaysAgo 以相对 testNow 的 UTC 提交时间提交当前暂存区（daysAgo 可为
// 负 = 未来时间戳提交）。
func (s *srcRepo) commitDaysAgo(msg string, daysAgo int) {
	s.t.Helper()
	at := "@" + strconv.FormatInt(testNow.AddDate(0, 0, -daysAgo).Unix(), 10)
	env := []string{"GIT_COMMITTER_DATE=" + at, "GIT_AUTHOR_DATE=" + at}
	runGitIn(s.t, s.dir, env, append(s.ident(), "commit", "-q", "-m", msg)...)
}

func (s *srcRepo) addAll() {
	s.t.Helper()
	s.git(append(s.ident(), "add", "-A")...)
}

func (s *srcRepo) write(rel, content string) {
	s.t.Helper()
	p := filepath.Join(s.dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		s.t.Fatal(err)
	}
	mustWrite(s.t, p, content)
}

// writeExec 写可执行文件（模式 100755）。
func (s *srcRepo) writeExec(rel, content string) {
	s.t.Helper()
	s.write(rel, content)
	if err := os.Chmod(filepath.Join(s.dir, filepath.FromSlash(rel)), 0o755); err != nil {
		s.t.Fatal(err)
	}
}

func (s *srcRepo) remove(rel string) {
	s.t.Helper()
	if err := os.Remove(filepath.Join(s.dir, filepath.FromSlash(rel))); err != nil {
		s.t.Fatal(err)
	}
}

func (s *srcRepo) symlink(target, rel string) {
	s.t.Helper()
	p := filepath.Join(s.dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		s.t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		s.t.Fatal(err)
	}
}

func (s *srcRepo) head() string {
	s.t.Helper()
	return strings.TrimSpace(runGitIn(s.t, s.dir, nil, "rev-parse", "HEAD"))
}

// captureGitCalls 包一层记录调用的 runner（stdin 能力保留，增量路径可用）。
func captureGitCalls(c *Collector) *[][]string {
	calls := &[][]string{}
	c.opts.GitRun = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		*calls = append(*calls, args)
		return runGit(ctx, dir, env, args...)
	}
	c.stdinGit = func(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
		*calls = append(*calls, args)
		return runGitWithStdin(ctx, dir, env, stdin, args...)
	}
	return calls
}

// equivHarness 对照测试装置：同一裸克隆上交替做「增量轮」与「删缓存的全量
// 轮」，断言两条路径产出逐字节一致。
type equivHarness struct {
	t     *testing.T
	src   *srcRepo
	c     *Collector
	root  string
	key   string
	calls *[][]string
}

func newEquivHarness(t *testing.T) *equivHarness {
	t.Helper()
	src := newSrcRepo(t)
	c, root := newTestCollector(t, 2<<30)
	h := &equivHarness{t: t, src: src, c: c, root: root, key: "github-default/o/equiv", calls: captureGitCalls(c)}
	return h
}

func (h *equivHarness) spec() Spec {
	return Spec{RepoKey: h.key, CloneURL: h.src.dir}
}

func (h *equivHarness) bareDir() string {
	return filepath.Join(h.root, "github-default", "o", "equiv.git")
}

// syncIncremental 强制重算一轮（缓存仍有效 → 增量或命中）。
func (h *equivHarness) syncIncremental() *Result {
	h.t.Helper()
	*h.calls = nil
	out, err := h.c.Sync(context.Background(), h.spec()) // KnownStatsSHA 空 = 落库滞后场景
	if err != nil {
		h.t.Fatalf("incremental sync: %v", err)
	}
	if out.Result == nil || !out.HeadChanged {
		h.t.Fatalf("incremental outcome: %+v", out)
	}
	return out.Result
}

// syncFull 删掉缓存文件后再强制重算一轮（全量重建）。
func (h *equivHarness) syncFull() *Result {
	h.t.Helper()
	if err := os.Remove(cacheFilePath(h.bareDir())); err != nil && !os.IsNotExist(err) {
		h.t.Fatalf("remove cache: %v", err)
	}
	*h.calls = nil
	out, err := h.c.Sync(context.Background(), h.spec())
	if err != nil {
		h.t.Fatalf("full sync: %v", err)
	}
	if out.Result == nil {
		h.t.Fatalf("full outcome: %+v", out)
	}
	return out.Result
}

// step 提交一轮变更后做增量/全量对照。
func (h *equivHarness) step(name string, build func()) {
	h.t.Helper()
	if build != nil {
		build()
	}
	inc := h.syncIncremental()
	full := h.syncFull()
	assertResultsEqual(h.t, name, inc, full)
}

// assertResultsEqual 逐字节比较（JSON 序列化后比较，字段顺序与值全等）。
func assertResultsEqual(t *testing.T, tag string, inc, full *Result) {
	t.Helper()
	if inc.HeadSHA != full.HeadSHA {
		t.Fatalf("%s: head mismatch %s != %s", tag, inc.HeadSHA, full.HeadSHA)
	}
	incJSON, _ := json.Marshal(inc)
	fullJSON, _ := json.Marshal(full)
	if !bytes.Equal(incJSON, fullJSON) {
		t.Fatalf("%s: 增量与全量产出不一致\n增量: %s\n全量: %s", tag, incJSON, fullJSON)
	}
}

// TestCodestatsIncrementalFullEquivalence 边界场景矩阵：每步提交后，增量与
// 全量（删缓存重建）产出必须逐字节一致。
func TestCodestatsIncrementalFullEquivalence(t *testing.T) {
	h := newEquivHarness(t)

	// 冷建（首轮两路都是全量，确立基线）。
	h.step("cold base", func() {
		h.src.write("a.go", "package main\n\n// base\nfunc main() {}\n")
		h.src.write("sub/b.py", "print('b')\n")
		h.src.write("README.md", "# hi\n")
		h.src.addAll()
		h.src.commitDaysAgo("base", 3)
	})

	h.step("modify+add+delete", func() {
		h.src.write("a.go", "package main\n\n// base\n// more\nfunc main() {}\n")
		h.src.write("c.ts", "export const x = 1;\n")
		h.src.remove("sub/b.py")
		h.src.addAll()
		h.src.commitDaysAgo("modify add delete", 0)
	})

	h.step("rename with edit + executable", func() {
		h.src.remove("README.md")
		h.src.write("docs/README2.md", "# hi\n# more\n")
		h.src.writeExec("run.sh", "#!/bin/sh\necho hi\n")
		h.src.addAll()
		h.src.commitDaysAgo("rename + exec", 0)
	})

	h.step("regular file to symlink", func() {
		h.src.remove("c.ts")
		h.src.symlink("a.go", "c.ts")
		h.src.addAll()
		h.src.commitDaysAgo("file to symlink", 0)
	})

	h.step("symlink back to regular file", func() {
		h.src.remove("c.ts")
		h.src.write("c.ts", "export const x = 2;\n")
		h.src.addAll()
		h.src.commitDaysAgo("symlink to file", 0)
	})

	h.step("empty commit", func() {
		h.src.git(append(h.src.ident(), "commit", "-q", "--allow-empty", "-m", "empty")...)
	})

	h.step("merge commit", func() {
		h.src.git("checkout", "-q", "-b", "feature")
		h.src.write("feature.go", "package feature\n\nfunc F() {}\n")
		h.src.write("a.go", "package main\n\n// base\n// more\n// from feature\nfunc main() {}\n")
		h.src.addAll()
		h.src.commitDaysAgo("feature work", 0)
		h.src.git("checkout", "-q", "main")
		runGitIn(h.t, h.src.dir, append(h.src.ident(), "GIT_COMMITTER_DATE=@"+strconv.FormatInt(testNow.Unix(), 10), "GIT_AUTHOR_DATE=@"+strconv.FormatInt(testNow.Unix(), 10)), "merge", "--no-ff", "-q", "-m", "merge feature", "feature")
		h.src.git("branch", "-q", "-D", "feature")
	})

	// force-push 回退：merge 提交被丢弃，换成不同内容的新提交。代码量增量
	// 靠 diff 反向套用即可；逐日增量因 prevSHA 不在新链上回落全量。
	h.step("force-push rewind", func() {
		h.src.git("reset", "-q", "--hard", "HEAD~1")
		h.src.write("rewind.go", "package rewind\n\nfunc R() {}\n")
		h.src.write("a.go", "package main\n\n// rewound\nfunc main() {}\n")
		h.src.addAll()
		h.src.commitDaysAgo("rewound", 0)
	})

	// .gitattributes 变更：排除口径可能整体变化，两半都必须回落全量。
	h.step("gitattributes added", func() {
		h.src.write(".gitattributes", "rewind.go linguist-generated\ndocs/** linguist-vendored\n")
		h.src.addAll()
		h.src.commitDaysAgo("attrs on", 0)
	})

	h.step("gitattributes changed", func() {
		h.src.write(".gitattributes", "rewind.go linguist-generated\n")
		h.src.addAll()
		h.src.commitDaysAgo("attrs tweak", 0)
	})

	h.step("gitattributes removed", func() {
		h.src.remove(".gitattributes")
		h.src.addAll()
		h.src.commitDaysAgo("attrs off", 0)
	})

	// 未来时间戳提交：原始 UTC 日入缓存，输出折到今天。
	h.step("future-dated commit", func() {
		h.src.write("future.go", "package future\n\nfunc F() {}\n")
		h.src.addAll()
		h.src.commitDaysAgo("from the future", -2)
	})

	// 跨 UTC 午夜滚窗：时钟拨到次日 00:30，窗口起点前移一天，增量在滚窗后
	// 仍成立且与全量一致。
	prevNow := testNow
	h.c.opts.Now = func() time.Time { return testNow.Add(12*time.Hour + 30*time.Minute) }
	defer func() { h.c.opts.Now = func() time.Time { return prevNow } }()
	h.step("window roll across UTC midnight", func() {
		h.src.write("nextday.go", "package nextday\n\nfunc N() {}\n")
		h.src.addAll()
		h.src.commitDaysAgo("next day", -1)
	})

	// 滚窗后再来一笔普通提交，确认滚窗后的缓存继续可用。
	h.step("post-roll normal commit", func() {
		h.src.write("postroll.go", "package postroll\n\nfunc P() {}\n")
		h.src.addAll()
		h.src.commitDaysAgo("post roll", 0)
	})
}

// TestCodestatsDBLagRebuildHitsCache 落库失败（KnownStatsSHA != sha）后的
// 重试必须直接从缓存重建 Result（零重算），缓存不依赖数据库凭证。
func TestCodestatsDBLagRebuildHitsCache(t *testing.T) {
	h := newEquivHarness(t)
	h.step("cold base", func() {
		h.src.write("a.go", "package main\n\nfunc main() {}\n")
		h.src.addAll()
		h.src.commitDaysAgo("base", 1)
	})
	first := h.syncIncremental()

	retry := h.syncIncremental() // 同 HEAD 再来一轮（上一轮落库失败的重试）
	assertResultsEqual(t, "cache reuse", retry, first)

	// 零重算证明：除远端/本地 ref 查询与体积统计外，没有任何统计动作。
	for _, args := range *h.calls {
		if len(args) == 0 {
			continue
		}
		switch args[0] {
		case "read-tree", "checkout-index", "update-index", "log", "diff", "rev-list", "check-attr":
			t.Fatalf("缓存命中不应重算：%v", args)
		}
	}
}

// TestCodestatsCheckAttrsFailureDoesNotPoisonCache check-attr 有批次失败时：
// 结果照常返回，但缓存不得写有效两半；恢复后下一轮重建有效缓存、再下一轮
// 走增量。
func TestCodestatsCheckAttrsFailureDoesNotPoisonCache(t *testing.T) {
	src := createSourceRepo(t)
	c, root := newTestCollector(t, 2<<30)
	failing := false
	c.opts.GitRun = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		if failing && len(args) > 0 && args[0] == "check-attr" {
			return nil, errors.New("simulated check-attr outage")
		}
		return runGit(ctx, dir, env, args...)
	}
	spec := Spec{RepoKey: "github-default/o/attrfail", CloneURL: src}
	ctx := context.Background()

	// 第一轮：冷建 + attrs 故障 → 两半都不得有效。
	failing = true
	if _, err := c.Sync(ctx, spec); err != nil {
		t.Fatalf("sync with attr failure: %v", err)
	}
	cache := loadRepoCache(filepath.Join(root, "github-default", "o", "attrfail.git"))
	if cache.Code.Valid || cache.Daily.Valid {
		t.Fatalf("attrs 部分失败不得写有效缓存: code=%v daily=%v", cache.Code.Valid, cache.Daily.Valid)
	}

	// 第二轮：故障恢复 → 全量重建有效缓存。
	failing = false
	if _, err := c.Sync(ctx, spec); err != nil {
		t.Fatalf("sync after recovery: %v", err)
	}
	cache = loadRepoCache(filepath.Join(root, "github-default", "o", "attrfail.git"))
	if !cache.Code.Valid || !cache.Daily.Valid {
		t.Fatalf("恢复后必须重建有效缓存: code=%v daily=%v", cache.Code.Valid, cache.Daily.Valid)
	}
	headSHA := cache.Code.HeadSHA

	// 第三轮：新提交 → 增量，结果与删缓存全量一致。
	mustWrite(t, filepath.Join(src, "e.go"), "package e\n")
	runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, "add", "-A")
	runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, "commit", "-q", "-m", "e.go")
	inc := syncForced(t, c, spec)
	cache = loadRepoCache(filepath.Join(root, "github-default", "o", "attrfail.git"))
	if cache.Code.HeadSHA == headSHA {
		t.Fatal("增量轮必须推进缓存 HeadSHA")
	}
	full := syncFullByRemovingCache(t, c, spec, filepath.Join(root, "github-default", "o", "attrfail.git"))
	assertResultsEqual(t, "after attrs recovery", inc, full)
}

// TestCodestatsBareIndexNeverPolluted 全量与增量都走临时 GIT_INDEX_FILE，
// 裸仓主索引必须保持干净（此前 read-tree 直接灌主索引）。
func TestCodestatsBareIndexNeverPolluted(t *testing.T) {
	src := createSourceRepo(t)
	c, root := newTestCollector(t, 2<<30)
	spec := Spec{RepoKey: "github-default/o/noidx", CloneURL: src}
	if _, err := c.Sync(context.Background(), spec); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	mustWrite(t, filepath.Join(src, "f.go"), "package f\n")
	runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, "add", "-A")
	runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, "commit", "-q", "-m", "f.go")
	if _, err := c.Sync(context.Background(), spec); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	// 主索引若被灌入提交树，ls-files 会列出全部文件。
	out := runGitIn(t, filepath.Join(root, "github-default", "o", "noidx.git"), nil, "ls-files")
	if strings.TrimSpace(out) != "" {
		t.Fatalf("裸仓主索引被污染: %q", out)
	}
}

// TestCodestatsIncrementalSkipsFullWork 性能/IO 证明：几百文件上百提交的仓
// 库上，小提交增量必须跳过全树导出（read-tree）与全历史扫描（无界 log），
// 且结果与全量逐字节一致。
func TestCodestatsIncrementalSkipsFullWork(t *testing.T) {
	src := newSrcRepo(t)
	for batch := 0; batch < 120; batch++ {
		for i := 0; i < 3; i++ {
			n := batch*3 + i
			src.write(strconv.Itoa(n)+".go", "package f"+strconv.Itoa(n)+"\n\nfunc F"+strconv.Itoa(n)+"() int { return "+strconv.Itoa(n)+" }\n")
		}
		src.addAll()
		src.commitDaysAgo("batch "+strconv.Itoa(batch), 0)
	}

	c, root := newTestCollector(t, 2<<30)
	calls := captureGitCalls(c)
	spec := Spec{RepoKey: "github-default/o/bulk", CloneURL: src.dir}

	// 冷建：全量路径。
	if _, err := c.Sync(context.Background(), spec); err != nil {
		t.Fatalf("cold sync: %v", err)
	}
	assertHasCall(t, *calls, "read-tree", "冷建必须全量导出")

	// 小提交增量。
	src.write("hotspot.go", "package hotspot\n\nfunc H() {}\n")
	src.addAll()
	src.commitDaysAgo("hot fix", 0)
	*calls = nil
	inc, err := c.Sync(context.Background(), spec)
	if err != nil {
		t.Fatalf("incremental sync: %v", err)
	}
	for _, args := range *calls {
		if len(args) > 0 && args[0] == "read-tree" {
			t.Fatal("增量不得全树导出（出现 read-tree）")
		}
		if len(args) > 0 && args[0] == "log" {
			ranged := false
			for _, a := range args {
				if strings.Contains(a, "..") {
					ranged = true
				}
			}
			if !ranged {
				t.Fatalf("增量逐日必须限定 prevSHA..sha 区间：%v", args)
			}
		}
	}
	assertHasCall(t, *calls, "diff", "增量代码量必须跑 diff --raw")
	assertHasCall(t, *calls, "update-index", "增量导出必须走 update-index --index-info")
	assertHasCall(t, *calls, "check-attr", "增量必须只对变更路径跑 check-attr")

	// 结果字节级一致：删缓存全量重建对照。
	bare := filepath.Join(root, "github-default", "o", "bulk.git")
	full := syncFullByRemovingCache(t, c, spec, bare)
	assertResultsEqual(t, "bulk equivalence", inc.Result, full)
}

// TestCodestatsDailyGitattributesRenameInvalidates 把 .gitattributes 原样改名为
// 普通文件时，diffTouchesGitattributes 必须带 --no-renames 识别旧路径变化并回退
// 全量，将原本被 linguist-generated 排除的历史行数补回。
func TestCodestatsDailyGitattributesRenameInvalidates(t *testing.T) {
	src := newSrcRepo(t)
	src.write(".gitattributes", "gen.go linguist-generated\n")
	src.write("gen.go", "package p\nfunc G() int { return 1 }\n")
	src.write("keep.go", "package p\nfunc K() int { return 2 }\n")
	src.addAll()
	src.commitDaysAgo("init", 2)

	root := t.TempDir()
	c := New(Options{RootDir: root, Now: func() time.Time { return testNow }})
	spec := Spec{RepoKey: "github-default/o/attr-rename", CloneURL: src.dir}
	bare := filepath.Join(root, "github-default", "o", "attr-rename.git")

	first, err := c.Sync(context.Background(), spec)
	if err != nil || first.Result == nil {
		t.Fatalf("cold sync: %v %+v", err, first)
	}

	// 纯改名 .gitattributes -> attrs.txt（内容完全不变，git 默认会判为 R100）。
	src.git("mv", ".gitattributes", "attrs.txt")
	src.commitDaysAgo("rename gitattributes", 0)

	spec.KnownStatsSHA = first.Result.HeadSHA
	inc, err := c.Sync(context.Background(), spec)
	if err != nil || inc.Result == nil {
		t.Fatalf("inc sync after rename: %v %+v", err, inc)
	}
	full := syncFullByRemovingCache(t, c, spec, bare)
	assertResultsEqual(t, "rename .gitattributes", inc.Result, full)
}

func assertHasCall(t *testing.T, calls [][]string, cmd, why string) {
	t.Helper()
	for _, args := range calls {
		if len(args) > 0 && args[0] == cmd {
			return
		}
	}
	t.Fatalf("缺少 %s 调用：%s", cmd, why)
}

// syncForced 强制重算一轮（KnownStatsSHA 置空）。
func syncForced(t *testing.T, c *Collector, spec Spec) *Result {
	t.Helper()
	out, err := c.Sync(context.Background(), spec)
	if err != nil {
		t.Fatalf("forced sync: %v", err)
	}
	if out.Result == nil {
		t.Fatalf("forced outcome: %+v", out)
	}
	return out.Result
}

// syncFullByRemovingCache 删缓存后强制重算（全量重建）。
func syncFullByRemovingCache(t *testing.T, c *Collector, spec Spec, bareDir string) *Result {
	t.Helper()
	if err := os.Remove(cacheFilePath(bareDir)); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove cache: %v", err)
	}
	return syncForced(t, c, spec)
}

// TestCodestatsIncrementalFallsBackWhenLsTreeFails 目标树的 .gitattributes 读
// 不到时必须回落全量：增量导出靠把目标提交的 .gitattributes 灌进临时索引，
// 少了它 checkout-index 不做 working-tree-encoding/eol 转换，计数与全量口径
// 不同，而这份偏差还会被写进缓存继续沿用。回落同时保证不把仓库记 failed。
func TestCodestatsIncrementalFallsBackWhenLsTreeFails(t *testing.T) {
	h := newEquivHarness(t)
	h.src.write("a.txt", "hello\n")
	h.src.write("b.go", "package main\nfunc f() {}\n")
	h.src.addAll()
	h.src.commitDaysAgo("base", 1)
	h.syncIncremental() // 冷建，缓存建立

	// 只让 ls-tree 失败，其余调用仍走真实 git（stdin 能力保留，增量路径可用）。
	realRun := h.c.opts.GitRun
	h.c.opts.GitRun = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "ls-tree" {
			return nil, errors.New("ls-tree boom")
		}
		return realRun(ctx, dir, env, args...)
	}

	h.src.write("a.txt", "hello\nworld\n")
	h.src.addAll()
	h.src.commitDaysAgo("change", 0)

	inc := h.syncIncremental()
	full := h.syncFull()
	// 回落全量的证据：本轮走了全树导出（read-tree），且没有走增量的
	// `checkout-index --stdin` 只导出变更文件那条路径。
	var readTree, incrementalCheckout bool
	for _, call := range *h.calls {
		for _, arg := range call {
			if arg == "read-tree" {
				readTree = true
			}
			if arg == "--stdin" {
				incrementalCheckout = true
			}
		}
	}
	if !readTree || incrementalCheckout {
		t.Fatalf("期望回落全量导出：read-tree=%v 增量导出=%v", readTree, incrementalCheckout)
	}
	assertResultsEqual(t, "ls-tree failure", inc, full)
}
