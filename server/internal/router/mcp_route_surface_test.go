package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/godbobo/fast_ship/server/internal/middleware"
)

// 协议路由面：middleware.MCPProtocolRoutes 这张清单必须与实际注册一一对应，
// 且每条注册路由真的经过 MCPOriginCORS（精确回显、未允许来源 403），不会退回
// 全局 `*`。全局 CORS 已由 setupRouterTestEnv 按生产顺序装上。
func TestMCPProtocolRoutesMatchRegistration(t *testing.T) {
	env := oauthEnv(t)

	registered := make(map[string]bool)
	for _, route := range env.router.Routes() {
		registered[route.Method+" "+route.Path] = true
	}

	tablePaths := make(map[string]bool, len(middleware.MCPProtocolRoutes))
	for _, route := range middleware.MCPProtocolRoutes {
		tablePaths[route.Path] = true
		for _, method := range route.Methods {
			if !registered[method+" "+route.Path] {
				t.Fatalf("协议路由 %s %s 未注册", method, route.Path)
			}
		}
		if !route.AnyMethod && !registered["OPTIONS "+route.Path] {
			t.Fatalf("%s 缺少预检入口（OPTIONS）", route.Path)
		}
	}

	// 引擎上任何被 IsMCPCORSPath 认领的路径都必须在清单里：注册了新协议端点却
	// 忘了加清单，这条会失败，而不是让那个端点静默拿回 `*`。
	for _, route := range env.router.Routes() {
		if middleware.IsMCPCORSPath(route.Path) && !tablePaths[route.Path] {
			t.Fatalf("%s 由 MCPOriginCORS 接管却不在 MCPProtocolRoutes 清单里", route.Path)
		}
	}

	// 每条路由的实际请求：允许来源精确回显，未允许来源 403（若某个路径漏装
	// 中间件，这里会拿到全局 `*` 而不是回显值）。
	for _, route := range middleware.MCPProtocolRoutes {
		for _, method := range route.Methods {
			rec := mcpCORSRequest(t, env, method, route.Path,
				map[string][]string{"Origin": {"https://fs.example.com"}})
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://fs.example.com" {
				t.Fatalf("%s %s 应精确回显 Origin（说明未经过 MCPOriginCORS），得到 %q", method, route.Path, got)
			}
			rec = mcpCORSRequest(t, env, method, route.Path,
				map[string][]string{"Origin": {"https://evil.example.com"}})
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s 未允许来源应 403，得到 %d", method, route.Path, rec.Code)
			}
		}
	}
}

// 授权上下文的管理 API 响应同样不入缓存：预取带 code_challenge，提交结果带
// 授权码回跳地址。
func TestAuthorizeAPINoStore(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "oauth-nostore", "oauth-nostore@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "nostore-project")
	clientID := oauthRegisterClient(t, env)
	_, challenge := oauthPKCEPair()

	query := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {"https://client.example.com/cb"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	req := httptest.NewRequest(http.MethodGet, "/api/oauth/authorize?"+query.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("授权预取应 200，得到 %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("授权预取应 no-store，得到 %q", got)
	}

	body := `{"client_id":"` + clientID + `","redirect_uri":"https://client.example.com/cb","code_challenge":"` +
		challenge + `","code_challenge_method":"S256","state":"ns","project_ids":["` + projectID + `"],"write":false}`
	req = httptest.NewRequest(http.MethodPost, "/api/oauth/authorize", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	rec = httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("授权提交应 200，得到 %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("授权提交应 no-store，得到 %q", got)
	}
}
