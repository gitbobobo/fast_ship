// Package sqlitedsn 是生产 SQLite 连接参数的唯一来源：业务库与自身日志库的
// PRAGMA 口径都写在这里，启动代码与基准测试共用同一份，避免手抄漂移。
//
// 内存口径理由：cgroup v1 容器把 mmap 的数据库文件整段计入 active_file，
// `docker stats`（usage - inactive_file）不扣减，百 MB 级库会直接推高容器
// 常驻占用——实证见 docs/internal/database.md。因此 mmap 必须关闭、页缓存
// 取下限、排序溢写交给临时文件（落点由 SQLITE_TMPDIR 指定，镜像指到数据卷）。
package sqlitedsn

// Prod 是业务库的连接串。保留的并发纪律：单连接（SetMaxOpenConns(1)）+
// WAL + busy_timeout 等锁 + 外键开关；内存口径：页缓存 2MB（负值是 KiB）、
// temp_store 落盘、mmap 关闭。
func Prod(base string) string {
	return base + "?_pragma=foreign_keys(1)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=busy_timeout(30000)" +
		"&_pragma=cache_size(-2000)" +
		"&_pragma=temp_store(FILE)" +
		"&_pragma=mmap_size(0)"
}

// SelfLog 是自身日志库（docs/internal/self-logs.md）的连接串：与业务库同口径，
// 页缓存更小（1MB），等待时间短（日志写失败只丢弃计数，不反压业务）。
func SelfLog(base string) string {
	return base + "?_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=cache_size(-1000)" +
		"&_pragma=temp_store(FILE)" +
		"&_pragma=mmap_size(0)"
}
