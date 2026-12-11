package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// TestCleanStaleSQLiteTempFilesRemovesOnlySpillFiles 钉住启动清理的边界：
// 只删 SQLite 溢写文件（etilqs_*），不动同目录的其它文件与子目录。
func TestCleanStaleSQLiteTempFilesRemovesOnlySpillFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"etilqs_1a2b3c4d", "etilqs_deadbeef-wal"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("spill"), 0o600); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
	}
	keep := []string{"operator-notes.txt", "etilqs"}
	for _, name := range keep {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("keep"), 0o600); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "etilqs_dir"), 0o750); err != nil {
		t.Fatalf("mkdir fixture: %v", err)
	}

	cleanStaleSQLiteTempFiles(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	got := make(map[string]bool, len(entries))
	for _, e := range entries {
		got[e.Name()] = true
	}
	for _, name := range []string{"etilqs_1a2b3c4d", "etilqs_deadbeef-wal"} {
		if got[name] {
			t.Fatalf("溢写文件 %s 未被清理", name)
		}
	}
	for _, name := range append(keep, "etilqs_dir") {
		if !got[name] {
			t.Fatalf("非溢写文件 %s 被误删", name)
		}
	}
}
