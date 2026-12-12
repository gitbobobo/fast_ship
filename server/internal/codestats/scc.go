package codestats

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/boyter/scc/v3/processor"
)

// sccMu 串行化 scc processor 调用：processor 是包级全局状态（Format/
// DirFilePaths/SortBy 等都是全局变量），并发调用会互相覆盖配置。
var sccMu sync.Mutex

// freeOSMemoryHeapThreshold 是主动归还堆页的阈值：扫描大仓库会在堆里留下
// 数十 MB 突发对象，但每次 debug.FreeOSMemory 都是一次进程级 STW，小仓库
// 不值得为几 MB 触发。
const freeOSMemoryHeapThreshold = 96 << 20

// 单文件模式分批上限：scc v3.6 在 Files=true 时会把每批全部 *FileJob（含按行
// 分配的 ComplexityLine []int64）保留到该批 Process() 结束；分批扫描把峰值
// 堆内存锁在常量级，避免大仓冷建/全量回退时随总行数线性暴涨。
const (
	sccBatchMaxFiles = 500
	sccBatchMaxBytes = 16 << 20
)

// sccLanguage 是 scc JSON 输出里我们关心的字段（scc 原样输出还有 Bytes/
// Complexity 等，忽略）。
type sccLanguage struct {
	Name    string `json:"Name"`
	Code    int64  `json:"Code"`
	Comment int64  `json:"Comment"`
	Blank   int64  `json:"Blank"`
	Count   int64  `json:"Count"`
}

// sccFileEntry 是 scc 单文件模式（processor.Files = true）下每门语言
// Files 数组里单文件结果中我们关心的字段（Location 是扫描根前缀的完整
// 路径，由调用方裁剪成仓库相对路径）。
type sccFileEntry struct {
	Language string `json:"Language"`
	Location string `json:"Location"`
	Code     int64  `json:"Code"`
	Comment  int64  `json:"Comment"`
	Blank    int64  `json:"Blank"`
}

// sccLanguageWithFiles 是单文件模式下的语言汇总：Files 含每个通过过滤的
// 文件，逐文件汇总与 scc 自己的语言汇总同源。
type sccLanguageWithFiles struct {
	Name  string         `json:"Name"`
	Files []sccFileEntry `json:"Files"`
}

// countFileStats 用 scc 的单文件模式分批统计工作区：返回 仓库相对路径 →
// 单文件代码量。与 countLanguages 共用同一套全局护栏（串行锁、GcFileCount、
// worker 封顶、FreeOSMemory），按文件数与字节数双上限分批限制峰值内存，
// 调用方已按排除规则清理工作区。
func countFileStats(workspaceDir string) (map[string]cachedFileStat, error) {
	if _, err := os.Stat(workspaceDir); err != nil {
		return nil, fmt.Errorf("统计工作区不可读: %w", err)
	}

	batches, err := collectSCCBatches(workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("遍历统计工作区失败: %w", err)
	}
	if len(batches) == 0 {
		return map[string]cachedFileStat{}, nil
	}

	files := make(map[string]cachedFileStat)
	for _, batch := range batches {
		if err := countFileStatsBatch(workspaceDir, batch, files); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// collectSCCBatches 按 sccBatchMaxFiles 与 sccBatchMaxBytes 双上限把工作区
// 普通文件切成多批；单文件本身超字节上限时独占一批（不丢文件）。
func collectSCCBatches(workspaceDir string) ([][]string, error) {
	var batches [][]string
	var cur []string
	var curBytes int64
	err := filepath.WalkDir(workspaceDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		var sz int64
		if info, err := d.Info(); err == nil {
			sz = info.Size()
		}
		if len(cur) > 0 && (len(cur) >= sccBatchMaxFiles || curBytes+sz > sccBatchMaxBytes) {
			batches = append(batches, cur)
			cur = nil
			curBytes = 0
		}
		cur = append(cur, p)
		curBytes += sz
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	return batches, nil
}

// countFileStatsBatch 对单批文件路径执行一次 scc 单文件扫描并把结果写入 dst。
func countFileStatsBatch(workspaceDir string, paths []string, dst map[string]cachedFileStat) error {
	out, err := os.CreateTemp("", "scc-*.json")
	if err != nil {
		return fmt.Errorf("创建统计输出文件失败: %w", err)
	}
	outPath := out.Name()
	out.Close()
	defer os.Remove(outPath)

	sccMu.Lock()
	func() {
		defer func() {
			_ = recover()
		}()
		processor.Format = "json"
		processor.FileOutput = outPath
		processor.DirFilePaths = paths
		processor.IgnoreGenerated = true
		// 忽略文件检查一律关掉：口径是「HEAD 的全部代码行减显式排除清单」，
		// 不能让仓库自带的 .gitignore/.ignore/.sccignore 再暗减一层——被
		// tracked 但匹配 .gitignore 的文件（golden fixture、被模板误伤的
		// 目录）同样属于仓库内容，且那个差异逐仓不同、无法解释。
		processor.GitIgnore = true
		processor.Ignore = true
		processor.SccIgnore = true
		processor.GitModuleIgnore = true
		processor.GcFileCount = math.MaxInt
		processor.FileProcessJobWorkers = 8
		// 单文件模式拿逐文件明细（增量合并靠它）；全局状态锁内改、锁内复位。
		processor.Files = true
		defer func() { processor.Files = false }()
		processor.Process()
	}()
	sccMu.Unlock()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if ms.HeapInuse >= freeOSMemoryHeapThreshold {
		debug.FreeOSMemory()
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		return fmt.Errorf("读取统计结果失败: %w", err)
	}
	var langs []sccLanguageWithFiles
	if err := json.Unmarshal(raw, &langs); err != nil {
		return fmt.Errorf("解析统计结果失败: %w", err)
	}
	for _, lang := range langs {
		for _, f := range lang.Files {
			rel, err := filepath.Rel(workspaceDir, f.Location)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				// 扫描根之外的路径不该出现：拒绝而不是静默丢文件（丢文件
				// 会给出偏小的代码量且无告警）。
				return fmt.Errorf("统计结果路径不在工作区内: %s", f.Location)
			}
			dst[filepath.ToSlash(rel)] = cachedFileStat{
				Language: f.Language,
				Code:     f.Code,
				Comment:  f.Comment,
				Blank:    f.Blank,
			}
		}
	}
	return nil
}

// countLanguages 用 scc 统计工作区目录，聚合成语言明细。单文件明细扫描
// 后由 aggregateFiles 聚合，与增量、缓存命中两条路径完全同口径。调用前
// 调用方已按排除规则清理工作区，scc 看到的就是统计集合本身。
func countLanguages(workspaceDir string) ([]Language, int64, error) {
	files, err := countFileStats(workspaceDir)
	if err != nil {
		return nil, 0, err
	}
	langs, total := aggregateFiles(files)
	return langs, total, nil
}
