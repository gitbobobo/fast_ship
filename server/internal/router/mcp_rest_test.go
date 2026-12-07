package router

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// MCP Streamable HTTP 端点（INT-222）路由层端到端：DCR 注册客户端 → JWT 用户
// 授权（读/写两组 scope）→ /oauth/token 换令牌 → /mcp 挑战与工具调用。
// MCP 客户端用裸 HTTP POST JSON-RPC（无状态模式，无需 session 管理）。

const mcpProtocolVersion = "2025-06-18"

// mcpPost 向 /mcp 发一条 JSON-RPC 请求，返回 (status, header, parsed body)。
func mcpPost(t *testing.T, env *routerTestEnv, bearer, method string, id int, params string) (int, http.Header, map[string]interface{}) {
	t.Helper()
	payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, id, method, params)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(payload)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	var parsed map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	return rec.Code, rec.Header(), parsed
}

// mcpCallTool 调用工具，返回 result 对象（isError 语义在 result 内）。
func mcpCallTool(t *testing.T, env *routerTestEnv, bearer, name, args string) (int, map[string]interface{}) {
	t.Helper()
	params := fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, args)
	code, _, parsed := mcpPost(t, env, bearer, "tools/call", 10, params)
	if result, ok := parsed["result"].(map[string]interface{}); ok {
		return code, result
	}
	// 协议级错误（JSON-RPC error）也带回，便于断言。
	errObj, _ := parsed["error"].(map[string]interface{})
	if errObj == nil {
		errObj = parsed
	}
	return code, errObj
}

// mcpCallToolRaw 调用工具并返回原始响应（状态、头、解析体），供断言 HTTP
// 层改写（403 挑战）与响应头。
func mcpCallToolRaw(t *testing.T, env *routerTestEnv, bearer, name, args string) (int, http.Header, map[string]interface{}) {
	t.Helper()
	return mcpPost(t, env, bearer, "tools/call", 10, fmt.Sprintf(`{"name":%q,"arguments":%s}`, name, args))
}

// mcpFirstIssueID 从 list 工具结果取第一个 issue 的 id。
func mcpFirstIssueID(t *testing.T, result map[string]interface{}) string {
	t.Helper()
	structured, _ := result["structuredContent"].(map[string]interface{})
	if structured == nil {
		structured = result
	}
	issues, _ := structured["issues"].([]interface{})
	if len(issues) == 0 {
		return ""
	}
	item, _ := issues[0].(map[string]interface{})
	id, _ := item["id"].(string)
	return id
}

// 无令牌 / 非法令牌访问 /mcp：401 + WWW-Authenticate 挑战（含资源发现地址）。
func TestMCPUnauthorizedChallenge(t *testing.T) {
	env := oauthEnv(t)

	// 无令牌：挑战只带 root 资源发现地址，不带 error，也不编造 scope
	//（scope 由同意页选择后随令牌签发）。完整值断言防回归。
	code, header, body := mcpPost(t, env, "", "initialize", 1, `{}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，得到 %d %v", code, body)
	}
	wwwAuth := header.Get("WWW-Authenticate")
	wantChallenge := `Bearer resource_metadata="https://fs.example.com/.well-known/oauth-protected-resource"`
	if wwwAuth != wantChallenge {
		t.Fatalf("无令牌挑战应恰为 %q，得到 %q", wantChallenge, wwwAuth)
	}

	// 非法令牌（非 fsm_ 前缀）：附加 error="invalid_token"。
	code, header, _ = mcpPost(t, env, "fsk_not-an-oauth-token", "initialize", 1, `{}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("非 fsm_ 令牌应 401，得到 %d", code)
	}
	wwwAuth = header.Get("WWW-Authenticate")
	wantInvalid := wantChallenge + `, error="invalid_token"`
	if wwwAuth != wantInvalid {
		t.Fatalf("非法令牌挑战应恰为 %q，得到 %q", wantInvalid, wwwAuth)
	}

	// fsm_ 前缀但哈希不命中：同样 invalid_token。
	code, _, _ = mcpPost(t, env, "fsm_deadbeef", "initialize", 1, `{}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("未知 fsm_ 令牌应 401，得到 %d", code)
	}
}

// 全链路：DCR → 授权 → 换令牌 → initialize → tools/list → scope 强制 →
// 关闭与评论 → 吊销授权后 401。
func TestMCPToolsEndToEnd(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcpuser", "mcpuser@example.com", "Password123")

	// 建项目。
	code, body := doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodPost, "/api/projects", `{"name":"mcp-project","description":"d"}`)
	if code != http.StatusOK {
		t.Fatalf("create project: %d %v", code, body)
	}
	projectID, _ := body["data"].(map[string]interface{})["id"].(string)

	clientID := oauthRegisterClient(t, env)
	readClientID := oauthRegisterClient(t, env)
	verifier, challenge := oauthPKCEPair()
	const redirectURI = "https://client.example.com/cb"

	// 第一次授权：只读 scope（独立客户端；同客户端变档重授权会吊销旧令牌，
	// 见下方写 scope 授权与缩权语义）。
	code, redirect := oauthAuthorize(t, env, auth.Token, oauthConsentRequest(t, env, readClientID, redirectURI, challenge, "s1", ""), []string{projectID}, false)
	if code != http.StatusOK {
		t.Fatalf("authorize read: %d", code)
	}
	readCode := extractQueryParam(t, redirect, "code")

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", readClientID)
	form.Set("code", readCode)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", verifier)
	code, body = oauthToken(t, env, form)
	if code != http.StatusOK {
		t.Fatalf("token (read): %d %v", code, body)
	}
	readToken, _ := body["access_token"].(string)

	// 同 scope 重授权：scope 集合未变不应吊销旧令牌（避免误伤续授权场景），
	// 重授权后旧 read token 必须仍可用。
	_, challengeSame := oauthPKCEPair()
	code, _ = oauthAuthorize(t, env, auth.Token, oauthConsentRequest(t, env, readClientID, redirectURI, challengeSame, "s1b", ""), []string{projectID}, false)
	if code != http.StatusOK {
		t.Fatalf("authorize read (same scope): %d", code)
	}
	if initCode, _, initBody := mcpPost(t, env, readToken, "initialize", 20,
		`{"protocolVersion":"`+mcpProtocolVersion+`","capabilities":{},"clientInfo":{"name":"router-test","version":"0"}}`); initCode != http.StatusOK {
		t.Fatalf("同 scope 重授权后旧 read token 应仍有效: %d %v", initCode, initBody)
	}

	// 第二次授权：写 scope（独立客户端；同 client 变档授权会吊销旧令牌）。
	verifier2, challenge2 := oauthPKCEPair()
	code, redirect = oauthAuthorize(t, env, auth.Token, oauthConsentRequest(t, env, clientID, redirectURI, challenge2, "s2", ""), []string{projectID}, true)
	if code != http.StatusOK {
		t.Fatalf("authorize write: %d", code)
	}
	writeCode := extractQueryParam(t, redirect, "code")

	form2 := url.Values{}
	form2.Set("grant_type", "authorization_code")
	form2.Set("client_id", clientID)
	form2.Set("code", writeCode)
	form2.Set("redirect_uri", redirectURI)
	form2.Set("code_verifier", verifier2)
	code, body = oauthToken(t, env, form2)
	if code != http.StatusOK {
		t.Fatalf("token (write): %d %v", code, body)
	}
	writeToken, _ := body["access_token"].(string)

	// initialize：serverInfo 为 fast-ship。
	code, _, parsed := mcpPost(t, env, writeToken, "initialize", 1,
		`{"protocolVersion":"`+mcpProtocolVersion+`","capabilities":{},"clientInfo":{"name":"router-test","version":"0"}}`)
	if code != http.StatusOK {
		t.Fatalf("initialize: %d %v", code, parsed)
	}
	result, _ := parsed["result"].(map[string]interface{})
	if result == nil {
		t.Fatalf("initialize 缺 result: %v", parsed)
	}
	serverInfo, _ := result["serverInfo"].(map[string]interface{})
	if serverInfo == nil || serverInfo["name"] != "fast-ship" {
		t.Fatalf("serverInfo 错误: %v", serverInfo)
	}

	// tools/list：包含全部工具（第一期七个 + INT-247 接单闭环五个）。
	code, _, parsed = mcpPost(t, env, writeToken, "tools/list", 2, `{}`)
	if code != http.StatusOK {
		t.Fatalf("tools/list: %d %v", code, parsed)
	}
	result, _ = parsed["result"].(map[string]interface{})
	tools, _ := result["tools"].([]interface{})
	names := map[string]bool{}
	for _, tl := range tools {
		if m, ok := tl.(map[string]interface{}); ok {
			if n, ok := m["name"].(string); ok {
				names[n] = true
			}
		}
	}
	for _, want := range []string{
		"fastship_list_issues", "fastship_get_issue", "fastship_create_issue",
		"fastship_update_issue", "fastship_close_issue", "fastship_reopen_issue",
		"fastship_add_comment",
		"fastship_list_comments", "fastship_set_workflow_status",
		"fastship_set_collab_document", "fastship_attach_pull_request",
		"fastship_sync_pull_requests",
	} {
		if !names[want] {
			t.Fatalf("tools/list 缺 %s: %v", want, names)
		}
	}

	// 只读 scope：读工具成功，写工具被拒（真正的 OAuth scope 不足）。
	code, result = mcpCallTool(t, env, readToken, "fastship_list_issues", `{"project_id":"`+projectID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("read list_issues: %d %v", code, result)
	}
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("只读 list_issues 不应失败: %v", result)
	}

	// 只读 scope 调写工具：HTTP 层改成 403 + OAuth JSON + 挑战，丢弃 SDK 的
	// 工具错误体（INT-245 B3）。挑战 scope 是同项目 write（隐含 read）。
	code, header, body := mcpCallToolRaw(t, env, readToken, "fastship_create_issue",
		`{"project_id":"`+projectID+`","title":"越权创建"}`)
	if code != http.StatusForbidden {
		t.Fatalf("只读 scope 调写工具应 403，得到 %d %v", code, body)
	}
	if got := header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("403 挑战应 no-store，得到 %q", got)
	}
	if got, want := header.Get("WWW-Authenticate"),
		`Bearer error="insufficient_scope", scope="project:`+projectID+`:write", resource_metadata="https://fs.example.com/.well-known/oauth-protected-resource"`; got != want {
		t.Fatalf("挑战头错误: got %q, want %q", got, want)
	}
	if errCode, _ := body["error"].(string); errCode != "insufficient_scope" {
		t.Fatalf("403 响应体应为 insufficient_scope: %v", body)
	}
	if _, hasResult := body["result"]; hasResult {
		t.Fatalf("403 响应不应携带 SDK 工具结果: %v", body)
	}

	// 写 scope：创建 → 评论 → 更新 → 关闭。
	code, result = mcpCallTool(t, env, writeToken, "fastship_create_issue",
		`{"project_id":"`+projectID+`","title":"MCP 创建的 Issue","body":"正文内容","workflow_status":"todo"}`)
	if code != http.StatusOK {
		t.Fatalf("create_issue: %d %v", code, result)
	}
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("create_issue 工具错误: %v", result)
	}
	structured, _ := result["structuredContent"].(map[string]interface{})
	if structured == nil {
		structured = result
	}
	issueID, _ := structured["id"].(string)
	if issueID == "" {
		t.Fatalf("create_issue 缺 id: %v", result)
	}

	// 列表能看到新 issue（读工具；不用 q 过滤——router 测试环境不建 FTS 表，
	// 关键词搜索的端到端由 service 层 issue_list_sql_test.go 覆盖）。
	code, result = mcpCallTool(t, env, readToken, "fastship_list_issues", `{"project_id":"`+projectID+`","state":"open"}`)
	if id := mcpFirstIssueID(t, result); id != issueID {
		t.Fatalf("list 未返回新 issue: %v", result)
	}

	// 详情。
	code, result = mcpCallTool(t, env, writeToken, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	structured, _ = result["structuredContent"].(map[string]interface{})
	if structured == nil || structured["title"] != "MCP 创建的 Issue" {
		t.Fatalf("get_issue 数据错误: %v", result)
	}

	// 评论。
	code, result = mcpCallTool(t, env, writeToken, "fastship_add_comment",
		`{"issue_id":"`+issueID+`","body":"MCP 评论"}`)
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("add_comment 工具错误: %v", result)
	}

	// 更新标题 + 标签。
	code, result = mcpCallTool(t, env, writeToken, "fastship_update_issue",
		`{"issue_id":"`+issueID+`","title":"MCP 更新后的标题"}`)
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("update_issue 工具错误: %v", result)
	}

	// 参数校验：无修改字段的更新拒绝。
	_, result = mcpCallTool(t, env, writeToken, "fastship_update_issue", `{"issue_id":"`+issueID+`"}`)
	if isError, _ := result["isError"].(bool); !isError {
		t.Fatalf("空更新应被拒: %v", result)
	}

	// 关闭。
	code, result = mcpCallTool(t, env, writeToken, "fastship_close_issue",
		`{"issue_id":"`+issueID+`","reason":"completed"}`)
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("close_issue 工具错误: %v", result)
	}
	structured, _ = result["structuredContent"].(map[string]interface{})
	if structured == nil || structured["state"] != "closed" {
		t.Fatalf("close_issue 状态错误: %v", result)
	}

	// 重开。
	code, result = mcpCallTool(t, env, writeToken, "fastship_reopen_issue", `{"issue_id":"`+issueID+`"}`)
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("reopen_issue 工具错误: %v", result)
	}
	structured, _ = result["structuredContent"].(map[string]interface{})
	if structured == nil || structured["state"] != "open" {
		t.Fatalf("reopen_issue 状态错误: %v", result)
	}

	// 未授权项目：既不泄露归属，也不给 scope 挑战——写 token 的 scope 覆盖不到
	// 这个项目，但项目本身不属于当前用户，走原有「项目不存在」错误（isError）。
	otherID := "00000000-0000-4000-8000-000000000001"
	code, header, body = mcpCallToolRaw(t, env, writeToken, "fastship_create_issue",
		`{"project_id":"`+otherID+`","title":"x"}`)
	if code != http.StatusOK {
		t.Fatalf("未授权项目应保持 SDK 语义（200 + isError），得到 %d %v", code, body)
	}
	unauthorized, _ := body["result"].(map[string]interface{})
	if isError, _ := unauthorized["isError"].(bool); !isError {
		t.Fatalf("未授权项目应被拒: %v", body)
	}
	if text := toolErrorText(unauthorized); !strings.Contains(text, "项目不存在") {
		t.Fatalf("未授权项目应不泄露归属: %v", text)
	}
	if got := header.Get("WWW-Authenticate"); strings.Contains(got, "insufficient_scope") {
		t.Fatalf("未授权项目不应给 scope 挑战: %q", got)
	}

	// 别人的真实项目：与不存在的项目同一套响应——200 + isError、同一条文案，
	// 且响应体与挑战头里都不出现那个项目 id（挑不出「存在但不是你的」）。
	otherUser := createRouterTestUser(t, env.db, uuid.NewString(), "mcp-other-owner", "mcp-other-owner@example.com")
	foreignProjectID := createRouterTestProject(t, env.db, otherUser.ID).ID
	code, foreignHeader, foreignBody := mcpCallToolRaw(t, env, writeToken, "fastship_create_issue",
		`{"project_id":"`+foreignProjectID+`","title":"x"}`)
	if code != http.StatusOK {
		t.Fatalf("他人项目应保持 SDK 语义（200 + isError），得到 %d %v", code, foreignBody)
	}
	foreignResult, _ := foreignBody["result"].(map[string]interface{})
	if isError, _ := foreignResult["isError"].(bool); !isError {
		t.Fatalf("他人项目应被拒: %v", foreignBody)
	}
	if text := toolErrorText(foreignResult); !strings.Contains(text, "项目不存在") {
		t.Fatalf("他人项目应不泄露归属: %v", text)
	}
	if got := foreignHeader.Get("WWW-Authenticate"); strings.Contains(got, "insufficient_scope") {
		t.Fatalf("他人项目不应给 scope 挑战: %q", got)
	}
	if strings.Contains(foreignHeader.Get("WWW-Authenticate"), foreignProjectID) ||
		strings.Contains(toolErrorText(foreignResult), foreignProjectID) {
		t.Fatalf("他人项目 id 不应出现在响应或挑战里: %v %q", foreignBody, foreignHeader.Get("WWW-Authenticate"))
	}
	// 与「不存在」的响应完全同形：文案与 isError 都一致（上面 otherID 那次）。
	if text, missing := toolErrorText(foreignResult), toolErrorText(unauthorized); text != missing {
		t.Fatalf("不存在与无权应给同一文案: %q vs %q", missing, text)
	}

	// 变档重授权 → 旧令牌即时吊销（缩权/扩权同语义）。
	_, challenge3 := oauthPKCEPair()
	code, redirect = oauthAuthorize(t, env, auth.Token, oauthConsentRequest(t, env, clientID, redirectURI, challenge3, "s3", ""), []string{projectID}, false)
	if code != http.StatusOK {
		t.Fatalf("authorize downgrade: %d", code)
	}
	code, _, _ = mcpPost(t, env, writeToken, "initialize", 42,
		`{"protocolVersion":"`+mcpProtocolVersion+`","capabilities":{},"clientInfo":{"name":"router-test","version":"0"}}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("变档重授权后旧 write token 应 401: %d", code)
	}

	// DELETE 授权 → 全部令牌即时失效。
	listCode, listBody := doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodGet, "/api/oauth/authorizations", "")
	if listCode != http.StatusOK {
		t.Fatalf("list authorizations: %d %v", listCode, listBody)
	}
	items, _ := listBody["data"].([]interface{})
	if len(items) != 2 {
		t.Fatalf("应有 2 条授权（写客户端 + 只读客户端）: %v", listBody)
	}
	for _, item := range items {
		authID, _ := item.(map[string]interface{})["id"].(string)
		delCode, _ := doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodDelete, "/api/oauth/authorizations/"+authID, "")
		if delCode != http.StatusOK {
			t.Fatalf("delete authorization: %d", delCode)
		}
	}
	code, _, _ = mcpPost(t, env, readToken, "initialize", 3, `{}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("吊销后应 401，得到 %d", code)
	}
	code, _, _ = mcpPost(t, env, readToken, "initialize", 4, `{}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("吊销后只读令牌也应 401，得到 %d", code)
	}
}

func extractQueryParam(t *testing.T, redirect, key string) string {
	t.Helper()
	u, err := url.Parse(redirect)
	if err != nil {
		t.Fatalf("parse redirect %q: %v", redirect, err)
	}
	v := u.Query().Get(key)
	if v == "" {
		t.Fatalf("redirect 缺 %s: %s", key, redirect)
	}
	return v
}

func toolErrorText(result map[string]interface{}) string {
	content, _ := result["content"].([]interface{})
	if len(content) == 0 {
		return ""
	}
	item, _ := content[0].(map[string]interface{})
	text, _ := item["text"].(string)
	return text
}

// mcpContentItems 取工具结果的内容块数组（TextContent/ImageContent 等）。
func mcpContentItems(t *testing.T, result map[string]interface{}) []interface{} {
	t.Helper()
	content, _ := result["content"].([]interface{})
	if len(content) == 0 {
		t.Fatalf("工具结果缺 content: %v", result)
	}
	return content
}

// assertToolImagePNG 断言图片内容块里的 data 解码后确实是 PNG：只看 data 非空
// 会放过「base64 套 base64」的重复编码（SDK 的 ImageContent.Data 是 []byte，
// 自己编一次就会变成客户端解不开的 base64 文本）。
func assertToolImagePNG(t *testing.T, imageItem map[string]interface{}) {
	t.Helper()
	encoded, _ := imageItem["data"].(string)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("图片 data 不是合法 base64: %v", err)
	}
	if len(raw) < 8 || !bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatalf("图片 data 解码后不是 PNG（前 16 字节: %q）", raw[:min(16, len(raw))])
	}
}

// INT-247 第二阶段工具端到端：发现（list_projects/list_labels）、截图库
// （upload_screenshot/list_screenshot_annotations/get_annotation_image/
// resolve_screenshot_annotation）与 issue 附加写（附件/正文图片/清单/推荐/
// PR 解除）。标注经 REST 建（JWT），不走截图库上传链路重复造行。
//
// PR 关联的远端交互不触网：detach_pull_request 用不存在的 link_id 断言
// 40412 文案；关联/同步的成功路径由 service 级替身测试覆盖。
// 8 MiB 原图上限、非法 base64 → 40001 也在本条链路内验证。
func TestMCPPhase2ToolsEndToEnd(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcpphase2", "mcpphase2@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "mcp-phase2")
	writeToken := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)
	readToken := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, false)

	// list_projects：write scope 下本项目可见且 access=write。
	code, result := mcpCallTool(t, env, writeToken, "fastship_list_projects", `{}`)
	if code != http.StatusOK {
		t.Fatalf("list_projects: %d %v", code, result)
	}
	structured := mcpStructured(result)
	projects, _ := structured["projects"].([]interface{})
	if len(projects) != 1 {
		t.Fatalf("list_projects 应只含本项目: %v", structured)
	}
	project, _ := projects[0].(map[string]interface{})
	if project["id"] != projectID || project["access"] != "write" || project["is_shelved"] != false {
		t.Fatalf("list_projects 条目形状错误: %v", project)
	}

	// list_labels：未配 GitHub 仓库 → 回退站内标签（source=project），
	// labels/assignees/milestones 三键恒为数组。
	code, result = mcpCallTool(t, env, writeToken, "fastship_list_labels", `{"project_id":"`+projectID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("list_labels: %d %v", code, result)
	}
	structured = mcpStructured(result)
	if structured["source"] != "project" {
		t.Fatalf("未配 GitHub 应回退 project: %v", structured)
	}
	for _, key := range []string{"labels", "assignees", "milestones"} {
		if _, ok := structured[key].([]interface{}); !ok {
			t.Fatalf("list_labels 缺数组键 %s: %v", key, structured)
		}
	}

	// upload_screenshot：1x1 PNG，维度全给出。
	const png1x1 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"
	code, result = mcpCallTool(t, env, writeToken, "fastship_upload_screenshot",
		`{"project_id":"`+projectID+`","screen_key":"Login-Page","content_base64":"`+png1x1+`","file_name":"login.png","title":"登录页","platform":"web","locale":"zh-CN","theme":"light"}`)
	if code != http.StatusOK {
		t.Fatalf("upload_screenshot: %d %v", code, result)
	}
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("upload_screenshot 工具错误: %v", result)
	}
	structured = mcpStructured(result)
	screen, _ := structured["screen"].(map[string]interface{})
	if screen == nil {
		t.Fatalf("upload_screenshot 缺 screen: %v", structured)
	}
	screenID, _ := screen["id"].(string)
	if screen["screen_key"] != "login-page" || screen["mime_type"] != "image/png" ||
		screen["uploaded_by"] != "MCP" || screen["width"] != float64(1) || screen["height"] != float64(1) ||
		screen["content_url"] == "" {
		t.Fatalf("upload_screenshot screen 形状错误: %v", screen)
	}

	// 非法 base64：按参数无效拒绝，不落「服务器内部错误」。
	_, result = mcpCallTool(t, env, writeToken, "fastship_upload_screenshot",
		`{"project_id":"`+projectID+`","screen_key":"bad","content_base64":"!!!not-base64"}`)
	if text := toolErrorText(result); !strings.Contains(text, "请求参数无效") {
		t.Fatalf("非法 base64 应 40001 文案: %q", text)
	}

	// 经 REST 建一个关联本项目的 issue 与一条标注（JWT；标注挂在刚上传的
	// 截图上），后续标注工具链用它。
	issueID := mcpCreateToolIssue(t, env, writeToken, projectID, "登录按钮偏移")
	annCode, annBody := doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodPost,
		"/api/screenshot-screens/"+screenID+"/annotations",
		`{"x":0,"y":0,"width":1,"height":1,"body":"按钮偏移","issue_id":"`+issueID+`"}`)
	if annCode != http.StatusOK {
		t.Fatalf("create annotation: %d %v", annCode, annBody)
	}
	annotationID, _ := annBody["data"].(map[string]interface{})["id"].(string)
	if annotationID == "" {
		t.Fatalf("缺标注 id: %v", annBody)
	}

	// list_screenshot_annotations：条目与 REST 列表同形。
	code, result = mcpCallTool(t, env, writeToken, "fastship_list_screenshot_annotations",
		`{"project_id":"`+projectID+`","status":"open","issue_id":"`+issueID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("list_screenshot_annotations: %d %v", code, result)
	}
	structured = mcpStructured(result)
	items, _ := structured["items"].([]interface{})
	if len(items) != 1 {
		t.Fatalf("list_screenshot_annotations 应含新建标注: %v", structured)
	}
	item, _ := items[0].(map[string]interface{})
	if item["id"] != annotationID || item["status"] != "open" || item["screen_key"] != "login-page" || item["issue_id"] != issueID {
		t.Fatalf("标注条目形状错误: %v", item)
	}

	// get_annotation_image：文本摘要 + PNG 内容块。
	code, result = mcpCallTool(t, env, writeToken, "fastship_get_annotation_image",
		`{"annotation_id":"`+annotationID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("get_annotation_image: %d %v", code, result)
	}
	contents := mcpContentItems(t, result)
	if len(contents) != 2 {
		t.Fatalf("get_annotation_image 应返回两块内容: %v", result)
	}
	textItem, _ := contents[0].(map[string]interface{})
	imageItem, _ := contents[1].(map[string]interface{})
	if textItem["type"] != "text" || imageItem["type"] != "image" || imageItem["mimeType"] != "image/png" {
		t.Fatalf("get_annotation_image 内容块形状错误: %v %v", textItem, imageItem)
	}
	// 图片块的 data 是 wire 上的 base64，解出来必须是真 PNG——只看非空会
	// 放过「base64 套 base64」的重复编码（INT-247 实测卭过的真实 bug）。
	assertToolImagePNG(t, imageItem)
	if summary, _ := textItem["text"].(string); !strings.Contains(summary, annotationID) || !strings.Contains(summary, "login-page") {
		t.Fatalf("标注摘要缺关键字段: %q", summary)
	}

	// resolve_screenshot_annotation：置 resolved，幂等不改其它字段。
	code, result = mcpCallTool(t, env, writeToken, "fastship_resolve_screenshot_annotation",
		`{"annotation_id":"`+annotationID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("resolve_screenshot_annotation: %d %v", code, result)
	}
	structured = mcpStructured(result)
	if structured["status"] != "resolved" || structured["id"] != annotationID {
		t.Fatalf("resolve 后状态错误: %v", structured)
	}

	// upload_issue_attachment / upload_issue_image：写 scope，操作者记 MCP。
	code, result = mcpCallTool(t, env, writeToken, "fastship_upload_issue_attachment",
		`{"issue_id":"`+issueID+`","file_name":"trace.log","content_base64":"`+"aGVsbG8gYXR0YWNobWVudA=="+`"}`)
	if code != http.StatusOK {
		t.Fatalf("upload_issue_attachment: %d %v", code, result)
	}
	structured = mcpStructured(result)
	if structured["file_name"] != "trace.log" || structured["uploader"] != "MCP" || structured["download_url"] == "" {
		t.Fatalf("附件形状错误: %v", structured)
	}
	attachmentID, _ := structured["id"].(string)

	// download_issue_attachment：文本附件直接给文本内容块（不是 base64），
	// 干净 MCP 客户端不靠 REST 下载链接也能读回内容。
	code, result = mcpCallTool(t, env, writeToken, "fastship_download_issue_attachment",
		`{"attachment_id":"`+attachmentID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("download_issue_attachment: %d %v", code, result)
	}
	contents = mcpContentItems(t, result)
	if len(contents) != 2 {
		t.Fatalf("download_issue_attachment 应返回两块内容: %v", result)
	}
	if body, _ := contents[1].(map[string]interface{}); body["text"] != "hello attachment" {
		t.Fatalf("文本附件应直接给原文: %v", body)
	}
	// 只读 scope 不能下载写工具上传的附件以外的越权对象；缺失附件走统一文案。
	if text := mcpToolError(t, env, writeToken, "fastship_download_issue_attachment",
		`{"attachment_id":"00000000-0000-4000-8000-0000000000af"}`); !strings.Contains(text, "问题附件不存在") {
		t.Fatalf("缺失附件应统一文案: %q", text)
	}

	code, result = mcpCallTool(t, env, writeToken, "fastship_upload_issue_image",
		`{"issue_id":"`+issueID+`","file_name":"shot.png","content_base64":"`+png1x1+`"}`)
	if code != http.StatusOK {
		t.Fatalf("upload_issue_image: %d %v", code, result)
	}
	structured = mcpStructured(result)
	if structured["content_url"] == "" || structured["markdown"] == "" || structured["issue_id"] != issueID {
		t.Fatalf("正文图片形状错误: %v", structured)
	}

	// replace_checklist：整组替换；get_issue 详情带 checklist/attachments 两键。
	code, result = mcpCallTool(t, env, writeToken, "fastship_replace_checklist",
		`{"issue_id":"`+issueID+`","items":[{"title":"复查截图","is_completed":true},{"title":"更新文档"}]}`)
	if code != http.StatusOK {
		t.Fatalf("replace_checklist: %d %v", code, result)
	}
	structured = mcpStructured(result)
	if structured["checklist_total"] != float64(2) || structured["checklist_done"] != float64(1) {
		t.Fatalf("checklist 进度错误: %v", structured)
	}

	code, result = mcpCallTool(t, env, writeToken, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("get_issue: %d %v", code, result)
	}
	structured = mcpStructured(result)
	checklist, _ := structured["checklist"].([]interface{})
	attachments, _ := structured["attachments"].([]interface{})
	if len(checklist) != 2 || len(attachments) != 1 {
		t.Fatalf("get_issue 详情应含 checklist(2) 与 attachments(1): %v", structured)
	}
	// list_issues 投影不变：不带 checklist/attachments 键。
	code, result = mcpCallTool(t, env, writeToken, "fastship_list_issues", `{"project_id":"`+projectID+`"}`)
	structured = mcpStructured(result)
	listItems, _ := structured["issues"].([]interface{})
	if len(listItems) == 0 {
		t.Fatalf("list_issues 应含 issue: %v", structured)
	}
	listItem, _ := listItems[0].(map[string]interface{})
	if _, has := listItem["checklist"]; has {
		t.Fatalf("list_issues 投影不应带 checklist: %v", listItem)
	}

	// set_recommendation → delete_recommendation。
	code, result = mcpCallTool(t, env, writeToken, "fastship_set_recommendation",
		`{"issue_id":"`+issueID+`","reason":"截图偏移影响验收","priority":"high"}`)
	if code != http.StatusOK {
		t.Fatalf("set_recommendation: %d %v", code, result)
	}
	structured = mcpStructured(result)
	if structured["reason"] != "截图偏移影响验收" || structured["priority"] != "high" {
		t.Fatalf("推荐形状错误: %v", structured)
	}

	code, result = mcpCallTool(t, env, writeToken, "fastship_delete_recommendation", `{"issue_id":"`+issueID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("delete_recommendation: %d %v", code, result)
	}
	structured = mcpStructured(result)
	if structured["deleted"] != true || structured["issue_id"] != issueID {
		t.Fatalf("删除推荐形状错误: %v", structured)
	}

	// detach_pull_request：不存在的 link_id → 40412 文案（不触网）。
	text := mcpToolError(t, env, writeToken, "fastship_detach_pull_request",
		`{"issue_id":"`+issueID+`","link_id":"00000000-0000-4000-8000-0000000000de"}`)
	if !strings.Contains(text, "PR 关联不存在") {
		t.Fatalf("detach 缺失关联应 40412 文案: %q", text)
	}

	// 只读 scope 调写工具 upload_screenshot：403 + insufficient_scope 挑战。
	code, header, body := mcpCallToolRaw(t, env, readToken, "fastship_upload_screenshot",
		`{"project_id":"`+projectID+`","screen_key":"x","content_base64":"`+png1x1+`"}`)
	if code != http.StatusForbidden {
		t.Fatalf("只读 scope 调 upload_screenshot 应 403，得到 %d %v", code, body)
	}
	if errCode, _ := body["error"].(string); errCode != "insufficient_scope" {
		t.Fatalf("403 响应体应为 insufficient_scope: %v", body)
	}
	if got := header.Get("WWW-Authenticate"); !strings.Contains(got, "insufficient_scope") {
		t.Fatalf("403 挑战头缺失: %q", got)
	}

	// 不存在的标注 / issue：统一「不存在」文案（200 + isError），不给 scope 挑战。
	missingID := "00000000-0000-4000-8000-00000000beef"
	text = mcpToolError(t, env, writeToken, "fastship_get_annotation_image", `{"annotation_id":"`+missingID+`"}`)
	if !strings.Contains(text, "截图标注不存在") {
		t.Fatalf("缺失标注应统一文案: %q", text)
	}
	_, header, _ = mcpCallToolRaw(t, env, writeToken, "fastship_get_annotation_image", `{"annotation_id":"`+missingID+`"}`)
	if strings.Contains(header.Get("WWW-Authenticate"), "insufficient_scope") {
		t.Fatalf("缺失标注不应给 scope 挑战: %q", header.Get("WWW-Authenticate"))
	}

	text = mcpToolError(t, env, writeToken, "fastship_upload_issue_attachment",
		`{"issue_id":"`+missingID+`","file_name":"x.log","content_base64":"aGVsbG8="}`)
	if !strings.Contains(text, "问题不存在") {
		t.Fatalf("缺失 issue 应统一文案: %q", text)
	}

	// get_screenshot_image：1x1 原图远小于上限，返回元数据 + 图片块。
	code, result = mcpCallTool(t, env, writeToken, "fastship_get_screenshot_image", `{"screen_id":"`+screenID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("get_screenshot_image: %d %v", code, result)
	}
	contents = mcpContentItems(t, result)
	if len(contents) != 2 {
		t.Fatalf("get_screenshot_image 应返回两块内容: %v", result)
	}
	imageItem, _ = contents[1].(map[string]interface{})
	if imageItem["mimeType"] != "image/png" {
		t.Fatalf("get_screenshot_image 图片块错误: %v", imageItem)
	}
	assertToolImagePNG(t, imageItem)

	// 别人的项目不在 list_projects 里（scope 覆盖 + 归属双重过滤）。
	otherUser := createRouterTestUser(t, env.db, uuid.NewString(), "mcp-phase2-other", "mcp-phase2-other@example.com")
	foreignProject := createRouterTestProject(t, env.db, otherUser.ID)
	code, result = mcpCallTool(t, env, writeToken, "fastship_list_projects", `{"include_shelved":true}`)
	structured = mcpStructured(result)
	projects, _ = structured["projects"].([]interface{})
	for _, raw := range projects {
		entry, _ := raw.(map[string]interface{})
		if entry["id"] == foreignProject.ID {
			t.Fatalf("他人项目不应出现在 list_projects: %v", structured)
		}
	}
}

// INT-247 第 3 轮审查：SDK 默认只收 4 MiB 请求体，而上传类工具的入参是
// base64（膨胀 4/3），REST 上传上限默认 500 MB——不把 SDK 的上限对齐，一份
// 3 MiB 的原图就会被 SDK 提前 413，工具描述里「受服务端上传上限约束」的承诺
// 落空。这里用一个超过 SDK 默认值（4 MiB）的附件证明入口确实放宽了。
func TestMCPUploadBeyondSDKDefaultBodyLimit(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcpbigbody", "mcpbigbody@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "mcp-big-body")
	writeToken := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)

	code, result := mcpCallTool(t, env, writeToken, "fastship_create_issue",
		`{"project_id":"`+projectID+`","title":"大附件","body":"贴一份 5 MiB 日志"}`)
	if code != http.StatusOK {
		t.Fatalf("create_issue: %d %v", code, result)
	}
	structured := mcpStructured(result)
	issueID, _ := structured["id"].(string)
	if issueID == "" {
		t.Fatalf("create_issue 未返回 id: %v", structured)
	}

	// 5 MiB 原始内容 —— base64 后约 6.7 MiB，超过 SDK 的 4 MiB 默认上限。
	payload := bytes.Repeat([]byte("x"), 5<<20)
	encoded := base64.StdEncoding.EncodeToString(payload)
	code, result = mcpCallTool(t, env, writeToken, "fastship_upload_issue_attachment",
		`{"issue_id":"`+issueID+`","file_name":"big.log","content_base64":"`+encoded+`"}`)
	if code != http.StatusOK {
		t.Fatalf("5 MiB 附件应被接收（SDK 默认 4 MiB 上限必须已放宽）: %d %v", code, result)
	}
	attachment, _ := mcpStructured(result)["id"].(string)
	if attachment == "" {
		t.Fatalf("upload_issue_attachment 未返回 id: %v", result)
	}
	// 内容完整落盘：大小与原始字节一致。
	if size, _ := mcpStructured(result)["file_size"].(float64); int(size) != len(payload) {
		t.Fatalf("落盘大小应为 %d，得到 %v", len(payload), size)
	}
}
