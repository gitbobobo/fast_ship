package codestats

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"testing"

	"github.com/boyter/scc/v3/processor"
)

// TestCountLanguagesDoesNotDisableHostGC 回归守护：scc v3.6.0 库模式下未调用
// ConfigureGc，默认 GcFileCount=10000、gcPercent=-1，一旦文件数达阈值会调
// debug.SetGCPercent(-1) 永久关闭整个服务的 GC。把阈值压到 1 即可确定性复现。
func TestCountLanguagesDoesNotDisableHostGC(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.go", "b.go"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("package main\nfunc f() {}\n"), 0644); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
	}

	origGC := debug.SetGCPercent(50)
	defer debug.SetGCPercent(origGC)

	origThreshold := processor.GcFileCount
	processor.GcFileCount = 1
	defer func() { processor.GcFileCount = origThreshold }()

	langs, total, err := countLanguages(dir)
	if err != nil {
		t.Fatalf("countLanguages: %v", err)
	}
	if total == 0 || len(langs) == 0 {
		t.Fatalf("expected non-empty language counts, got langs=%v total=%d", langs, total)
	}

	gotGC := debug.SetGCPercent(50)
	if gotGC != 50 {
		t.Fatalf("countLanguages mutated host GOGC: want 50, got %d", gotGC)
	}
}

// TestCountFileStatsDoesNotGrowSCCGlobals 回归守护：scc 的 Process() 每次都会
// 调 ProcessConstants()，而它只往 ExtensionToLanguage 追加、从不重置。分批
// 扫描因此必须每批复位这份全局映射，否则常驻进程每轮全量统计都长出一份副本
// （553 个键 ≈ 1MB），与本 PR 的降内存目标相反。顺带钉住批次收尾不留指向
// 已删除临时工作区的全局状态（scc 对不存在的路径会 os.Exit(1)）。
func TestCountFileStatsDoesNotGrowSCCGlobals(t *testing.T) {
	dir := t.TempDir()
	// 跨两批（sccBatchMaxFiles+1 个小文件），让 Process() 至少调两次。
	for i := 0; i <= sccBatchMaxFiles; i++ {
		path := filepath.Join(dir, "f"+strconv.Itoa(i)+".go")
		if err := os.WriteFile(path, []byte("package main\nfunc f() {}\n"), 0644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}

	entries := func() int {
		total := 0
		for _, langs := range processor.ExtensionToLanguage {
			total += len(langs)
		}
		return total
	}

	first, err := countFileStats(dir)
	if err != nil {
		t.Fatalf("countFileStats: %v", err)
	}
	if len(first) != sccBatchMaxFiles+1 {
		t.Fatalf("expected %d files counted, got %d", sccBatchMaxFiles+1, len(first))
	}
	afterFirst := entries()

	second, err := countFileStats(dir)
	if err != nil {
		t.Fatalf("countFileStats second: %v", err)
	}
	if len(second) != len(first) {
		t.Fatalf("second scan counted %d files, want %d", len(second), len(first))
	}
	if afterSecond := entries(); afterSecond != afterFirst {
		t.Fatalf("ExtensionToLanguage 随调用增长：首轮 %d 条，次轮 %d 条", afterFirst, afterSecond)
	}

	// 批次收尾复位：不把临时工作区路径留给后续调用（scc 对已删路径 os.Exit）。
	if len(processor.DirFilePaths) != 0 || processor.FileOutput != "" || processor.Files {
		t.Fatalf("scc 全局态未复位：DirFilePaths=%v FileOutput=%q Files=%v",
			processor.DirFilePaths, processor.FileOutput, processor.Files)
	}
}
