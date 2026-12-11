package sqlitedsn

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// 读连接上实际生效的 PRAGMA：PRAGMA 是连接级设置，钉在同一条连接上读，
// 避免池里换了连接。
func readPragmas(t *testing.T, dsn string) map[string]string {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("取连接池失败: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	ctx := context.Background()
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("取连接失败: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	got := make(map[string]string)
	for _, pragma := range []string{"mmap_size", "cache_size", "temp_store", "busy_timeout", "foreign_keys", "journal_mode"} {
		var v string
		if err := conn.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&v); err != nil {
			t.Fatalf("PRAGMA %s: %v", pragma, err)
		}
		got[pragma] = v
	}
	return got
}

// TestProdKeepsMemoryBounded 钉住业务库连接参数的两面：并发纪律（busy_timeout
// + WAL + 外键）没丢，内存口径没被调回去。曾经的 mmap_size(268435456) 让
// 320MB 的库在 cgroup v1 容器里顶起 186MB 常驻 RSS（docs/internal/database.md）。
func TestProdKeepsMemoryBounded(t *testing.T) {
	got := readPragmas(t, Prod(filepath.Join(t.TempDir(), "prod.db")))

	want := map[string]struct{ value, why string }{
		"mmap_size":    {"0", "mmap 必须关闭：cgroup v1 容器把映射页计入 active_file"},
		"cache_size":   {"-2000", "页缓存上限 2MB（负值是 KiB）"},
		"temp_store":   {"1", "1 = FILE，排序/去重溢写临时文件而不是堆在内存"},
		"busy_timeout": {"30000", "单连接串行化靠 busy_timeout 等锁"},
		"foreign_keys": {"1", "外键级联依赖这个开关"},
		"journal_mode": {"wal", "WAL 降低读写互斥"},
	}
	for pragma, w := range want {
		if got[pragma] != w.value {
			t.Fatalf("%s = %s，期望 %s（%s）", pragma, got[pragma], w.value, w.why)
		}
	}
}

// TestSelfLogKeepsMemoryBounded 自身日志库与业务库同口径，只是页缓存更小、
// 等锁更短。
func TestSelfLogKeepsMemoryBounded(t *testing.T) {
	got := readPragmas(t, SelfLog(filepath.Join(t.TempDir(), "self_logs.db")))

	want := map[string]struct{ value, why string }{
		"mmap_size":    {"0", "mmap 必须关闭：cgroup v1 容器把映射页计入 active_file"},
		"cache_size":   {"-1000", "页缓存上限 1MB（负值是 KiB）"},
		"temp_store":   {"1", "1 = FILE"},
		"busy_timeout": {"5000", "日志写失败只丢弃计数，不反压业务"},
		"journal_mode": {"wal", "WAL 降低读写互斥"},
	}
	for pragma, w := range want {
		if got[pragma] != w.value {
			t.Fatalf("%s = %s，期望 %s（%s）", pragma, got[pragma], w.value, w.why)
		}
	}
}
