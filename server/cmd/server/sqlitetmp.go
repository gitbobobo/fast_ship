package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// sqliteTempFilePrefix 是 SQLite（unix VFS）临时文件的前缀：排序/去重的
// TEMP B-TREE 溢写文件叫 etilqs_<hex><suffix>。
const sqliteTempFilePrefix = "etilqs_"

// cleanStaleSQLiteTempFiles 删掉 tmpDir 下上次进程被强杀（OOM/SIGKILL）时
// 留下的 SQLite 溢写文件。SQLite 只在正常关闭时删除临时文件，残留会一直
// 吃数据卷容量，直到大查询溢写与业务写入一起报错。
//
// 该目录按约定只由本进程的 SQLite 使用（SQLITE_TMPDIR 指到数据卷），启动时
// 清残留是安全的；两个实例共用一个数据卷时会互相删对方的临时文件，这与
// SQLite 自身多进程共用临时目录的限制一致（同一卷本来也不该被两个实例同时打开）。
func cleanStaleSQLiteTempFiles(tmpDir string, log *slog.Logger) {
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		log.Warn("读取 SQLite 临时目录失败", slog.String("dir", tmpDir), slog.String("error", err.Error()))
		return
	}
	removed := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), sqliteTempFilePrefix) {
			continue
		}
		if err := os.Remove(filepath.Join(tmpDir, e.Name())); err != nil {
			log.Warn("清理 SQLite 残留临时文件失败",
				slog.String("dir", tmpDir), slog.String("file", e.Name()), slog.String("error", err.Error()))
			continue
		}
		removed++
	}
	if removed > 0 {
		log.Info("已清理 SQLite 残留临时文件", slog.String("dir", tmpDir), slog.Int("count", removed))
	}
}
