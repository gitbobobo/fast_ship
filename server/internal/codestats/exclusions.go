package codestats

import (
	"path"
	"strings"
)

// 排除规则：代码量统计（scc）与逐日 numstat 共用同一份判定，保证两个口径
// 看到的代码集合一致。规则与冻结契约（INT-250 design.md）逐条对应。

// lockFileNames 是各类包管理器的锁文件：机器生成、体量大且不表达手工代码量。
var lockFileNames = map[string]bool{
	"pnpm-lock.yaml":    true,
	"package-lock.json": true,
	"yarn.lock":         true,
	"bun.lockb":         true,
	"go.sum":            true,
	"Cargo.lock":        true,
	"composer.lock":     true,
	"poetry.lock":       true,
	"Gemfile.lock":      true,
}

// excludedDirNames 是整棵剪掉的目录：第三方代码与依赖产物。
var excludedDirNames = map[string]bool{
	"vendor":       true,
	"node_modules": true,
}

// excludedSuffixes 是压缩与二进制后缀：不参与代码行统计（scc 自身也会跳过
// 无法识别的二进制，但 numstat 的行数没有这层保护，必须在此统一过滤）。
var excludedSuffixes = []string{
	".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".bmp", ".tiff", ".avif",
	".woff", ".woff2", ".ttf", ".otf", ".eot",
	".zip", ".gz", ".tgz", ".bz2", ".xz", ".7z", ".rar",
	".mp3", ".mp4", ".mov", ".avi", ".webm", ".wav", ".flac",
	".pdf", ".psd", ".ai", ".sketch",
	".exe", ".dll", ".so", ".dylib", ".a", ".o", ".bin",
	".sqlite", ".db", ".woff", ".wasm",
	".min.js", ".min.css", ".map",
}

// isGeneratedBySuffix 兜底识别生成文件命名：文件名按 `.` 切分后任一段是
// `gen`（gen.go / gen.ts / gen.go.txt / x.spec.gen.js 都命中），与
// .gitattributes 的 linguist 标注互补：未标注仓库里的生成文件也按规则排除。
func isGeneratedBySuffix(name string) bool {
	for _, part := range strings.Split(name, ".") {
		if part == "gen" {
			return true
		}
	}
	return false
}

// pathExcluded 纯路径规则判定：git 路径分隔符恒为 /。仓库内相对路径，
// 不带前导 /。
func pathExcluded(repoPath string) bool {
	repoPath = strings.TrimPrefix(repoPath, "/")
	if repoPath == "" {
		return false
	}
	name := path.Base(repoPath)
	if lockFileNames[name] {
		return true
	}
	if isGeneratedBySuffix(name) {
		return true
	}
	for _, suffix := range excludedSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	// 任一祖先目录是 vendor/node_modules 即整文件排除（含
	// third_party/vendor 这类深层命名）。
	for {
		dir := path.Dir(repoPath)
		if dir == "." || dir == "/" {
			break
		}
		if excludedDirNames[path.Base(dir)] {
			return true
		}
		repoPath = dir
	}
	return false
}

// attrExclusions 是 check-attr 一次性判定的 linguist 标注集合：路径 →
// linguist-generated / linguist-vendored 命中。check-attr 在裸仓库上对
// 指定 sha 的树读取 .gitattributes，不自行实现属性匹配。
type attrExclusions map[string]bool

// newAttrExclusions 解析 check-attr -z --all 的输出：NUL 分隔的
// <path> <attr> <value> 三元组流，只命中 linguist-generated /
// linguist-vendored 且值为真的路径。
//
// 真值有两种写法且都算命中：裸属性（`x texture=false`）返回 "set"，显式赋值
// （`x linguist-generated=true`，GitHub 文档推荐的写法）返回 "true"。只认
// "set" 会让最常见的那种标注静默失效。"false"/"unset"/"unspecified" 不算。
func newAttrExclusions(stdout []byte) attrExclusions {
	tokens := strings.Split(string(stdout), "\x00")
	set := make(attrExclusions)
	for i := 0; i+2 < len(tokens); i += 3 {
		p := tokens[i]
		attr := tokens[i+1]
		value := tokens[i+2]
		if p == "" {
			continue
		}
		if (attr == "linguist-generated" || attr == "linguist-vendored") && (value == "set" || value == "true") {
			set[p] = true
		}
	}
	return set
}

// merge 并入另一份判定结果（分批 check-attr 的输出合并）。
func (a attrExclusions) merge(other attrExclusions) {
	for k, v := range other {
		if v {
			a[k] = true
		}
	}
}

// excluded 综合判定：纯路径规则 + linguist 属性标注任一命中即排除。
func (a attrExclusions) excluded(repoPath string) bool {
	if pathExcluded(repoPath) {
		return true
	}
	return a[repoPath]
}
