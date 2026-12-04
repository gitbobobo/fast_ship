package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// 全局 CORS（`*`）继续服务站内 REST/Web，但必须跳过 MCP/OAuth 协议路径：
// 那些路径的允许来源由 MCPOriginCORS 逐条校验（INT-245）。
func TestCORSSkipsMCPProtocolPaths(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(CORS())
	r.Any("/api/echo", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	for _, path := range []string{
		"/mcp",
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server",
		"/oauth/authorize",
		"/oauth/deny",
		"/oauth/register",
		"/oauth/token",
	} {
		p := path
		r.Any(p, func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	}

	req := httptest.NewRequest(http.MethodGet, "/api/echo", nil)
	req.Header.Set("Origin", "https://anywhere.example.com")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("站内路由应保留全局 * CORS，得到 %q", got)
	}

	for _, path := range []string{
		"/mcp",
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server",
		"/oauth/authorize",
		"/oauth/deny",
		"/oauth/register",
		"/oauth/token",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Origin", "https://anywhere.example.com")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("%s 不应由全局 CORS 写 ACAO，得到 %q", path, got)
		}
	}
}

func TestIsMCPCORSPath(t *testing.T) {
	for _, path := range []string{
		"/mcp",
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server",
		"/oauth/authorize",
		"/oauth/deny",
		"/oauth/register",
		"/oauth/token",
	} {
		if !IsMCPCORSPath(path) {
			t.Fatalf("%s 应由 MCPOriginCORS 接管", path)
		}
	}
	for _, path := range []string{
		"/",
		"/api/auth/login",
		"/oauth/consent",
		"/oauth/authorizations",
		"/.well-known/oauth-protected-resource-extra",
	} {
		if IsMCPCORSPath(path) {
			t.Fatalf("%s 不应跳过全局 CORS", path)
		}
	}
}
