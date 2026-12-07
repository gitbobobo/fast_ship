package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
)

// /mcp 协议面（INT-245 B3）：版本发布、legacy 与 modern 两条调用路径、版本头
// 校验、未知方法、GET/DELETE 的 405、分派前拒绝批处理，以及 scope 不足的
// 403 挑战。底层用裸 HTTP POST JSON-RPC（无状态模式，无 session）。

const (
	mcpModernVersion          = "2026-07-28"
	mcpMetaProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	mcpMetaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
)

// mcpModernParams 构造新协议调用的 params：`_meta` 三元组里的协议版本与
// 客户端能力是 SEP-2575 的必需项。
func mcpModernParams(extra string) string {
	meta := fmt.Sprintf(`"_meta":{"%s":"%s","%s":{}}`,
		mcpMetaProtocolVersion, mcpModernVersion, mcpMetaClientCapabilities)
	if extra == "" {
		return "{" + meta + "}"
	}
	return "{" + extra + "," + meta + "}"
}

// mcpModernHeaders 是新协议请求必须带的标准头。
func mcpModernHeaders(method string) map[string]string {
	return map[string]string{
		"MCP-Protocol-Version": mcpModernVersion,
		"Mcp-Method":           method,
	}
}

// mcpPostPayload 发一条任意 JSON-RPC 请求体，返回状态、响应头、原始体与解析体。
func mcpPostPayload(t *testing.T, env *routerTestEnv, bearer, payload string, headers map[string]string) (int, http.Header, string, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(payload)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	var parsed map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	return rec.Code, rec.Header(), rec.Body.String(), parsed
}

// mcpAuthorizeToken 走完整的 DCR → 授权 → 换码流程，返回某个 scope 档位的
// access token（每个 token 一个独立客户端，避免重授权吊销旧令牌）。
func mcpAuthorizeToken(t *testing.T, env *routerTestEnv, jwt string, projectIDs []string, write bool) string {
	t.Helper()
	clientID := oauthRegisterClient(t, env)
	verifier, challenge := oauthPKCEPair()
	const redirectURI = "https://client.example.com/cb"
	request := oauthConsentRequest(t, env, clientID, redirectURI, challenge, "st", "")
	code, redirect := oauthAuthorize(t, env, jwt, request, projectIDs, write)
	if code != http.StatusOK {
		t.Fatalf("authorize: %d", code)
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", clientID)
	form.Set("code", extractQueryParam(t, redirect, "code"))
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", verifier)
	code, body := oauthToken(t, env, form)
	if code != http.StatusOK {
		t.Fatalf("token: %d %v", code, body)
	}
	access, _ := body["access_token"].(string)
	if access == "" {
		t.Fatalf("缺 access_token: %v", body)
	}
	return access
}

// mcpCreateProject 经 REST 建一个归属当前用户的项目，返回 id。
func mcpCreateProject(t *testing.T, env *routerTestEnv, jwt, name string) string {
	t.Helper()
	code, body := doRouterJSON(t, env, "Bearer "+jwt, http.MethodPost, "/api/projects", `{"name":"`+name+`","description":"d"}`)
	if code != http.StatusOK {
		t.Fatalf("create project: %d %v", code, body)
	}
	id, _ := body["data"].(map[string]interface{})["id"].(string)
	if id == "" {
		t.Fatalf("缺项目 id: %v", body)
	}
	return id
}

// legacy initialize / notifications/initialized：2025-06-18 的存量客户端仍要
// 能用，通知回 202 + 空体。
func TestMCPLegacyInitializeAndNotification(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-legacy", "mcp-legacy@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "legacy-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)

	code, header, rawBody, body := mcpPostPayload(t, env, token,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"legacy-client","version":"0"}}}`, nil)
	if code != http.StatusOK {
		t.Fatalf("legacy initialize: %d %s", code, rawBody)
	}
	result, _ := body["result"].(map[string]interface{})
	if result == nil {
		t.Fatalf("initialize 缺 result: %s", rawBody)
	}
	if result["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize 应协商 2025-06-18，得到 %v", result["protocolVersion"])
	}
	serverInfo, _ := result["serverInfo"].(map[string]interface{})
	if serverInfo == nil || serverInfo["name"] != "fast-ship" {
		t.Fatalf("serverInfo 错误: %v", serverInfo)
	}
	// 无状态模式：不分配 session。
	if got := header.Get("Mcp-Session-Id"); got != "" {
		t.Fatalf("无状态端点不应分配 session，得到 %q", got)
	}

	code, _, rawBody, _ = mcpPostPayload(t, env, token,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if code != http.StatusAccepted {
		t.Fatalf("notifications/initialized 应 202，得到 %d %s", code, rawBody)
	}
	if strings.TrimSpace(rawBody) != "" {
		t.Fatalf("202 响应体应为空，得到 %q", rawBody)
	}
}

// modern server/discover 与 tools/list：发布的协议版本只有 2026-07-28 /
// 2025-11-25 / 2025-06-18，不再发布早期批处理版本。
func TestMCPModernDiscoverAndToolsList(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-modern", "mcp-modern@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "modern-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)

	payload := `{"jsonrpc":"2.0","id":2,"method":"server/discover","params":` + mcpModernParams("") + `}`
	code, header, rawBody, body := mcpPostPayload(t, env, token, payload, mcpModernHeaders("server/discover"))
	if code != http.StatusOK {
		t.Fatalf("server/discover: %d %s", code, rawBody)
	}
	if got := header.Get("Mcp-Session-Id"); got != "" {
		t.Fatalf("无状态端点不应分配 session，得到 %q", got)
	}
	result, _ := body["result"].(map[string]interface{})
	versions, _ := result["supportedVersions"].([]interface{})
	got := make([]string, 0, len(versions))
	for _, v := range versions {
		s, _ := v.(string)
		got = append(got, s)
	}
	want := []string{mcpModernVersion, "2025-11-25", "2025-06-18"}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("supportedVersions 错误: got %v, want %v", got, want)
	}
	if result["capabilities"] == nil {
		t.Fatalf("discover 缺 capabilities: %s", rawBody)
	}

	payload = `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":` + mcpModernParams("") + `}`
	code, _, rawBody, body = mcpPostPayload(t, env, token, payload, mcpModernHeaders("tools/list"))
	if code != http.StatusOK {
		t.Fatalf("tools/list: %d %s", code, rawBody)
	}
	result, _ = body["result"].(map[string]interface{})
	tools, _ := result["tools"].([]interface{})
	// 12 个第一期工具 + 14 个第二阶段工具（INT-247）：list_projects/list_labels、
	// 截图库五个、issue 附加读写七个。
	if len(tools) != 26 {
		t.Fatalf("tools/list 应返回 26 个工具，得到 %d: %s", len(tools), rawBody)
	}
}

// 版本头不匹配：请求 _meta 声明 2026-07-28，HTTP 头却是旧版本 → 400/-32020。
func TestMCPProtocolHeaderMismatch(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-mismatch", "mcp-mismatch@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "mismatch-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)

	payload := `{"jsonrpc":"2.0","id":4,"method":"tools/list","params":` + mcpModernParams("") + `}`
	code, _, rawBody, body := mcpPostPayload(t, env, token, payload, map[string]string{
		"MCP-Protocol-Version": "2025-06-18",
		"Mcp-Method":           "tools/list",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("版本头不匹配应 400，得到 %d %s", code, rawBody)
	}
	errObj, _ := body["error"].(map[string]interface{})
	if errObj == nil || errObj["code"] != float64(-32020) {
		t.Fatalf("版本头不匹配应为 -32020，得到 %s", rawBody)
	}
}

// 未知新版 RPC：2026-07-28 之后的协议要求 404 + -32601。
func TestMCPUnknownModernMethod(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-unknown", "mcp-unknown@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "unknown-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)

	payload := `{"jsonrpc":"2.0","id":5,"method":"tools/does-not-exist","params":` + mcpModernParams("") + `}`
	code, _, rawBody, body := mcpPostPayload(t, env, token, payload, mcpModernHeaders("tools/does-not-exist"))
	if code != http.StatusNotFound {
		t.Fatalf("未知新版 RPC 应 404，得到 %d %s", code, rawBody)
	}
	errObj, _ := body["error"].(map[string]interface{})
	if errObj == nil || errObj["code"] != float64(-32601) {
		t.Fatalf("未知新版 RPC 应为 -32601，得到 %s", rawBody)
	}
}

// GET/DELETE 不是无状态 Streamable HTTP 的入口：405 + Allow: POST，且不分配
// session。
func TestMCPGetAndDeleteNotAllowed(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-methods", "mcp-methods@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "methods-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req := httptest.NewRequest(method, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /mcp 应 405，得到 %d %s", method, rec.Code, rec.Body.String())
		}
		if allow := rec.Header().Get("Allow"); allow != "POST" {
			t.Fatalf("%s /mcp 应带 Allow: POST，得到 %q", method, allow)
		}
		if got := rec.Header().Get("Mcp-Session-Id"); got != "" {
			t.Fatalf("%s /mcp 不应分配 session，得到 %q", method, got)
		}
	}
}

// JSON-RPC 数组（批处理）在分派前 400，且不执行其中任何工具。
func TestMCPBatchRequestRejectedBeforeDispatch(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-batch", "mcp-batch@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "batch-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)

	payload := `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fastship_create_issue","arguments":{"project_id":"` + projectID + `","title":"批处理创建"}}},` +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fastship_create_issue","arguments":{"project_id":"` + projectID + `","title":"批处理创建 2"}}}]`
	code, _, rawBody, body := mcpPostPayload(t, env, token, payload, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("批处理应 400，得到 %d %s", code, rawBody)
	}
	errObj, _ := body["error"].(map[string]interface{})
	if errObj == nil || errObj["code"] != float64(-32600) {
		t.Fatalf("批处理应回 -32600，得到 %s", rawBody)
	}

	// 没有工具被执行：列表仍为空。
	code, result := mcpCallTool(t, env, token, "fastship_list_issues", `{"project_id":"`+projectID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("list_issues: %d %v", code, result)
	}
	structured, ok := result["structuredContent"].(map[string]interface{})
	if !ok {
		t.Fatalf("list_issues 应返回 structuredContent，得到 %v", result)
	}
	if total, ok := structured["total"].(float64); !ok || total != 0 {
		t.Fatalf("批处理不应执行任何工具，列表 total=%v", structured["total"])
	}
}

// scope 不足挑战里的 scope 是「令牌中用户仍可访问的项目 scope ∪ 本次所需
// scope」，同项目 write 覆盖 read、去重排序。
func TestMCPInsufficientScopeChallengeScopes(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-scopes", "mcp-scopes@example.com", "Password123")
	projectA := mcpCreateProject(t, env, auth.Token, "scope-a")
	projectB := mcpCreateProject(t, env, auth.Token, "scope-b")

	// 只读授权覆盖 A、B 两个项目。
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectA, projectB}, false)

	code, header, body := mcpCallToolRaw(t, env, token, "fastship_create_issue",
		`{"project_id":"`+projectA+`","title":"需要写权限"}`)
	if code != http.StatusForbidden {
		t.Fatalf("写工具缺写 scope 应 403，得到 %d %v", code, body)
	}
	expectedScope := []string{"project:" + projectA + ":write", "project:" + projectB + ":read"}
	sort.Strings(expectedScope)
	want := `Bearer error="insufficient_scope", scope="` + strings.Join(expectedScope, " ") +
		`", resource_metadata="https://fs.example.com/.well-known/oauth-protected-resource"`
	if got := header.Get("WWW-Authenticate"); got != want {
		t.Fatalf("挑战头错误:\n got %q\nwant %q", got, want)
	}
	if errCode, _ := body["error"].(string); errCode != "insufficient_scope" {
		t.Fatalf("响应体应为 insufficient_scope: %v", body)
	}

	// 只读工具在同样 scope 下正常工作：挑战只针对真正缺权限的调用。
	code, result := mcpCallTool(t, env, token, "fastship_list_issues", `{"project_id":"`+projectB+`"}`)
	if code != http.StatusOK {
		t.Fatalf("list_issues 应成功: %d %v", code, result)
	}

	// 提升到写权限后重试成功。
	writeToken := mcpAuthorizeToken(t, env, auth.Token, []string{projectA}, true)
	code, result = mcpCallTool(t, env, writeToken, "fastship_create_issue",
		`{"project_id":"`+projectA+`","title":"有写权限"}`)
	if code != http.StatusOK {
		t.Fatalf("写权限下 create_issue 应成功: %d %v", code, result)
	}
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("写权限下 create_issue 工具错误: %v", result)
	}
}
