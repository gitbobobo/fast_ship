package codestats

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"sync"

	"github.com/boyter/scc/v3/processor"
)

// sccMu 串行化 scc processor 调用：processor 是包级全局状态（Format/
// DirFilePaths/SortBy 等都是全局变量），并发调用会互相覆盖配置。
var sccMu sync.Mutex

// sccLanguage 是 scc JSON 输出里我们关心的字段（scc 原样输出还有 Bytes/
// Complexity 等，忽略）。
type sccLanguage struct {
	Name    string `json:"Name"`
	Code    int64  `json:"Code"`
	Comment int64  `json:"Comment"`
	Blank   int64  `json:"Blank"`
	Count   int64  `json:"Count"`
}

// countLanguages 用 scc 统计工作区目录：JSON 写临时文件（规避 stdout 混入
// 服务日志），IgnoreGenerated 叠加 scc 自带的生成文件识别。调用前调用方已
// 按排除规则清理工作区，scc 看到的就是统计集合本身。
func countLanguages(workspaceDir string) ([]Language, int64, error) {
	// 输入路径在 Process 内部不存在会 os.Exit(1)，先自证目录在（正常路径
	// 恒成立，防御当前工作区被并发清掉把整个进程带崩）。
	if _, err := os.Stat(workspaceDir); err != nil {
		return nil, 0, fmt.Errorf("统计工作区不可读: %w", err)
	}

	out, err := os.CreateTemp("", "scc-*.json")
	if err != nil {
		return nil, 0, fmt.Errorf("创建统计输出文件失败: %w", err)
	}
	outPath := out.Name()
	out.Close()
	defer os.Remove(outPath)

	sccMu.Lock()
	func() {
		defer func() {
			// scc 内部 goroutine 的 panic 无法在本 goroutine 捕获，但主
			// 流程的 panic（如读取中途目录消失）按错误收敛，不让服务崩。
			_ = recover()
		}()
		processor.Format = "json"
		processor.FileOutput = outPath
		processor.DirFilePaths = []string{workspaceDir}
		processor.IgnoreGenerated = true
		// 忽略文件检查一律关掉：口径是「HEAD 的全部代码行减显式排除清单」，
		// 不能让仓库自带的 .gitignore/.ignore/.sccignore 再暗减一层——被
		// tracked 但匹配 .gitignore 的文件（golden fixture、被模板误伤的
		// 目录）同样属于仓库内容，且那个差异逐仓不同、无法解释。
		processor.GitIgnore = true
		processor.Ignore = true
		processor.SccIgnore = true
		processor.GitModuleIgnore = true
		// 禁止 scc 在处理满万个文件时调用 debug.SetGCPercent(-1) 永久关闭
		// 宿主进程 GC（库模式下未调 ConfigureGc，其内部 gcPercent 保持 -1）。
		processor.GcFileCount = math.MaxInt
		// 限制扫描并发度，避免 4*NumCPU 个 worker 并行读大文件抬高容器峰值内存。
		processor.FileProcessJobWorkers = 2
		processor.DirectoryWalkerJobWorkers = 2
		processor.Process()
	}()
	sccMu.Unlock()
	// 扫描大仓库会在堆里留下数十 MB 的突发对象；主动 GC 并把页归还操作
	// 系统，避免长驻进程的 RSS/Swap 被一次性突发抬住不降。
	debug.FreeOSMemory()

	raw, err := os.ReadFile(outPath)
	if err != nil {
		return nil, 0, fmt.Errorf("读取统计结果失败: %w", err)
	}
	var langs []sccLanguage
	if err := json.Unmarshal(raw, &langs); err != nil {
		return nil, 0, fmt.Errorf("解析统计结果失败: %w", err)
	}
	items := make([]Language, 0, len(langs))
	var total int64
	for _, l := range langs {
		items = append(items, Language{
			Name:    l.Name,
			Code:    l.Code,
			Comment: l.Comment,
			Blank:   l.Blank,
			Files:   int(l.Count),
		})
		total += l.Code
	}
	return items, total, nil
}
