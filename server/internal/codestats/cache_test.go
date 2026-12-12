package codestats

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRepoCacheRoundTrip 写读往返：两半字段逐项一致，路径键经 hex 无损。
func TestRepoCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	rc := &repoCache{
		Code: codeCache{
			Valid:   true,
			HeadSHA: "abc123",
			Files: map[string]cachedFileStat{
				cachePathKey("main.go"):    {Language: "Go", Code: 3, Comment: 1, Blank: 2},
				cachePathKey("sub/b.py"):   {Language: "Python", Code: 1},
				cachePathKey("bad\xff.go"): {Language: "Go", Code: 9}, // 非 UTF-8 路径
			},
		},
		Daily: dailyCache{
			Valid:       true,
			HeadSHA:     "abc123",
			WindowDays:  30,
			WindowStart: "2026-05-17",
			ByDate: map[string]DailyChange{
				"2026-06-15": {Date: "2026-06-15", Additions: 4, Deletions: 1},
				"2026-06-20": {Date: "2026-06-20", Additions: 7}, // 未来日原样保留
			},
		},
	}
	storeRepoCache(dir, rc)

	got := loadRepoCache(dir)
	if got.Version != cacheVersion {
		t.Fatalf("version=%d", got.Version)
	}
	if got.Code.HeadSHA != "abc123" || len(got.Code.Files) != 3 {
		t.Fatalf("code half mismatch: %+v", got.Code)
	}
	if st := got.Code.Files[cachePathKey("bad\xff.go")]; st.Code != 9 || st.Language != "Go" {
		t.Fatalf("非 UTF-8 路径键丢失或损坏: %v", st)
	}
	if got.Daily.WindowStart != "2026-05-17" || len(got.Daily.ByDate) != 2 {
		t.Fatalf("daily half mismatch: %+v", got.Daily)
	}
	if d := got.Daily.ByDate["2026-06-15"]; d.Additions != 4 || d.Deletions != 1 {
		t.Fatalf("daily entry mismatch: %+v", d)
	}
}

// 缓存是可丢弃副本：文件缺失、损坏、版本不匹配一律返回零值缓存回落全量。
func TestRepoCacheDroppedOnCorruptionOrVersionMismatch(t *testing.T) {
	dir := t.TempDir()
	rc := &repoCache{Code: codeCache{Valid: true, HeadSHA: "x"}, Daily: dailyCache{Valid: true, HeadSHA: "x"}}
	storeRepoCache(dir, rc)

	// 版本不匹配：整体丢弃。
	raw, err := os.ReadFile(cacheFilePath(dir))
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	plain, err := io.ReadAll(gz)
	if err != nil {
		t.Fatalf("gunzip read: %v", err)
	}
	mutated := strings.Replace(string(plain), `"version":1`, `"version":999`, 1)
	if mutated == string(plain) {
		t.Fatal("version 字段未找到，fixture 失效")
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(mutated)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cacheFilePath(dir), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadRepoCache(dir); got.Code.Valid || got.Daily.Valid {
		t.Fatalf("版本不匹配必须整体丢弃: %+v", got)
	}

	// 内容损坏（非 gzip）。
	if err := os.WriteFile(cacheFilePath(dir), []byte("not gzip at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadRepoCache(dir); got.Code.Valid || got.Daily.Valid {
		t.Fatalf("损坏内容必须丢弃: %+v", got)
	}

	// JSON 半截。
	storeRepoCache(dir, rc)
	raw, _ = os.ReadFile(cacheFilePath(dir))
	if err := os.WriteFile(cacheFilePath(dir), raw[:len(raw)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadRepoCache(dir); got.Code.Valid || got.Daily.Valid {
		t.Fatalf("截断 JSON 必须丢弃: %+v", got)
	}

	// 文件缺失。
	if err := os.Remove(cacheFilePath(dir)); err != nil {
		t.Fatal(err)
	}
	if got := loadRepoCache(dir); got.Code.Valid || got.Daily.Valid {
		t.Fatalf("缺失必须等价于零值: %+v", got)
	}
}

// 原子写：同目录临时文件 + rename，落盘后不残留 *.tmp。
func TestRepoCacheAtomicWriteLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		storeRepoCache(dir, &repoCache{Code: codeCache{Valid: true, HeadSHA: "x"}})
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "codestats-cache.json.gz" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("目录应只剩缓存文件本体，got %v", names)
	}
}

// 缓存随 Remove() 自动删除：文件在裸仓目录内。
func TestRepoCacheRemovedWithClone(t *testing.T) {
	src := createSourceRepo(t)
	c, root := newTestCollector(t, 2<<30)
	if _, err := c.Sync(context.Background(), Spec{RepoKey: "fj-1/o/cacheable", CloneURL: src}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	cachePath := cacheFilePath(filepath.Join(root, "fj-1", "o", "cacheable.git"))
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("sync 后缓存文件必须存在: %v", err)
	}
	if err := c.Remove("fj-1/o/cacheable"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("Remove 必须连带删掉缓存: %v", err)
	}
}

// 聚合：语言按名称排序、逐项累加；两条路径（增量/全量）共用同一实现，
// 输出顺序确定。
func TestAggregateFiles(t *testing.T) {
	files := map[string]cachedFileStat{
		cachePathKey("a.go"):  {Language: "Go", Code: 2, Comment: 1, Blank: 3},
		cachePathKey("b.go"):  {Language: "Go", Code: 4, Blank: 1},
		cachePathKey("c.py"):  {Language: "Python", Code: 7},
		cachePathKey("d.txt"): {Language: "Text", Code: 0},
	}
	langs, total := aggregateFiles(files)
	if total != 13 {
		t.Fatalf("total=%d, want 13", total)
	}
	if len(langs) != 3 {
		t.Fatalf("langs=%d", len(langs))
	}
	if langs[0].Name != "Go" || langs[0].Code != 6 || langs[0].Comment != 1 || langs[0].Blank != 4 || langs[0].Files != 2 {
		t.Fatalf("Go 聚合错: %+v", langs[0])
	}
	if langs[1].Name != "Python" || langs[1].Code != 7 || langs[1].Files != 1 {
		t.Fatalf("Python 聚合错: %+v", langs[1])
	}
	if langs[2].Name != "Text" {
		t.Fatalf("排序错: %+v", langs)
	}
}

// assembleDaily：未来日折到今天、缺日补 0、固定窗口条数升序。
func TestAssembleDailyFoldsFutureDays(t *testing.T) {
	start := testNow.AddDate(0, 0, -2).Truncate(24 * time.Hour)
	todayStr := testNow.Format("2006-01-02")
	future := testNow.AddDate(0, 0, 5).Format("2006-01-02")
	byDate := map[string]DailyChange{
		start.Format("2006-01-02"): {Additions: 1},
		future:                     {Additions: 5, Deletions: 2},
	}
	daily := assembleDaily(byDate, start, todayStr, 3)
	if len(daily) != 3 {
		t.Fatalf("len=%d", len(daily))
	}
	if daily[0].Date != start.Format("2006-01-02") || daily[0].Additions != 1 {
		t.Fatalf("day0=%+v", daily[0])
	}
	// 中间日：缺日补 0。
	if daily[1].Date != start.AddDate(0, 0, 1).Format("2006-01-02") || daily[1].Additions != 0 || daily[1].Deletions != 0 {
		t.Fatalf("day1=%+v", daily[1])
	}
	// 未来日折到今天。
	if daily[2].Date != todayStr || daily[2].Additions != 5 || daily[2].Deletions != 2 {
		t.Fatalf("day2=%+v, want 未来日折进今天", daily[2])
	}
}
