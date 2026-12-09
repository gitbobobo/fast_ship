package codestats

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 固定「今天」：窗口与提交日期全部相对它构造，断言不随时钟漂移。
var testNow = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

// runGitIn 测试内跑 git，失败即致命（夹具建立失败没有继续断言的意义）。
func runGitIn(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	full := append(os.Environ(), env...)
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = full
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("git %s: %v\nstderr: %s", strings.Join(args, " "), err, ee.Stderr)
		}
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return string(out)
}

// newTestCollector 真实 git 采集器：根目录在 t.TempDir() 下，时钟固定。
func newTestCollector(t *testing.T, maxBytes int64) (*Collector, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "repos")
	opts := Options{RootDir: root, MaxRepoBytes: maxBytes, Now: func() time.Time { return testNow }}
	return New(opts), root
}

// createSourceRepo 建一个内容与提交日期可控的源仓库：
//   - 40 天前：a.go（Code=2 Comment=1 Blank=1）
//   - 3 天前：排除规则夹具（锁文件 / *.gen.* / linguist 标注 / vendor /
//     node_modules / .min.js / 未知后缀 linguist 命中）
//   - 今天：a.go → b.go 重命名（+1/−1）+ 二进制 png + c.py（+1）
//
// 返回仓库路径；默认分支恒为 main。
func createSourceRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	git := func(env []string, args ...string) {
		t.Helper()
		runGitIn(t, dir, env, args...)
	}
	ident := []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}
	at := func(daysAgo int) string {
		return "@" + strconv.FormatInt(testNow.AddDate(0, 0, -daysAgo).Unix(), 10)
	}
	commit := func(msg string, daysAgo int) {
		git([]string{"GIT_COMMITTER_DATE=" + at(daysAgo), "GIT_AUTHOR_DATE=" + at(daysAgo)},
			append(ident, "commit", "-m", msg)...)
	}

	git(nil, append(ident, "init", "-b", "main")...)
	git(nil, append(ident, "add", ".")...)
	mustWrite(t, filepath.Join(dir, "a.go"), "package main\n\n// c\nfunc main() {}\n")
	git(nil, append(ident, "add", ".")...)
	commit("old base", 40)

	mustWrite(t, filepath.Join(dir, ".gitattributes"), "notes.data linguist-generated\nvendor/** linguist-vendored\n")
	mustWrite(t, filepath.Join(dir, "gen.gen.ts"), "export {};\n")
	mustWrite(t, filepath.Join(dir, "pnpm-lock.yaml"), "lockfileVersion: 1\n")
	mustWrite(t, filepath.Join(dir, "notes.data"), "generated table\n")
	mustWrite(t, filepath.Join(dir, "bundle.min.js"), "var x=1;\n")
	mustWrite(t, filepath.Join(dir, "logo.png"), "\x89PNG\r\n\x1a\nbinary")
	if err := os.MkdirAll(filepath.Join(dir, "vendor"), 0o750); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "vendor", "v.go"), "package v\n")
	if err := os.MkdirAll(filepath.Join(dir, "node_modules"), 0o750); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "node_modules", "index.js"), "module.exports=1;\n")
	git(nil, append(ident, "add", "-A")...)
	commit("excluded fixtures", 3)

	if err := os.Rename(filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")); err != nil {
		t.Fatal(err)
	}
	// 改名同时改一行内容：纯改名提交的 numstat 是 0 0，只有带修改才有行数。
	mustWrite(t, filepath.Join(dir, "b.go"), "package main\n\n// c2\nfunc main() {}\n")
	mustWrite(t, filepath.Join(dir, "c.py"), "print('x')\n")
	git(nil, append(ident, "add", "-A")...)
	commit("rename + python", 0)
	return dir
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
		t.Fatal(err)
	}
}

// Sync 全链路：克隆 → 未变化跳过 → 新提交触发 fetch + 重算。语言只含排除
// 后的 Go/Python，逐日窗口固定 30 条、按 UTC committer date 归日。
func TestCodestatsSyncCloneFetchHeadChangeAndStats(t *testing.T) {
	src := createSourceRepo(t)
	c, root := newTestCollector(t, 2<<30)
	spec := Spec{RepoKey: "github-default/o/r", CloneURL: src}

	// 首轮：全新克隆 + 全量统计。
	out, err := c.Sync(context.Background(), spec)
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if !out.Cloned || !out.HeadChanged || out.Result == nil {
		t.Fatalf("first sync outcome: %+v", out)
	}
	res := out.Result
	if res.DefaultBranch != "main" || res.HeadSHA == "" {
		t.Fatalf("branch/head: %+v", res)
	}
	// 排除后只剩 Go（a.go: 2 code）+ Python（c.py: 1 code）。
	if res.CodeLines != 3 {
		t.Fatalf("code_lines=%d, want 3（锁文件/gen/vendor/node_modules/min/二进制/linguist 全部排除）", res.CodeLines)
	}
	names := map[string]Language{}
	for _, l := range res.Languages {
		names[l.Name] = l
	}
	go_, ok := names["Go"]
	if !ok || go_.Code != 2 || go_.Comment != 1 || go_.Blank != 1 || go_.Files != 1 {
		t.Fatalf("Go language: %+v", go_)
	}
	py, okPy := names["Python"]
	if !okPy || py.Code != 1 || py.Files != 1 {
		t.Fatalf("Python language: %+v", py)
	}

	// 逐日：窗口固定 30 条；今天 +2/−1（重命名 b.go 的 +1/−1 与 c.py 的 +1，
	// 二进制 png 跳过）；3 天前夹具提交全被排除为 0；窗口外（40 天前）不计。
	if len(res.Daily) != 30 {
		t.Fatalf("daily=%d, want 30", len(res.Daily))
	}
	todayStr := testNow.UTC().Format("2006-01-02")
	threeAgo := testNow.AddDate(0, 0, -3).UTC().Format("2006-01-02")
	first := res.Daily[0].Date
	if first != testNow.AddDate(0, 0, -29).UTC().Format("2006-01-02") {
		t.Fatalf("window start=%s", first)
	}
	byDate := map[string]DailyChange{}
	for _, d := range res.Daily {
		byDate[d.Date] = d
	}
	if d := byDate[todayStr]; d.Additions != 2 || d.Deletions != 1 {
		t.Fatalf("today=%+v, want +2/−1", d)
	}
	// 3 天前夹具提交的文件全部被排除，唯独 .gitattributes 本身保留（排除
	// 规则不覆盖它，2 行内容即 +2/−0）。
	if d := byDate[threeAgo]; d.Additions != 2 || d.Deletions != 0 {
		t.Fatalf("3-days-ago=%+v, want +2/−0（只剩 .gitattributes 本身）", d)
	}
	if d := byDate[first]; d.Additions != 0 || d.Deletions != 0 {
		t.Fatalf("window start must be empty: %+v", d)
	}

	// 第二轮：HEAD 无变化，且已落库统计就是这个提交（KnownStatsSHA），不重算。
	spec.KnownStatsSHA = res.HeadSHA
	out, err = c.Sync(context.Background(), spec)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if out.Cloned || out.HeadChanged || out.Result != nil {
		t.Fatalf("unchanged outcome: %+v", out)
	}

	// 本地 ref 已到远端但库里统计落后（上一轮 fetch 后被杀/写库失败）：旧
	// 快照不能因「HEAD 没变」永久冒充最新结果，必须重算。
	spec.KnownStatsSHA = "0000000000000000000000000000000000000000"
	out, err = c.Sync(context.Background(), spec)
	if err != nil {
		t.Fatalf("stale stats sync: %v", err)
	}
	if out.Result == nil || out.Result.HeadSHA != res.HeadSHA {
		t.Fatalf("stale stats must recompute at same HEAD: %+v", out)
	}
	spec.KnownStatsSHA = res.HeadSHA

	// 第三轮：远端新提交 → fetch + 重算。
	mustWrite(t, filepath.Join(src, "d.go"), "package d\n")
	runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, "add", "-A")
	runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, "commit", "-m", "d.go")
	out, err = c.Sync(context.Background(), spec)
	if err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if out.Cloned || !out.HeadChanged || out.Result == nil {
		t.Fatalf("changed outcome: %+v", out)
	}
	if out.Result.CodeLines != 4 {
		t.Fatalf("code_lines after change=%d, want 4", out.Result.CodeLines)
	}
	if _, err := os.Stat(filepath.Join(root, "github-default", "o", "r.git")); err != nil {
		t.Fatalf("bare clone must stay at <root>/<repoKey>.git: %v", err)
	}
}

// 令牌不落地：凭证只经 GIT_CONFIG_* 环境变量进入 git；克隆出的 .git/config
// 与命令行参数都看不到令牌。
func TestCodestatsTokenNeverPersists(t *testing.T) {
	src := createSourceRepo(t)
	// file://localhost/... 走作用域注入分支（scheme+host 齐全），本地路径
	// 形态的克隆只会落到全局 http.extraheader 兜底。
	cloneURL := "file://localhost" + src
	c, root := newTestCollector(t, 2<<30)
	type gitCall struct {
		env  []string
		args []string
	}
	var calls []gitCall
	c.opts.GitRun = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		calls = append(calls, gitCall{env: env, args: args})
		return runGit(ctx, dir, env, args...)
	}
	spec := Spec{
		RepoKey:     "github-default/o/private",
		CloneURL:    cloneURL,
		HeaderName:  "Authorization",
		HeaderValue: "token SUPERSECRET123",
	}
	if _, err := c.Sync(context.Background(), spec); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(calls) == 0 {
		t.Fatal("git 调用必须发生过")
	}
	// 远端访问（ls-remote/clone/fetch）必须带凭证环境变量；所有调用的
	// 命令行参数（ps 可见面）都不得出现令牌。
	remoteCalls := 0
	for i, call := range calls {
		joinedArgs := strings.Join(call.args, " ")
		if strings.Contains(joinedArgs, "SUPERSECRET123") {
			t.Fatalf("call %d 令牌出现在命令行参数：%s", i, joinedArgs)
		}
		if len(call.args) == 0 {
			continue
		}
		remote := call.args[0] == "ls-remote" || call.args[0] == "clone" || call.args[0] == "fetch"
		joinedEnv := strings.Join(call.env, "\n")
		if remote {
			remoteCalls++
			if !strings.Contains(joinedEnv, "GIT_TERMINAL_PROMPT=0") {
				t.Fatalf("远端 call %d 缺少 GIT_TERMINAL_PROMPT=0：%s", i, joinedEnv)
			}
			if !strings.Contains(joinedEnv, "GIT_CONFIG_COUNT=1") ||
				!strings.Contains(joinedEnv, "GIT_CONFIG_VALUE_0=Authorization: token SUPERSECRET123") {
				t.Fatalf("远端 call %d 凭证环境变量未注入：%s", i, joinedEnv)
			}
		} else if strings.Contains(joinedEnv, "SUPERSECRET123") {
			t.Fatalf("本地调用 %d 不该携带凭证：%s", i, joinedEnv)
		}
	}
	if remoteCalls == 0 {
		t.Fatal("必须有远端 git 调用")
	}
	// .git/config 与全部仓库文件不得含令牌；作用域键按 scheme+host 归一。
	config, err := os.ReadFile(filepath.Join(root, "github-default", "o", "private.git", "config"))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if strings.Contains(string(config), "SUPERSECRET123") || strings.Contains(string(config), "extraheader") {
		t.Fatalf("令牌泄漏进 .git/config：\n%s", config)
	}
	for _, call := range calls {
		if strings.Contains(strings.Join(call.env, "\n"), "GIT_CONFIG_KEY_0=http.extraheader") {
			t.Fatalf("凭证必须按 scheme+host 作用域注入，不能全局：\n%s", call.env)
		}
	}
}

// 体积闸门：MaxRepoBytes=1 的极小仓库必触 ErrRepoTooLarge，且克隆被删掉
// （不再占磁盘）。体积取 count-objects 的 size+size-pack。
func TestCodestatsErrRepoTooLarge(t *testing.T) {
	src := createSourceRepo(t)
	c, root := newTestCollector(t, 1)
	spec := Spec{RepoKey: "github-default/o/huge", CloneURL: src}
	_, err := c.Sync(context.Background(), spec)
	if !errors.Is(err, ErrRepoTooLarge) {
		t.Fatalf("want ErrRepoTooLarge, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "github-default", "o", "huge.git")); !os.IsNotExist(statErr) {
		t.Fatalf("超限克隆必须被删除, stat err=%v", statErr)
	}
	// 错误信息面向用户（可进 ErrorMessage 直接展示）。
	if !strings.Contains(err.Error(), "上限") {
		t.Fatalf("用户可见原因缺失：%v", err)
	}
}

// git 不可用：默认 runner 把 exec 找不到命令收敛为 ErrNoGit。
func TestCodestatsErrNoGit(t *testing.T) {
	t.Setenv("PATH", "")
	c := New(Options{RootDir: filepath.Join(t.TempDir(), "repos"), Now: func() time.Time { return testNow }})
	_, err := c.Sync(context.Background(), Spec{RepoKey: "github-default/o/r", CloneURL: "/tmp/x"})
	if !errors.Is(err, ErrNoGit) {
		t.Fatalf("want ErrNoGit, got %v", err)
	}
}

// Remove 幂等且清空祖先目录；List 枚举现存 RepoKey 并顺手清空层级。
func TestCodestatsRemoveAndList(t *testing.T) {
	src := createSourceRepo(t)
	c, root := newTestCollector(t, 2<<30)
	ctx := context.Background()
	if _, err := c.Sync(ctx, Spec{RepoKey: "fj-1/o/alpha", CloneURL: src}); err != nil {
		t.Fatalf("sync alpha: %v", err)
	}
	if _, err := c.Sync(ctx, Spec{RepoKey: "fj-1/o/beta", CloneURL: src}); err != nil {
		t.Fatalf("sync beta: %v", err)
	}
	if _, err := c.Sync(ctx, Spec{RepoKey: "github-default/o/gamma", CloneURL: src}); err != nil {
		t.Fatalf("sync gamma: %v", err)
	}
	keys, err := c.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(keys) != 3 || keys[0] != "fj-1/o/alpha" || keys[1] != "fj-1/o/beta" || keys[2] != "github-default/o/gamma" {
		t.Fatalf("keys=%v", keys)
	}

	// Remove：目录删掉、无兄弟的 owner/integration 层级一并清掉。
	if err := c.Remove("github-default/o/gamma"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "github-default")); !os.IsNotExist(err) {
		t.Fatalf("空祖先目录必须被清理, stat err=%v", err)
	}
	if err := c.Remove("github-default/o/gamma"); err != nil {
		t.Fatalf("remove must be idempotent: %v", err)
	}
	keys, _ = c.List()
	if len(keys) != 2 {
		t.Fatalf("keys after remove=%v", keys)
	}

	// List 顺手清空层级：手工建一个空 integration/owner 链后再 List。
	if err := os.MkdirAll(filepath.Join(root, "gone", "o"), 0o750); err != nil {
		t.Fatal(err)
	}
	keys, _ = c.List()
	if len(keys) != 2 {
		t.Fatalf("keys=%v", keys)
	}
	if _, err := os.Stat(filepath.Join(root, "gone")); !os.IsNotExist(err) {
		t.Fatalf("List 必须清掉空祖先目录, stat err=%v", err)
	}

	// RepoKey 不合法直接拒绝（路径安全）。
	if _, err := c.Sync(ctx, Spec{RepoKey: "../escape", CloneURL: src}); err == nil {
		t.Fatal("path traversal repo key must be rejected")
	}
}

// -z numstat 解析：三种版面（普通记录、重命名记录、无变更提交）都要对，
// 路径按 NUL 原样取（可含制表符/换行，不能被 C 风格引号污染）。
func TestCodestatsParseNumstatZ(t *testing.T) {
	const today = "2026-06-15"
	const sha1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const sha2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ct := time.Date(2026, 6, 10, 3, 4, 5, 0, time.UTC).Unix()
	ctStr := strconv.FormatInt(ct, 10)

	out := sha1 + "\t" + ctStr + "\n" +
		"1\t0\tvendor/中.go\x00" +
		"2\t1\tweird\tname\n.go\x00" +
		"0\t0\t\x00old.go\x00new.go\x00" +
		"-\t-\tlogo.png\x00" +
		"\x00" +
		sha2 + "\t" + ctStr + "\x00" // 无变更提交：格式行直接以 NUL 收尾

	records, err := parseNumstatZ([]byte(out), today)
	if err != nil {
		t.Fatalf("parseNumstatZ: %v", err)
	}
	want := []numstatRecord{
		{day: "2026-06-10", adds: 1, dels: 0, path: "vendor/中.go"},
		{day: "2026-06-10", adds: 2, dels: 1, path: "weird\tname\n.go"},
		{day: "2026-06-10", adds: 0, dels: 0, path: "new.go"},
	}
	if len(records) != len(want) {
		t.Fatalf("records=%+v, want %+v", records, want)
	}
	for i := range want {
		if records[i] != want[i] {
			t.Fatalf("record %d = %+v, want %+v", i, records[i], want[i])
		}
	}

	// 未来时间按今天兜底（时钟漂移不落进不存在的桶）。
	future := sha1 + "\t" + strconv.FormatInt(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), 10) + "\n" +
		"1\t1\ta.go\x00\x00"
	got, err := parseNumstatZ([]byte(future), today)
	if err != nil || len(got) != 1 || got[0].day != today {
		t.Fatalf("future timestamp must clamp to today: %+v (err=%v)", got, err)
	}
}

// -z 版面是 git 的未文档化输出：版面一变必须报错，不能静默丢记录给出偏小
// 的增删数（错数比报错难查得多）。
func TestCodestatsParseNumstatZRejectsMalformedLayout(t *testing.T) {
	const today = "2026-06-15"
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ct := strconv.FormatInt(time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC).Unix(), 10)

	cases := map[string]string{
		"缺删除列":    sha + "\t" + ct + "\n1\t",
		"缺路径分隔":   sha + "\t" + ct + "\n1\t0\ta.go",
		"重命名缺新路径": sha + "\t" + ct + "\n0\t0\t\x00old.go\x00",
		"截断在半条记录": sha + "\t" + ct + "\n1\t0\ta.go\x00" + sha + "\t" + ct + "\n2\t",
	}
	for name, out := range cases {
		if _, err := parseNumstatZ([]byte(out), today); err == nil {
			t.Fatalf("%s: 版面异常必须返回 error", name)
		}
	}
}

func TestCodestatsPathExcluded(t *testing.T) {
	excluded := []string{
		"pnpm-lock.yaml", "package-lock.json", "yarn.lock", "bun.lockb",
		"go.sum", "Cargo.lock", "composer.lock", "poetry.lock", "Gemfile.lock",
		"gen.gen.ts", "x.spec.gen.js", "a.min.js", "b.min.css", "bundle.map",
		"gen.go", "gen.ts", "gen.go.txt", "api/types.gen.go",
		"logo.png", "font.woff2", "archive.zip", "video.mp4", "blob.bin",
		"vendor/v.go", "third/vendor/lib.py", "node_modules/index.js",
		"deep/nested/node_modules/x.ts",
	}
	for _, p := range excluded {
		if !pathExcluded(p) {
			t.Fatalf("%q 必须被排除", p)
		}
	}
	kept := []string{
		"main.go", "src/utils.ts", "docs/README.md", "generator/main.go",
		"src/gen/main.go", "vendor.txt", "vendorlike/x.go", "general.go",
		"gentle/generate.go", "docs/generate.md",
	}
	for _, p := range kept {
		if pathExcluded(p) {
			t.Fatalf("%q 不应被排除", p)
		}
	}
}

// check-attr -z --all 的 NUL 三元组解析：只有 linguist-* 且 set 的路径命中。
func TestCodestatsNewAttrExclusions(t *testing.T) {
	raw := "notes.data\x00linguist-generated\x00set\x00" +
		"vendor/v.go\x00linguist-vendored\x00set\x00" +
		"docs/gen.md\x00linguist-generated\x00true\x00" +
		"main.go\x00linguist-generated\x00unset\x00" +
		"keep.md\x00linguist-generated\x00false\x00" +
		"a.py\x00text-auto\x00set\x00"
	set := newAttrExclusions([]byte(raw))
	if !set["notes.data"] || !set["vendor/v.go"] {
		t.Fatalf("set 命中缺失：%v", set)
	}
	// `linguist-generated=true` 是 GitHub 文档的推荐写法，必须与裸属性同效。
	if !set["docs/gen.md"] {
		t.Fatalf("显式 =true 标注未命中：%v", set)
	}
	if set["main.go"] || set["keep.md"] || set["a.py"] {
		t.Fatalf("unset/false/无关属性不得命中：%v", set)
	}
	// 分批合并。
	set.merge(newAttrExclusions([]byte("b.py\x00linguist-vendored\x00set\x00")))
	if !set["b.py"] {
		t.Fatalf("merge 缺失：%v", set)
	}
}

// git 非零退出时错误必须带 stderr 首行：只留「exit status 128」用户看不出是
// 仓库不存在、无权限还是网络不通（仪表盘的失败徽章直接展示这句话）。
func TestCodestatsGitErrorCarriesStderr(t *testing.T) {
	// 回环的 1 端口恒拒连，不依赖外网。
	_, err := runGit(context.Background(), t.TempDir(), nil,
		"ls-remote", "--symref", "http://127.0.0.1:1/nope.git", "HEAD")
	if err == nil {
		t.Fatal("期望连接失败，实际成功")
	}
	var cmdErr *gitCommandError
	if !errors.As(err, &cmdErr) {
		t.Fatalf("期望 *gitCommandError，实际 %T: %v", err, err)
	}
	if cmdErr.Error() == "" || strings.Contains(cmdErr.Error(), "exit status") {
		t.Fatalf("错误文案应来自 stderr 首行而不是退出码：%q", cmdErr.Error())
	}
	if cmdErr.Unwrap() == nil {
		t.Fatal("Unwrap 链断裂：调用方还需能判定底层错误")
	}
}

// RootDir 一律绝对化：相对路径会让 git 在 RootDir 下再套一层（默认配置的
// ./data/... 推出 data/repos），克隆落到 data/repos/data/repos/... 后
// rev-parse 与清理都找不到它。
func TestCodestatsRootDirAbsolutized(t *testing.T) {
	c := New(Options{RootDir: filepath.Join("data", "repos")})
	if !filepath.IsAbs(c.opts.RootDir) {
		t.Fatalf("RootDir must be absolute, got %q", c.opts.RootDir)
	}
	if !strings.HasSuffix(c.opts.RootDir, filepath.Join("data", "repos")) {
		t.Fatalf("absolutized RootDir lost its tail: %q", c.opts.RootDir)
	}
}

// 导出树里的符号链接必须在统计前物理删掉：scc 自己遍历目录，跟链接既能读到
// 导出目录之外的内容，也能把树外文件算进代码量。
func TestCodestatsPruneNonRegularFiles(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real.go")
	mustWrite(t, real, "package real\n")
	link := filepath.Join(root, "link.go")
	if err := os.Symlink("/etc/hosts", link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	pruneNonRegularFiles(root)

	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("symlink must be removed, lstat err=%v", err)
	}
	if _, err := os.Stat(real); err != nil {
		t.Fatalf("regular file must stay: %v", err)
	}
}

// 集成自定义 CA 经 GIT_SSL_CAINFO 交给 git：临时 PEM 内容一致、场次结束即删，
// 没配 CA 时不注入任何环境项（系统 CA 生效）。
func TestCodestatsCustomCAEnv(t *testing.T) {
	if env, cleanup, err := caEnv(Spec{}); err != nil || env != nil || cleanup == nil {
		t.Fatalf("no CA: env=%v err=%v", env, err)
	}

	const pem = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	env, cleanup, err := caEnv(Spec{CACertPEM: pem})
	if err != nil {
		t.Fatalf("caEnv: %v", err)
	}
	if len(env) != 1 || !strings.HasPrefix(env[0], "GIT_SSL_CAINFO=") {
		t.Fatalf("env=%v", env)
	}
	path := strings.TrimPrefix(env[0], "GIT_SSL_CAINFO=")
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != pem {
		t.Fatalf("temp CA file: %q err=%v", raw, err)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temp CA must be removed after the round: %v", err)
	}
}

// 口径是「HEAD 的全部代码行减显式排除清单」：被 tracked 但匹配 .gitignore 的
// 文件仍然属于仓库内容，不能被仓库自带的忽略文件再暗减一层。
func TestCodestatsCountsTrackedButIgnoredFiles(t *testing.T) {
	src := t.TempDir()
	runGitIn(t, src, nil, "init", "-q", "-b", "main")
	mustWrite(t, filepath.Join(src, ".gitignore"), "secret.go\n")
	mustWrite(t, filepath.Join(src, "secret.go"), "package secret\n\nfunc S() int { return 1 }\n")
	commit := func(msg string) {
		runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, "add", "-f", "-A")
		runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, "commit", "-q", "-m", msg)
	}
	commit("tracked but ignored")

	c, root := newTestCollector(t, 2<<30)
	out, err := c.Sync(context.Background(), Spec{RepoKey: "github-default/o/ignored", CloneURL: src})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if out.Result == nil || out.Result.CodeLines < 2 {
		t.Fatalf("tracked-but-ignored file must be counted, got %+v", out.Result)
	}
	if _, err := os.Stat(filepath.Join(root, "github-default", "o", "ignored.git")); err != nil {
		t.Fatalf("clone path: %v", err)
	}
}

// 窗口内最老的提交是空提交时，git -z 的末尾停在头行上（没有块分隔）。这是
// 合法版面：把它当截断会让健康仓库每轮都记 failed，两卡同时失去该仓。
func TestCodestatsDailyHandlesEmptyOldestCommit(t *testing.T) {
	src := t.TempDir()
	runGitIn(t, src, nil, "init", "-q", "-b", "main")
	git := func(args ...string) {
		runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, args...)
	}
	// 最老的提交：空提交（--allow-empty 不产生 numstat 记录）
	git("commit", "-q", "--allow-empty", "-m", "empty")
	mustWrite(t, filepath.Join(src, "a.go"), "package a\n")
	git("add", "-A")
	git("commit", "-q", "-m", "add a")

	c, _ := newTestCollector(t, 2<<30)
	out, err := c.Sync(context.Background(), Spec{RepoKey: "github-default/o/emptyoldest", CloneURL: src})
	if err != nil {
		t.Fatalf("sync: %v（空提交在最老处不该让整仓记 failed）", err)
	}
	if out.Result == nil {
		t.Fatal("expected stats")
	}
	today := testNow.UTC().Format("2006-01-02")
	var found bool
	for _, d := range out.Result.Daily {
		if d.Date == today {
			found = true
			if d.Additions != 1 || d.Deletions != 0 {
				t.Fatalf("today=%+v, want +1/−0", d)
			}
		}
	}
	if !found {
		t.Fatal("today 一行必须存在")
	}
}

// 含非 ASCII 路径的仓库：vendor/ 下的中文文件在逐日增删里也必须被排除。
// git 非 -z 输出会给这类路径加引号并按 C 风格转义，那种字符串所有排除规则
// 都会失配（review P2），逐日卡就会和「代码规模」卡口径不一致。
func TestCodestatsDailySkipsExcludedNonASCIIPaths(t *testing.T) {
	src := t.TempDir()
	runGitIn(t, src, nil, "init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(src, "vendor"), 0o750); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(src, "vendor", "中.go"), "package v\n")
	mustWrite(t, filepath.Join(src, "keep.go"), "package keep\n")
	commit := func(msg string) {
		runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, "add", "-A")
		runGitIn(t, src, []string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, "commit", "-q", "-m", msg)
	}
	commit("first")
	mustWrite(t, filepath.Join(src, "vendor", "中.go"), "package v\n\nfunc A() {}\n")
	mustWrite(t, filepath.Join(src, "keep.go"), "package keep\n\nfunc B() {}\n")
	commit("second")

	c, _ := newTestCollector(t, 2<<30)
	out, err := c.Sync(context.Background(), Spec{RepoKey: "github-default/o/cjk", CloneURL: src})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if out.Result == nil {
		t.Fatal("expected stats")
	}
	today := testNow.UTC().Format("2006-01-02")
	for _, d := range out.Result.Daily {
		if d.Date != today {
			continue
		}
		// keep.go: 首个提交 +1、第二个提交 +2；vendor/中.go 的两笔（+1、+2）必须不计。
		if d.Additions != 3 || d.Deletions != 0 {
			t.Fatalf("today=%+v, want +3/−0（vendor 下的中文路径被排除）", d)
		}
	}
	// 代码行只算代码（不含空行）：keep.go 是 package + func 两行。
	if out.Result.CodeLines != 2 {
		t.Fatalf("code_lines=%d, want 2（只有 keep.go）", out.Result.CodeLines)
	}
}
