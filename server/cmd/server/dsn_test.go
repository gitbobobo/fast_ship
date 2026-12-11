package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TestDatabaseDSNKeepsMemoryBounded 钉住业务库连接参数的两面：保留的并发纪律
// （busy_timeout + WAL + 外键）没丢，内存口径没被调回去。曾经的
// mmap_size(268435456) 让 320MB 的库在 cgroup v1 容器里顶起 186MB 常驻 RSS
// （实证见 docs/internal/database.md）。
func TestDatabaseDSNKeepsMemoryBounded(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(databaseDSN(filepath.Join(t.TempDir(), "fast_ship.db"))), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("取连接池失败: %v", err)
	}
	defer sqlDB.Close()

	// PRAGMA 是连接级设置，钉在同一条连接上读，避免池里换了连接。
	ctx := context.Background()
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("取连接失败: %v", err)
	}
	defer conn.Close()

	ints := []struct {
		pragma string
		want   int64
		why    string
	}{
		{"PRAGMA mmap_size", 0, "mmap 必须关闭：cgroup v1 容器把映射页计入 active_file"},
		{"PRAGMA cache_size", -2000, "页缓存上限 2MB（负值是 KiB）"},
		{"PRAGMA temp_store", 1, "1 = FILE，排序/去重溢写临时文件而不是堆在内存"},
		{"PRAGMA busy_timeout", 30000, "单连接串行化靠 busy_timeout 等锁"},
		{"PRAGMA foreign_keys", 1, "外键级联依赖这个开关"},
	}
	for _, c := range ints {
		var got int64
		if err := conn.QueryRowContext(ctx, c.pragma).Scan(&got); err != nil {
			t.Fatalf("%s: %v", c.pragma, err)
		}
		if got != c.want {
			t.Fatalf("%s = %d，期望 %d（%s）", c.pragma, got, c.want, c.why)
		}
	}

	var journalMode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode = %q，期望 wal", journalMode)
	}
}
