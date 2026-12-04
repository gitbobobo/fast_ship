package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/godbobo/fast_ship/server/internal/config"
)

// MCP/OAuth 协议端点的 Origin/CORS 中间件（INT-245 B1/B2）：允许来源只有
// public_url 的 origin 与 server.mcp_allowed_origins，预检在 Bearer 之前
// 204，非法来源在 Bearer 之前 403，其余站内路由的全局 `*` 不变。

func mcpCORSRequest(t *testing.T, env *routerTestEnv, method, path string, headers map[string][]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for k, values := range headers {
		for _, v := range values {
			req.Header.Add(k, v)
		}
	}
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	return rec
}

func mcpCORSPreflightHeaders(origin, requestedMethod, requestedHeaders string) map[string][]string {
	headers := map[string][]string{
		"Origin":                        {origin},
		"Access-Control-Request-Method": {requestedMethod},
	}
	if requestedHeaders != "" {
		headers["Access-Control-Request-Headers"] = []string{requestedHeaders}
	}
	return headers
}

// varyContains 判断 Vary 头是否包含某个字段名（大小写不敏感，可能是多个
// Vary 行或多个逗号分隔值）。
func varyContains(values []string, field string) bool {
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(item), field) {
				return true
			}
		}
	}
	return false
}

func TestMCPCORSPreflightOnMCP(t *testing.T) {
	env := oauthEnv(t)

	rec := mcpCORSRequest(t, env, http.MethodOptions, "/mcp",
		mcpCORSPreflightHeaders("https://fs.example.com", "POST", "authorization, content-type, mcp-protocol-version"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("合法预检应 204，得到 %d %s", rec.Code, rec.Body.String())
	}
	header := rec.Header()
	if got := header.Get("Access-Control-Allow-Origin"); got != "https://fs.example.com" {
		t.Fatalf("应精确回显 Origin，得到 %q", got)
	}
	if got := header.Get("Access-Control-Allow-Methods"); got != "POST" {
		t.Fatalf("/mcp 预检只应开放 POST，得到 %q", got)
	}
	wantHeaders := "Accept, Authorization, Content-Type, MCP-Protocol-Version, Mcp-Method, Mcp-Name"
	if got := header.Get("Access-Control-Allow-Headers"); got != wantHeaders {
		t.Fatalf("允许请求头白名单错误: got %q, want %q", got, wantHeaders)
	}
	if got := header.Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("不应开 credentials，得到 %q", got)
	}
	if got := header.Get("Access-Control-Allow-Origin"); strings.Contains(got, "*") {
		t.Fatalf("不应使用通配符，得到 %q", got)
	}
	for _, field := range []string{"Origin", "Access-Control-Request-Method", "Access-Control-Request-Headers"} {
		if !varyContains(header.Values("Vary"), field) {
			t.Fatalf("预检 Vary 应包含 %s，得到 %v", field, header.Values("Vary"))
		}
	}
	if got := header.Get("Access-Control-Max-Age"); got == "" {
		t.Fatalf("预检应给出 Max-Age")
	}
}

// 不合法的预检（方法不在该路由支持范围、请求头不在白名单）403，且在 Bearer
// 之前拒绝。
func TestMCPCORSPreflightRejectsUnsupportedMethodAndHeaders(t *testing.T) {
	env := oauthEnv(t)

	rec := mcpCORSRequest(t, env, http.MethodOptions, "/mcp",
		mcpCORSPreflightHeaders("https://fs.example.com", "GET", ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("/mcp 预检 GET 应 403，得到 %d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("拒绝时不应回显 Origin，得到 %q", got)
	}

	rec = mcpCORSRequest(t, env, http.MethodOptions, "/mcp",
		mcpCORSPreflightHeaders("https://fs.example.com", "POST", "x-custom-header"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("非白名单请求头预检应 403，得到 %d", rec.Code)
	}

	// 元数据路由只开放 GET：预检 POST 拒绝；注册/换令牌只开放 POST。
	rec = mcpCORSRequest(t, env, http.MethodOptions, "/.well-known/oauth-protected-resource",
		mcpCORSPreflightHeaders("https://fs.example.com", "POST", ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("元数据预检 POST 应 403，得到 %d", rec.Code)
	}
	for _, path := range []string{"/oauth/register", "/oauth/token"} {
		rec = mcpCORSRequest(t, env, http.MethodOptions, path,
			mcpCORSPreflightHeaders("https://fs.example.com", "POST", "content-type, authorization"))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s 合法预检应 204，得到 %d %s", path, rec.Code, rec.Body.String())
		}
	}
	rec = mcpCORSRequest(t, env, http.MethodOptions, "/oauth/token",
		mcpCORSPreflightHeaders("https://fs.example.com", "GET", ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("/oauth/token 预检 GET 应 403，得到 %d", rec.Code)
	}
}

// 非法来源在 Bearer 鉴权之前 403：没有令牌也不该先回 401。
func TestMCPCORSRejectsDisallowedOriginsBeforeBearer(t *testing.T) {
	env := oauthEnv(t)

	cases := []struct {
		name    string
		headers map[string][]string
	}{
		{"未在允许列表", map[string][]string{"Origin": {"https://evil.example.com"}}},
		{"null", map[string][]string{"Origin": {"null"}}},
		{"重复 Origin", map[string][]string{"Origin": {"https://fs.example.com", "https://evil.example.com"}}},
		{"单头逗号列表", map[string][]string{"Origin": {"https://fs.example.com, https://evil.example.com"}}},
		{"带路径", map[string][]string{"Origin": {"https://fs.example.com/app"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := mcpCORSRequest(t, env, http.MethodPost, "/mcp", tc.headers)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("应 403，得到 %d %s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("拒绝时不应回显 Origin，得到 %q", got)
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != "" {
				t.Fatalf("来源拒绝不应带 Bearer 挑战，得到 %q", got)
			}
		})
	}

	// 元数据同样是 Bearer 之前的来源校验。
	rec := mcpCORSRequest(t, env, http.MethodGet, "/.well-known/oauth-protected-resource",
		map[string][]string{"Origin": {"https://evil.example.com"}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("元数据非法来源应 403，得到 %d", rec.Code)
	}
}

// 合法来源的实际请求：精确回显 Origin、带 Vary: Origin、暴露 WWW-Authenticate
// （浏览器里的客户端才读得到 401/403 挑战）。
func TestMCPCORSActualRequestExposesChallenge(t *testing.T) {
	env := oauthEnv(t)

	rec := mcpCORSRequest(t, env, http.MethodPost, "/mcp",
		map[string][]string{"Origin": {"https://fs.example.com"}})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌应仍 401，得到 %d", rec.Code)
	}
	header := rec.Header()
	if got := header.Get("Access-Control-Allow-Origin"); got != "https://fs.example.com" {
		t.Fatalf("应回显 Origin，得到 %q", got)
	}
	if !varyContains(header.Values("Vary"), "Origin") {
		t.Fatalf("实际响应应带 Vary: Origin，得到 %v", header.Values("Vary"))
	}
	if got := header.Get("Access-Control-Expose-Headers"); !strings.Contains(got, "WWW-Authenticate") {
		t.Fatalf("应暴露 WWW-Authenticate，得到 %q", got)
	}
	if got := header.Get("WWW-Authenticate"); !strings.Contains(got, "resource_metadata=") {
		t.Fatalf("应保留 Bearer 挑战，得到 %q", got)
	}
	if got := header.Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("不应开 credentials，得到 %q", got)
	}
}

// 配置里的额外来源同样放行；public_url 的 origin 之外不放行。
func TestMCPCORSConfiguredOrigins(t *testing.T) {
	env := setupRouterTestEnv(t, func(c *config.Config) {
		c.Server.PublicURL = "https://fs.example.com"
		c.Server.MCPAllowedOrigins = []string{"https://app.example.com", "http://localhost:5173"}
	})

	// 尾斜杠、端口默认值等规范化写法等价。
	for _, origin := range []string{"https://app.example.com", "http://localhost:5173"} {
		rec := mcpCORSRequest(t, env, http.MethodOptions, "/oauth/token",
			mcpCORSPreflightHeaders(origin, "POST", "content-type"))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%s 预检应 204，得到 %d %s", origin, rec.Code, rec.Body.String())
		}
	}
	// 规范化比较：default 端口与大小写不影响判定。
	rec := mcpCORSRequest(t, env, http.MethodOptions, "/oauth/token",
		mcpCORSPreflightHeaders("HTTPS://APP.EXAMPLE.COM:443", "POST", "content-type"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("规范化后同源预检应 204，得到 %d", rec.Code)
	}
	rec = mcpCORSRequest(t, env, http.MethodOptions, "/oauth/token",
		mcpCORSPreflightHeaders("http://localhost:5174", "POST", "content-type"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("端口不同的来源应 403，得到 %d", rec.Code)
	}
}

// 没有 Origin 的原生客户端行为不变：不出现任何跨域响应头，也不被来源校验
// 拦截（401 挑战照常）。
func TestMCPCORSWithoutOriginUnchanged(t *testing.T) {
	env := oauthEnv(t)

	rec := mcpCORSRequest(t, env, http.MethodPost, "/mcp", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 Origin 应照常 401，得到 %d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("无 Origin 不应写 ACAO，得到 %q", got)
	}
	if got := rec.Header().Get("WWW-Authenticate"); !strings.Contains(got, "resource_metadata=") {
		t.Fatalf("无 Origin 应保留挑战，得到 %q", got)
	}

	code, body := oauthGetJSON(t, env, "/.well-known/oauth-protected-resource")
	if code != http.StatusOK || body["resource"] != "https://fs.example.com/mcp" {
		t.Fatalf("无 Origin 的元数据读取应不变: %d %v", code, body)
	}
}

// 协议路径不留全局通配 CORS（全局中间件是否跳过由 middleware 包单测覆盖）。
func TestMCPCORSPathsNeverUseWildcard(t *testing.T) {
	env := oauthEnv(t)

	for _, path := range []string{
		"/mcp",
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-authorization-server",
	} {
		rec := mcpCORSRequest(t, env, http.MethodGet, path,
			map[string][]string{"Origin": {"https://fs.example.com"}})
		if got := rec.Header().Get("Access-Control-Allow-Origin"); strings.Contains(got, "*") {
			t.Fatalf("%s 不应使用通配来源，得到 %q", path, got)
		}
	}
}
