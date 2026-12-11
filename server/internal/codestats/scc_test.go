package codestats

import (
	"os"
	"path/filepath"
	"runtime/debug"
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
