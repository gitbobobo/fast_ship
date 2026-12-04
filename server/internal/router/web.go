package router

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
)

func setupWebRoutes(r *gin.Engine, webDistDir string) {
	if strings.TrimSpace(webDistDir) == "" {
		return
	}

	indexPath := filepath.Join(webDistDir, "index.html")
	if !isFile(indexPath) {
		return
	}

	r.NoRoute(func(c *gin.Context) {
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
			c.Status(http.StatusNotFound)
			return
		}

		requestPath := path.Clean("/" + strings.TrimPrefix(c.Request.URL.Path, "/"))
		if requestPath == "/api" || strings.HasPrefix(requestPath, "/api/") {
			c.Status(http.StatusNotFound)
			return
		}

		if requestPath != "/" {
			candidate, ok := resolveWebPath(webDistDir, requestPath)
			if !ok {
				c.Status(http.StatusNotFound)
				return
			}
			if isFile(candidate) {
				c.File(candidate)
				return
			}
			if path.Ext(requestPath) != "" {
				c.Status(http.StatusNotFound)
				return
			}
		}

		applyAuthPageHeaders(c, requestPath)
		c.File(indexPath)
	})
}

// applyAuthPageHeaders 只给授权/登录页的 HTML 加防嵌入头（INT-245）：
// `/oauth/authorize`、`/oauth/consent` 与 `/login` 在 OAuth 登录流程里会被
// 第三方客户端打开，必须拒绝被任何页面嵌入（点击劫持），也不能被缓存。
// 其余站内页面的响应头不变。
//
// 路径判定不区分大小写：前端路由按大小写不敏感匹配，`/OAuth/Authorize`
// 同样会渲染授权页，必须拿到同一套防护。
func applyAuthPageHeaders(c *gin.Context, requestPath string) {
	switch strings.ToLower(requestPath) {
	case "/oauth/authorize", "/oauth/consent":
		setFrameGuardHeaders(c.Writer.Header())
		// 带授权上下文的页面不入缓存（含 code_challenge 等一次性参数）。
		c.Writer.Header().Set("Cache-Control", "no-store")
	case "/login":
		setFrameGuardHeaders(c.Writer.Header())
		// 登录页在授权流程里带 ?next= 回跳地址：属于授权上下文时才禁缓存。
		if isOAuthAuthorizeNext(c.Request.URL.Query().Get("next")) {
			c.Writer.Header().Set("Cache-Control", "no-store")
		}
	}
}

// setFrameGuardHeaders 拒绝页面被嵌入。CSP 用独立的一条策略追加，不拼接
// 已有策略：多条 CSP 头是「同时生效」，而段式拼接里已有的
// `frame-ancestors 'self'` 会长期赢过我们追加的 `'none'`。
func setFrameGuardHeaders(header http.Header) {
	header.Add("Content-Security-Policy", "frame-ancestors 'none'")
	header.Set("X-Frame-Options", "DENY")
}

// isOAuthAuthorizeNext 判定登录页的 next 回跳地址是否指向授权页（即本次请求
// 处于授权上下文）。next 是本服务内的相对路径，只看它解析后的路径并忽略
// 大小写与尾部斜杠，避免用共享前缀的其他页面冒充授权上下文。
func isOAuthAuthorizeNext(next string) bool {
	next = strings.TrimSpace(next)
	if next == "" {
		return false
	}
	if idx := strings.IndexAny(next, "?#"); idx >= 0 {
		next = next[:idx]
	}
	switch strings.ToLower(strings.TrimSuffix(next, "/")) {
	case "/oauth/authorize", "/oauth/consent":
		return true
	default:
		return false
	}
}

func resolveWebPath(baseDir, requestPath string) (string, bool) {
	relativePath := strings.TrimPrefix(requestPath, "/")
	relativePath = filepath.FromSlash(relativePath)

	candidate := filepath.Join(baseDir, relativePath)
	rel, err := filepath.Rel(baseDir, candidate)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return candidate, true
}

func isFile(filePath string) bool {
	info, err := os.Stat(filePath)
	if err != nil {
		return false
	}
	return !info.IsDir()
}
