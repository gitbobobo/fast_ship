package codestats

// 裸仓内可丢弃的统计缓存：把上一提交的单文件代码量与逐日增量记下来，让
// 下一轮 Sync 在同 HEAD 时零重算、小幅提交时只重算变更文件，免去每小时
// 全树导出 + 全量 scc + 全历史 numstat 的 IO 风暴。
//
// 不变量：
//   - 缓存是可丢弃副本，不是落库凭证：任何读取失败、损坏、版本不匹配都
//     静默回落全量统计，绝不因缓存故障让 Sync 失败。
//   - 只有本轮统计完整（checkAttrs 无批次失败）的代码量/逐日部分才会被
//     标记有效写入；两半互相独立，各自可单独失效回退。
//   - 缓存文件落在裸仓目录内，Collector.Remove() 删克隆时自动带走。

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// cacheVersion 统计口径版本：排除规则、聚合方式或 scc 行为变更时 +1，
// 旧缓存整体失效回落全量。
const cacheVersion = 1

// cachedFileStat 单文件代码量（scc 单文件模式的单条结果）。
type cachedFileStat struct {
	Language string `json:"lang"`
	Code     int64  `json:"code"`
	Comment  int64  `json:"comment"`
	Blank    int64  `json:"blank"`
}

// codeCache 代码量缓存：HeadSHA 对应提交的单文件明细。Files 的键是
// cachePathKey 编码后的仓库路径。
type codeCache struct {
	Valid   bool                      `json:"valid"`
	HeadSHA string                    `json:"head_sha"`
	Files   map[string]cachedFileStat `json:"files"`
}

// dailyCache 逐日量缓存：ByDate 保存原始 UTC 日（未来日不提前折算，输出
// 给调用方时再折到今天）。WindowStart 是缓存已完整覆盖的最早 UTC 日。
type dailyCache struct {
	Valid       bool                   `json:"valid"`
	HeadSHA     string                 `json:"head_sha"`
	WindowDays  int                    `json:"window_days"`
	WindowStart string                 `json:"window_start"`
	ByDate      map[string]DailyChange `json:"by_date"`
}

// repoCache 缓存文件的整体结构；Code 与 Daily 两半互相独立。
type repoCache struct {
	Version int        `json:"version"`
	Code    codeCache  `json:"code"`
	Daily   dailyCache `json:"daily"`
}

// cacheFilePath 缓存落点在裸仓目录内：随 Collector.Remove() 删克隆自动删除。
func cacheFilePath(bareDir string) string {
	return filepath.Join(bareDir, "codestats-cache.json.gz")
}

// loadRepoCache 读取缓存；文件缺失、损坏、gzip/JSON 解析失败或版本不匹配
// 一律返回零值缓存（两半都无效），由调用方回落全量。
func loadRepoCache(bareDir string) *repoCache {
	drop := &repoCache{}
	raw, err := os.ReadFile(cacheFilePath(bareDir))
	if err != nil {
		return drop
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return drop
	}
	data, err := io.ReadAll(gz)
	_ = gz.Close()
	if err != nil {
		return drop
	}
	var rc repoCache
	if err := json.Unmarshal(data, &rc); err != nil {
		return drop
	}
	if rc.Version != cacheVersion {
		return drop
	}
	return &rc
}

// storeRepoCache 原子写缓存：gzip 后写同目录临时文件再 os.Rename 原子替换，
// 读方永远不会看到半截文件。写入失败静默放弃——缓存缺失只会让下一轮回落
// 全量，不值得为此打断统计主链路。
func storeRepoCache(bareDir string, rc *repoCache) {
	rc.Version = cacheVersion
	data, err := json.Marshal(rc)
	if err != nil {
		return
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return
	}
	if err := zw.Close(); err != nil {
		return
	}
	tmp, err := os.CreateTemp(bareDir, "codestats-cache-*.tmp")
	if err != nil {
		return
	}
	name := tmp.Name()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return
	}
	if err := os.Rename(name, cacheFilePath(bareDir)); err != nil {
		_ = os.Remove(name)
	}
}

// cachePathKey 把 git 路径无损编码成缓存键。git 路径是原始字节，可能不是
// 合法 UTF-8，直接当 JSON 键会被 encoding/json 替换成 U+FFFD 丢字节；hex
// 编码原始字节保证任意路径都能无损落盘、原样读回。
func cachePathKey(repoPath string) string {
	return hex.EncodeToString([]byte(repoPath))
}

// aggregateFiles 从单文件统计聚合语言明细与总代码行。全量、增量、缓存命中
// 三条路径共用这一个聚合，保证产出口径逐字节一致。语言按名称排序，输出
// 顺序确定、与统计路径无关。
func aggregateFiles(files map[string]cachedFileStat) ([]Language, int64) {
	agg := make(map[string]*Language)
	var total int64
	for _, st := range files {
		l := agg[st.Language]
		if l == nil {
			l = &Language{Name: st.Language}
			agg[st.Language] = l
		}
		l.Code += st.Code
		l.Comment += st.Comment
		l.Blank += st.Blank
		l.Files++
		total += st.Code
	}
	names := make([]string, 0, len(agg))
	for name := range agg {
		names = append(names, name)
	}
	sort.Strings(names)
	langs := make([]Language, 0, len(names))
	for _, name := range names {
		langs = append(langs, *agg[name])
	}
	return langs, total
}

// foldByDate 把缓存聚合折进输出窗口视角：未来日折到今天，其余原样。
func foldByDate(byDate map[string]DailyChange, todayStr string) map[string]DailyChange {
	folded := make(map[string]DailyChange, len(byDate))
	for day, v := range byDate {
		if day > todayStr {
			day = todayStr
		}
		f := folded[day]
		f.Date = day
		f.Additions += v.Additions
		f.Deletions += v.Deletions
		folded[day] = f
	}
	return folded
}

// assembleDaily 从聚合组装窗口输出：固定 windowDays 条升序含今天，缺日补 0。
func assembleDaily(byDate map[string]DailyChange, start time.Time, todayStr string, windowDays int) []DailyChange {
	folded := foldByDate(byDate, todayStr)
	daily := make([]DailyChange, 0, windowDays)
	for offset := 0; offset < windowDays; offset++ {
		date := start.AddDate(0, 0, offset).Format("2006-01-02")
		if entry, ok := folded[date]; ok {
			daily = append(daily, entry)
			continue
		}
		daily = append(daily, DailyChange{Date: date})
	}
	return daily
}

// cloneByDate 复制一份过期日已清理（< startStr）的聚合；未来日保留。
func cloneByDate(byDate map[string]DailyChange, startStr string) map[string]DailyChange {
	out := make(map[string]DailyChange, len(byDate))
	for day, v := range byDate {
		if day < startStr {
			continue
		}
		out[day] = v
	}
	return out
}
