package main

// databaseDSN 是业务库的连接参数。此三条 PRAGMA 取低内存口径：页缓存 2MB
// （cache_size 负值为 KiB）、temp_store 落盘、mmap 关闭。cgroup v1 容器会把
// mmap 的数据库文件整段计入 active_file，docker stats（usage - inactive_file）
// 不扣减，百 MB 级库会直接推高容器常驻占用——实证见 docs/internal/database.md，
// 回调前先确认部署环境不是内存受限的 cgroup v1 容器。
//
// 改这里要同步 internal/repository 的 benchProductionDSNQuery（基准按生产
// 口径建库），并由 TestDatabaseDSNKeepsMemoryBounded 钉住。
func databaseDSN(path string) string {
	return path + "?_pragma=foreign_keys(1)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=busy_timeout(30000)" +
		"&_pragma=cache_size(-2000)" +
		"&_pragma=temp_store(FILE)" +
		"&_pragma=mmap_size(0)"
}
