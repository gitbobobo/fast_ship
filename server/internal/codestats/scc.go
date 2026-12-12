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
// 分配的 ComplexityLine []int64）保留到该批 Process() 结束；真正的峰值内存
// 边界是字节上限（源码 1 字节⇒按行分配的 8 字节量级），文件数上限只为切
// 批次粒度——取 2000 让「大量小文件」的仓库少调几次 Process()（每次都要
// 重建语言 Trie），又不把单批的行数堆放大。
const (
	sccBatchMaxFiles = 2000
	sccBatchMaxBytes = 16 << 20
)

// sccExtensionBaseline 是 ProcessConstants() 首个产出（干净的扩展名→语言
// 映射）的快照，受 sccMu 保护。scc 的 Process() 每次都会调 ProcessConstants()，
// 而它只做 `ExtensionToLanguage[ext] = append(...)` 从不重置：分批扫描会让
// 这份全局 map 每次调用都长出一个副本（553 个键 ≈ 1MB），常驻进程里单调
// 增长。首批结束后快照、后续每批结束复位，保证与「每仓只调一次」旧行为
// 等价。
var sccExtensionBaseline map[string][]string

// runSCC 在已持 sccMu 的前提下调用一次 scc 并复位全部全局态：路径与输出
// 文件指向的临时目录随后就被删，留着只会让任何漏重置的调用踩到 Process()
// 里 os.Stat 失败后的 os.Exit(1)。复位用 defer 而不是 Process() 之后的普通
// 语句：调用方用 recover 吞掉 scc 的 panic 后还会继续跑下一批，panic 路径
// 同样必须回到干净全局态。
func runSCC(paths []string, outPath string) {
	defer func() {
		processor.Files = false
		processor.DirFilePaths = nil
		processor.FileOutput = ""
		restoreExtensionBaseline()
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
	// 禁止 scc 在处理满万个文件时调用 debug.SetGCPercent(-1) 永久关闭宿主
	// 进程 GC（库模式下未调 ConfigureGc，其内部 gcPercent 保持 -1）。
	processor.GcFileCount = math.MaxInt
	// 并发读文件的 worker 封顶 8（默认 4*NumCPU，12 核就是 48）：每个
	// worker 持有一份文件内容，数量翻倍直接放大峰值内存。
	processor.FileProcessJobWorkers = 8
	// 单文件模式拿逐文件明细（增量合并靠它）。
	processor.Files = true

	processor.Process()
}

// restoreExtensionBaseline 首批结束后快照干净的扩展名映射，之后每批把
// scc 追加出的副本丢掉，恢复成快照（保留首份的条目与次序，包括同扩展名
// 多语言的原始重复项）。
func restoreExtensionBaseline() {
	if sccExtensionBaseline == nil {
		sccExtensionBaseline = make(map[string][]string, len(processor.ExtensionToLanguage))
		for ext, langs := range processor.ExtensionToLanguage {
			sccExtensionBaseline[ext] = append([]string(nil), langs...)
		}
		return
	}
	for ext := range processor.ExtensionToLanguage {
		if _, ok := sccExtensionBaseline[ext]; !ok {
			delete(processor.ExtensionToLanguage, ext)
		}
	}
	for ext, langs := range sccExtensionBaseline {
		processor.ExtensionToLanguage[ext] = append([]string(nil), langs...)
	}
}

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
// 普通文件切成多批；单文件本身超字节上限时独占一批（不丢文件）。取不到
// 文件大小的路径直接跳过：逐个文件交给 scc 后，它的 Process() 会 os.Stat
// 每条路径，失败就 os.Exit(1) 带走整个进程——宁可少计一个文件，也不能让
// 一个瞬间消失的临时文件把常驻服务打挂。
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
		info, err := d.Info()
		if err != nil {
			return nil // 统计前后文件消失：跳过，不交给 scc
		}
		sz := info.Size()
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
		runSCC(paths, outPath)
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
