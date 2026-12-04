package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/godbobo/fast_ship/server/internal/config"
	"github.com/godbobo/fast_ship/server/internal/service"
)

// OAuth 2.1 授权服务（INT-222）路由层测试：well-known 元数据、动态客户端
// 注册（DCR）、授权端点鉴权、完整授权码流程、refresh 流程与吊销即时生效。

func oauthEnv(t *testing.T) *routerTestEnv {
	t.Helper()
	return setupRouterTestEnv(t, func(c *config.Config) {
		c.Server.PublicURL = "https://fs.example.com"
	})
}

// oauthGetJSON GET 请求并解析 JSON 响应体。
func oauthGetJSON(t *testing.T, env *routerTestEnv, path string) (int, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	var body map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

// oauthPostRaw 以指定 Content-Type POST 原始 body（协议端点不套 envelope）。
func oauthPostRaw(t *testing.T, env *routerTestEnv, path, contentType, body string, headers map[string]string) (int, http.Header, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", contentType)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	var parsed map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	return rec.Code, rec.Header(), parsed
}

// oauthPostJSON JSON POST。
func oauthPostJSON(t *testing.T, env *routerTestEnv, path, body string, headers map[string]string) (int, map[string]interface{}) {
	t.Helper()
	code, _, parsed := oauthPostRaw(t, env, path, "application/json", body, headers)
	return code, parsed
}

// oauthRegisterClient 经 /oauth/register 注册一个客户端，返回 client_id。
func oauthRegisterClient(t *testing.T, env *routerTestEnv) string {
	t.Helper()
	code, body := oauthPostJSON(t, env, "/oauth/register",
		`{"client_name":"MCP 客户端","redirect_uris":["https://client.example.com/cb","http://127.0.0.1:8931/callback"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"]}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("register client: %d %v", code, body)
	}
	id, _ := body["client_id"].(string)
	if id == "" {
		t.Fatalf("register 响应缺 client_id: %v", body)
	}
	return id
}

// oauthPKCEPair 生成 S256 verifier/challenge 对。
func oauthPKCEPair() (string, string) {
	verifier := strings.Repeat("m", 64)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// oauthConsentRequest 走协议入口 GET /oauth/authorize，返回同意页地址里的
// 签名上下文（request）。scope 为空表示省略（交互选择）。
func oauthConsentRequest(t *testing.T, env *routerTestEnv, clientID, redirectURI, challenge, state, scope string) string {
	t.Helper()
	query := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	if state != "" {
		query.Set("state", state)
	}
	if scope != "" {
		query.Set("scope", scope)
	}
	req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+query.Encode(), nil)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /oauth/authorize 应 302，得到 %d %s", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Path != "/oauth/consent" {
		t.Fatalf("应跳转到 /oauth/consent，得到 %q", rec.Header().Get("Location"))
	}
	request := loc.Query().Get("request")
	if request == "" {
		t.Fatalf("跳转缺签名上下文: %s", rec.Header().Get("Location"))
	}
	return request
}

// oauthAuthorize 以 JWT 身份提交授权，返回 redirect 地址。
func oauthAuthorize(t *testing.T, env *routerTestEnv, jwt, request string, projectIDs []string, write bool) (int, string) {
	t.Helper()
	ids, _ := json.Marshal(projectIDs)
	body := `{"request":` + strconv.Quote(request) + `,"project_ids":` + string(ids) + `,"write":` + boolStr(write) + `}`
	code, resp := oauthPostJSON(t, env, "/api/oauth/authorize", body, map[string]string{"Authorization": "Bearer " + jwt})
	if code != http.StatusOK {
		return code, ""
	}
	data, _ := resp["data"].(map[string]interface{})
	redirect, _ := data["redirect"].(string)
	return code, redirect
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// oauthToken 调 token 端点（form 编码），返回 (status, body)。
func oauthToken(t *testing.T, env *routerTestEnv, form url.Values) (int, map[string]interface{}) {
	t.Helper()
	code, _, body := oauthPostRaw(t, env, "/oauth/token", "application/x-www-form-urlencoded", form.Encode(), nil)
	return code, body
}

// oauthJSONStringList 取元数据里的 JSON 字符串数组；键缺失或不是字符串数组时
// 返回 nil，供“必须不存在”断言使用。
func oauthJSONStringList(t *testing.T, body map[string]interface{}, key string) []string {
	t.Helper()
	raw, ok := body[key]
	if !ok {
		return nil
	}
	items, ok := raw.([]interface{})
	if !ok {
		t.Fatalf("%s 不是数组: %v", key, raw)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("%s 含非字符串元素: %v", key, raw)
		}
		out = append(out, s)
	}
	return out
}

// oauthAssertStringList 逐项比较元数据数组：用 slices.Equal 而不是拼接比较，
// 否则 ["a,b"] 与 ["a","b"] 相等，漏掉误序列化。
func oauthAssertStringList(t *testing.T, body map[string]interface{}, key string, want []string) {
	t.Helper()
	got := oauthJSONStringList(t, body, key)
	if !slices.Equal(got, want) {
		t.Fatalf("%s 错误: got %v, want %v", key, got, want)
	}
}

// oauthAssertAbsent 断言元数据不含某个字段（发现文档里的 optional 字段）。
func oauthAssertAbsent(t *testing.T, body map[string]interface{}, key string) {
	t.Helper()
	if v, ok := body[key]; ok {
		t.Fatalf("元数据不应包含 %s: %v", key, v)
	}
}

func TestOAuthWellKnownMetadata(t *testing.T) {
	env := oauthEnv(t)

	code, body := oauthGetJSON(t, env, "/.well-known/oauth-protected-resource")
	if code != http.StatusOK {
		t.Fatalf("protected-resource: %d %v", code, body)
	}
	if body["resource"] != "https://fs.example.com/mcp" {
		t.Fatalf("resource 错误: %v", body["resource"])
	}
	if servers, _ := body["authorization_servers"].([]interface{}); len(servers) != 1 || servers[0] != "https://fs.example.com" {
		t.Fatalf("authorization_servers 错误: %v", servers)
	}
	// 无可枚举初始 scope：发现文档不编造 project:<uuid>:… 模板。
	oauthAssertAbsent(t, body, "scopes_supported")

	code, body = oauthGetJSON(t, env, "/.well-known/oauth-authorization-server")
	if code != http.StatusOK {
		t.Fatalf("authorization-server: %d %v", code, body)
	}
	if body["issuer"] != "https://fs.example.com" ||
		body["authorization_endpoint"] != "https://fs.example.com/oauth/authorize" ||
		body["token_endpoint"] != "https://fs.example.com/oauth/token" ||
		body["registration_endpoint"] != "https://fs.example.com/oauth/register" {
		t.Fatalf("8414 元数据错误: %v", body)
	}
	// RFC 8414 规范键：客户端（MCP SDK 等）只认 *_supported。
	oauthAssertStringList(t, body, "response_types_supported", []string{"code"})
	oauthAssertStringList(t, body, "grant_types_supported", []string{"authorization_code", "refresh_token"})
	oauthAssertStringList(t, body, "code_challenge_methods_supported", []string{"S256"})
	oauthAssertStringList(t, body, "token_endpoint_auth_methods_supported", []string{"none"})
	if body["authorization_response_iss_parameter_supported"] != true {
		t.Fatalf("应声明 authorization_response_iss_parameter_supported: %v", body["authorization_response_iss_parameter_supported"])
	}
	for _, legacy := range []string{
		"response_types",
		"grant_types",
		"code_challenge_methods",
		"token_endpoint_auth_methods",
		"scopes_supported",
	} {
		oauthAssertAbsent(t, body, legacy)
	}
}

// TestOAuthWellKnownPathVariants RFC 9728 §3.1 的路径变体：资源带路径时客户端会
// 探测 `/.well-known/oauth-protected-resource/mcp`，两个地址必须返回同一份 JSON，
// 且都不能落到 Web 的 SPA 回落。
func TestOAuthWellKnownPathVariants(t *testing.T) {
	webDistDir := t.TempDir()
	indexHTML := []byte("<!doctype html><html><body><div id=\"root\"></div></body></html>")
	if err := os.WriteFile(filepath.Join(webDistDir, "index.html"), indexHTML, 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}

	env := setupRouterTestEnv(t, func(c *config.Config) {
		c.Server.PublicURL = "https://fs.example.com"
		c.Server.WebDistDir = webDistDir
	})

	paths := []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
	}
	bodies := make([]map[string]interface{}, len(paths))
	for i, p := range paths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", p, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("%s 落到了非 JSON 响应（Content-Type=%q）", p, ct)
		}
		if strings.Contains(rec.Body.String(), "<!doctype html>") {
			t.Fatalf("%s 落到了 SPA 回落: %s", p, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &bodies[i]); err != nil {
			t.Fatalf("%s 不是 JSON: %v", p, err)
		}
	}
	if !reflect.DeepEqual(bodies[0], bodies[1]) {
		t.Fatalf("两个地址返回不同元数据:\n%s\n%s", bodies[0], bodies[1])
	}
	if bodies[1]["resource"] != "https://fs.example.com/mcp" {
		t.Fatalf("path 变体的 resource 错误: %v", bodies[1]["resource"])
	}
}

func TestOAuthDynamicClientRegistration(t *testing.T) {
	env := oauthEnv(t)

	// 成功注册：201 + client_id，无 secret。
	code, body := oauthPostJSON(t, env, "/oauth/register",
		`{"client_name":"MCP 客户端","redirect_uris":["https://client.example.com/cb","http://127.0.0.1:8931/callback"],"token_endpoint_auth_method":"none","software_id":"unknown-field-ignored"}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("register: %d %v", code, body)
	}
	if id, _ := body["client_id"].(string); id == "" {
		t.Fatalf("缺 client_id: %v", body)
	}
	if body["token_endpoint_auth_method"] != "none" {
		t.Fatalf("auth_method 应为 none: %v", body)
	}
	if _, hasSecret := body["client_secret"]; hasSecret {
		t.Fatalf("公开客户端不应返回 client_secret")
	}

	// 非法 redirect_uri：400 invalid_redirect_uri。
	code, body = oauthPostJSON(t, env, "/oauth/register",
		`{"client_name":"bad","redirect_uris":["http://evil.example.com/cb"]}`, nil)
	if code != http.StatusBadRequest || body["error"] != "invalid_redirect_uri" {
		t.Fatalf("非回环 http 应 invalid_redirect_uri: %d %v", code, body)
	}

	// auth_method 非 none：400。
	code, body = oauthPostJSON(t, env, "/oauth/register",
		`{"client_name":"bad","redirect_uris":["https://client.example.com/cb"],"token_endpoint_auth_method":"client_secret_basic"}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("auth_method 非 none 应拒绝: %d %v", code, body)
	}
}

// 协议入口 GET /oauth/authorize：客户端/回调未校验前直接 400、绝不重定向；
// 校验通过后带签名上下文进入同意页。管理预取只接受签名上下文且未登录 401。
func TestOAuthAuthorizeEndpointAuth(t *testing.T) {
	env := oauthEnv(t)

	// 未知 client / 未注册回调 / 缺参数：400，无 Location。
	for _, path := range []string{
		"/oauth/authorize",
		"/oauth/authorize?client_id=nope&redirect_uri=" + url.QueryEscape("https://client.example.com/cb"),
		"/oauth/authorize?client_id=nope&redirect_uri=" + url.QueryEscape("https://evil.example.com/cb"),
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
			t.Fatalf("%s 应 400 且不重定向，得到 %d %q", path, rec.Code, rec.Header().Get("Location"))
		}
	}

	// 管理预取未登录 401。
	_, challenge := oauthPKCEPair()
	code, _ := oauthGetJSON(t, env, "/api/oauth/authorize?request=x")
	if code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401，得到 %d", code)
	}

	auth := registerAndLoginRouterUser(t, env.router, "oauthuser", "oauthuser@example.com", "Password123")
	clientID := oauthRegisterClient(t, env)
	request := oauthConsentRequest(t, env, clientID, "https://client.example.com/cb", challenge, "", "")

	req := httptest.NewRequest(http.MethodGet, "/api/oauth/authorize?request="+url.QueryEscape(request), nil)
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authorize preview: %d %s", rec.Code, rec.Body.String())
	}
	var envelope struct {
		ClientName string `json:"client_name"`
		Projects   []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"projects"`
		Scopes      []string `json:"scopes"`
		ScopeLocked bool     `json:"scope_locked"`
	}
	decodeRouterEnvelope(t, rec, &envelope)
	if envelope.ClientName != "MCP 客户端" || len(envelope.Projects) != 0 || envelope.ScopeLocked || len(envelope.Scopes) != 0 {
		t.Fatalf("preview 数据错误: %+v body=%s", envelope, rec.Body.String())
	}
}

// 完整授权码流程：注册 → 项目 → 授权 → 换 token → 校验 access。
func TestOAuthFullAuthorizationCodeFlow(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "oauthflow", "oauthflow@example.com", "Password123")

	// 经 REST 建一个项目（归属当前用户）。
	code, body := doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodPost, "/api/projects", `{"name":"oauth-flow-project","description":"d"}`)
	if code != http.StatusOK {
		t.Fatalf("create project: %d %v", code, body)
	}
	projectID, _ := body["data"].(map[string]interface{})["id"].(string)
	if projectID == "" {
		t.Fatalf("缺项目 id: %v", body)
	}

	clientID := oauthRegisterClient(t, env)
	verifier, challenge := oauthPKCEPair()
	request := oauthConsentRequest(t, env, clientID, "https://client.example.com/cb", challenge, "st-xyz", "")

	// GET 预取：应列出该项目。
	req := httptest.NewRequest(http.MethodGet, "/api/oauth/authorize?request="+url.QueryEscape(request), nil)
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	var preview struct {
		Projects []struct {
			ID string `json:"id"`
		} `json:"projects"`
	}
	decodeRouterEnvelope(t, rec, &preview)
	if len(preview.Projects) != 1 || preview.Projects[0].ID != projectID {
		t.Fatalf("preview 项目清单错误: %+v", preview)
	}

	// POST 授权：redirect 带 code + state + iss。
	code, redirect := oauthAuthorize(t, env, auth.Token, request, []string{projectID}, true)
	if code != http.StatusOK || !strings.HasPrefix(redirect, "https://client.example.com/cb?") {
		t.Fatalf("authorize: %d %q", code, redirect)
	}
	u, err := url.Parse(redirect)
	if err != nil {
		t.Fatalf("parse redirect: %v", err)
	}
	q := u.Query()
	if q.Get("code") == "" || q.Get("state") != "st-xyz" || q.Get("iss") != "https://fs.example.com" {
		t.Fatalf("redirect 缺 code/state/iss: %s", redirect)
	}
	authCode := q.Get("code")

	// token 端点：错误的 redirect_uri 拒绝。
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", clientID)
	form.Set("code", authCode)
	form.Set("redirect_uri", "https://client.example.com/other")
	form.Set("code_verifier", verifier)
	code, body = oauthToken(t, env, form)
	if code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("redirect_uri 不匹配应 invalid_grant: %d %v", code, body)
	}

	// 正确兑换。
	form.Set("redirect_uri", "https://client.example.com/cb")
	code, body = oauthToken(t, env, form)
	if code != http.StatusOK {
		t.Fatalf("token: %d %v", code, body)
	}
	if body["token_type"] != "Bearer" || body["expires_in"].(float64) != 3600 {
		t.Fatalf("token 响应形状错误: %v", body)
	}
	access, _ := body["access_token"].(string)
	refresh, _ := body["refresh_token"].(string)
	if !strings.HasPrefix(access, "fsm_") || !strings.HasPrefix(refresh, "fsn_") {
		t.Fatalf("令牌前缀错误: %v", body)
	}

	// access 可被资源服务器校验，scope 覆盖项目写权限。
	info, err := env.oauthService.ValidateAccessToken(context.Background(), access)
	if err != nil {
		t.Fatalf("validate access: %v", err)
	}
	if !service.ScopeHasWrite(info.Scopes, projectID) {
		t.Fatalf("scope 应含 write: %s", info.Scopes)
	}

	// refresh 流程。
	rform := url.Values{}
	rform.Set("grant_type", "refresh_token")
	rform.Set("client_id", clientID)
	rform.Set("refresh_token", refresh)
	code, body = oauthToken(t, env, rform)
	if code != http.StatusOK {
		t.Fatalf("refresh: %d %v", code, body)
	}
	nextAccess, _ := body["access_token"].(string)
	if nextAccess == "" || nextAccess == access {
		t.Fatalf("refresh 应换出新 access")
	}
	if _, err := env.oauthService.ValidateAccessToken(context.Background(), nextAccess); err != nil {
		t.Fatalf("刷新后的 access 应有效: %v", err)
	}

	// 授权码重放：invalid_grant，并撤销该码对应的家族（刷新后的 access 失效）。
	code, body = oauthToken(t, env, form)
	if code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("授权码重放应 invalid_grant: %d %v", code, body)
	}
	if _, err := env.oauthService.ValidateAccessToken(context.Background(), nextAccess); err == nil {
		t.Fatalf("授权码重放后该家族 access 应失效")
	}

	// DELETE 授权 → 授权清单清空。
	listCode, listBody := doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodGet, "/api/oauth/authorizations", "")
	if listCode != http.StatusOK {
		t.Fatalf("list authorizations: %d %v", listCode, listBody)
	}
	items, _ := listBody["data"].([]interface{})
	if len(items) != 1 {
		t.Fatalf("应有 1 条授权: %v", listBody)
	}
	authID, _ := items[0].(map[string]interface{})["id"].(string)
	delCode, delBody := doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodDelete, "/api/oauth/authorizations/"+authID, "")
	if delCode != http.StatusOK {
		t.Fatalf("delete authorization: %d %v", delCode, delBody)
	}
	if _, err := env.oauthService.ValidateAccessToken(context.Background(), nextAccess); err == nil {
		t.Fatalf("吊销授权后 access 校验应失败")
	}

	// 旧 refresh 重放拒绝。
	code, _ = oauthToken(t, env, rform)
	if code != http.StatusBadRequest {
		t.Fatalf("旧 refresh 重放应拒绝")
	}
}

// doRouterJSON 带 JSON body 的路由调用，返回 (status, parsed body)。
func doRouterJSON(t *testing.T, env *routerTestEnv, bearer string, method, path, body string) (int, map[string]interface{}) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	}
	req := httptest.NewRequest(method, path, reader)
	if bearer != "" {
		req.Header.Set("Authorization", bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	var parsed map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	return rec.Code, parsed
}

// doRouterJSON 带 JSON body 的路由调用，返回 (status, parsed body)。

// deny 端点只接受未过期的签名上下文：302 回调 error=access_denied + state + iss；
// 原始回调参数入口已删除，任何未签名请求 400 且不重定向。
func TestOAuthDenyRedirect(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "denyuser", "denyuser@example.com", "Password123!")
	const redirectURI = "https://client.example.com/cb"

	clientID := oauthRegisterClient(t, env)
	_, challenge := oauthPKCEPair()
	request := oauthConsentRequest(t, env, clientID, redirectURI, challenge, "deny-st", "")
	_ = auth

	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/deny?request="+url.QueryEscape(request), nil))
	if w.Code != http.StatusFound {
		t.Fatalf("deny 应 302: %d %s", w.Code, w.Body.String())
	}
	loc, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse location: %v", err)
	}
	locQuery := loc.Query()
	if !strings.HasPrefix(w.Header().Get("Location"), redirectURI+"?") ||
		locQuery.Get("error") != "access_denied" ||
		locQuery.Get("state") != "deny-st" ||
		locQuery.Get("iss") != "https://fs.example.com" {
		t.Fatalf("Location 错误: %s", w.Header().Get("Location"))
	}

	// 旧入口（原始 client_id/redirect_uri）不再接受：400 且无 Location。
	w = httptest.NewRecorder()
	env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/deny?client_id="+clientID+"&redirect_uri="+url.QueryEscape(redirectURI)+"&state=x", nil))
	if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
		t.Fatalf("未签名 deny 应 400 且不重定向: %d %q", w.Code, w.Header().Get("Location"))
	}

	// 篡改签名：400。
	w = httptest.NewRecorder()
	env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/deny?request="+url.QueryEscape(request+"x"), nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("篡改上下文应 400: %d", w.Code)
	}
}

// 协议入口参数错误：已验证回调上的错误按 OAuth error 回跳并原样带回 state/iss；
// 未验证回调的错误（client/redirect）直接 400。
func TestOAuthAuthorizeRequestErrors(t *testing.T) {
	env := oauthEnv(t)
	clientID := oauthRegisterClient(t, env)
	redirectURI := "https://client.example.com/cb"
	_, challenge := oauthPKCEPair()

	base := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"err-st"},
	}
	cases := []struct {
		name   string
		mutate func(url.Values)
		want   string
	}{
		{"不支持的响应类型", func(v url.Values) { v.Set("response_type", "token") }, "unsupported_response_type"},
		{"缺响应类型", func(v url.Values) { v.Del("response_type") }, "invalid_request"},
		{"PKCE 方法非 S256", func(v url.Values) { v.Set("code_challenge_method", "plain") }, "invalid_request"},
		{"challenge 非规范", func(v url.Values) { v.Set("code_challenge", "abc") }, "invalid_request"},
		{"未知 scope", func(v url.Values) { v.Set("scope", "project:<uuid>:read") }, "invalid_scope"},
		{"资源不匹配", func(v url.Values) { v.Set("resource", "https://evil.example.com/mcp") }, "invalid_target"},
	}
	for _, tc := range cases {
		query := url.Values{}
		for k, v := range base {
			query[k] = append([]string(nil), v...)
		}
		tc.mutate(query)
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+query.Encode(), nil))
		if w.Code != http.StatusFound {
			t.Fatalf("%s: 应回跳错误，得到 %d %s", tc.name, w.Code, w.Body.String())
		}
		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil {
			t.Fatalf("%s: parse: %v", tc.name, err)
		}
		q := loc.Query()
		if q.Get("error") != tc.want || q.Get("state") != "err-st" || q.Get("iss") != "https://fs.example.com" {
			t.Fatalf("%s: 错误回跳不对: %s", tc.name, w.Header().Get("Location"))
		}
	}

	// 重复 state：无法安全选择回调，400。
	dup := base.Encode() + "&state=other"
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+dup, nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("重复 state 应 400，得到 %d", w.Code)
	}

	// 回调已验证后的其他重复参数：按 RFC 6749 §4.1.2.1 回跳 invalid_request。
	for _, tc := range []struct {
		key    string
		suffix string
	}{
		{"response_type", "&response_type=x"},
		{"code_challenge", "&code_challenge=x"},
		{"code_challenge_method", "&code_challenge_method=plain"},
		{"resource", "&resource=x&resource=y"},
	} {
		key := tc.key
		dup := base.Encode() + tc.suffix
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+dup, nil))
		loc, err := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusFound || err != nil || loc.Query().Get("error") != "invalid_request" ||
			loc.Query().Get("state") != "err-st" || loc.Query().Get("iss") != "https://fs.example.com" {
			t.Fatalf("重复 %s 应回跳 invalid_request: %d %q", key, w.Code, w.Header().Get("Location"))
		}
	}

	// state 过长：会原样签进上下文与 Location，按 invalid_request 回跳。
	longState := url.Values{}
	for k, v := range base {
		longState[k] = append([]string(nil), v...)
	}
	longState.Set("state", strings.Repeat("s", 513))
	w = httptest.NewRecorder()
	env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+longState.Encode(), nil))
	if loc, err := url.Parse(w.Header().Get("Location")); w.Code != http.StatusFound || err != nil || loc.Query().Get("error") != "invalid_request" {
		t.Fatalf("超长 state 应回跳 invalid_request: %d %q", w.Code, w.Header().Get("Location"))
	}

	// 畸形 query：不当作「未提供」，也不重定向。
	w = httptest.NewRecorder()
	env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+base.Encode()+"&resource=%zz", nil))
	if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
		t.Fatalf("带有效回调的畸形 query 也应 400 且无 Location: %d %q", w.Code, w.Header().Get("Location"))
	}

	// 未注册回调 + 不支持的响应类型：先验回调，400 且不重定向。
	w = httptest.NewRecorder()
	badRedirect := url.Values{}
	for k, v := range base {
		badRedirect[k] = append([]string(nil), v...)
	}
	badRedirect.Set("redirect_uri", "https://evil.example.com/cb")
	badRedirect.Set("response_type", "token")
	env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+badRedirect.Encode(), nil))
	if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
		t.Fatalf("未注册回调应 400 且无 Location: %d %q", w.Code, w.Header().Get("Location"))
	}

	// 正确请求：302 到 /oauth/consent 且带签名上下文。
	w = httptest.NewRecorder()
	env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+base.Encode(), nil))
	if w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), "/oauth/consent?request=") {
		t.Fatalf("成功请求应进同意页: %d %q", w.Code, w.Header().Get("Location"))
	}
}

// token 端点收紧：只接受 form、拒绝重复字段与 Basic/混合认证、移除密码忽略的
// Basic 回退；失败响应不带令牌或 verifier 明文。
func TestOAuthTokenEndpointHardening(t *testing.T) {
	env := oauthEnv(t)
	clientID := oauthRegisterClient(t, env)
	verifier, challenge := oauthPKCEPair()
	_ = challenge

	// JSON 请求体：拒绝。
	code, _, body := oauthPostRaw(t, env, "/oauth/token", "application/json",
		`{"grant_type":"authorization_code","client_id":"`+clientID+`"}`, nil)
	if code != http.StatusBadRequest || body["error"] != "invalid_request" {
		t.Fatalf("JSON body 应 invalid_request: %d %v", code, body)
	}

	// Basic 认证：不再接受。
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", clientID)
	form.Set("code", "x")
	form.Set("code_verifier", verifier)
	code, body = oauthToken(t, env, form)
	if code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("无效 code 应 invalid_grant: %d %v", code, body)
	}
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, "secret")
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") {
		t.Fatalf("Basic 认证应拒绝: %d %s", rec.Code, rec.Body.String())
	}

	// 重复标准字段：拒绝，不静默取第一个。
	dup := form.Encode() + "&client_id=" + clientID
	code, _, body = oauthPostRaw(t, env, "/oauth/token", "application/x-www-form-urlencoded", dup, nil)
	if code != http.StatusBadRequest || body["error"] != "invalid_request" {
		t.Fatalf("重复 client_id 应 invalid_request: %d %v", code, body)
	}

	// client_secret（公开客户端）：拒绝。
	form.Set("client_secret", "secret")
	code, body = oauthToken(t, env, form)
	if code != http.StatusBadRequest || body["error"] != "invalid_request" {
		t.Fatalf("client_secret 应 invalid_request: %d %v", code, body)
	}
	form.Del("client_secret")

	// client_secret 放进 query 同样拒绝：公开客户端不允许把凭证写进 URL。
	code, _, body = oauthPostRaw(t, env, "/oauth/token?client_secret=secret",
		"application/x-www-form-urlencoded", form.Encode(), nil)
	if code != http.StatusBadRequest || body["error"] != "invalid_request" {
		t.Fatalf("query client_secret 应 invalid_request: %d %v", code, body)
	}
}

// 刷新令牌重用：撤销该家族并回 invalid_grant（先提交撤销），其他家族不受影响。
func TestOAuthRefreshReuseRevokesFamily(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "oauthreuse", "oauthreuse@example.com", "Password123")
	_, body := doRouterJSON(t, env, "Bearer "+auth.Token, http.MethodPost, "/api/projects", `{"name":"reuse-project","description":"d"}`)
	projectID, _ := body["data"].(map[string]interface{})["id"].(string)
	clientID := oauthRegisterClient(t, env)
	verifier, challenge := oauthPKCEPair()

	exchange := func(state string) (string, string) {
		request := oauthConsentRequest(t, env, clientID, "https://client.example.com/cb", challenge, state, "")
		code, redirect := oauthAuthorize(t, env, auth.Token, request, []string{projectID}, true)
		if code != http.StatusOK {
			t.Fatalf("authorize: %d %q", code, redirect)
		}
		u, err := url.Parse(redirect)
		if err != nil {
			t.Fatalf("parse redirect: %v", err)
		}
		form := url.Values{}
		form.Set("grant_type", "authorization_code")
		form.Set("client_id", clientID)
		form.Set("code", u.Query().Get("code"))
		form.Set("redirect_uri", "https://client.example.com/cb")
		form.Set("code_verifier", verifier)
		status, tokenBody := oauthToken(t, env, form)
		if status != http.StatusOK {
			t.Fatalf("token: %d %v", status, tokenBody)
		}
		access, _ := tokenBody["access_token"].(string)
		refresh, _ := tokenBody["refresh_token"].(string)
		return access, refresh
	}

	access1, refresh1 := exchange("s1")
	access2, _ := exchange("s2")

	// 正常轮换 family1。
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", clientID)
	form.Set("refresh_token", refresh1)
	status, tokenBody := oauthToken(t, env, form)
	if status != http.StatusOK {
		t.Fatalf("refresh: %d %v", status, tokenBody)
	}
	nextAccess, _ := tokenBody["access_token"].(string)

	// 重用旧 refresh：invalid_grant，且 family1 全部 access 失效。
	status, tokenBody = oauthToken(t, env, form)
	if status != http.StatusBadRequest || tokenBody["error"] != "invalid_grant" {
		t.Fatalf("重用 refresh 应 invalid_grant: %d %v", status, tokenBody)
	}
	for _, token := range []string{access1, nextAccess} {
		if _, err := env.oauthService.ValidateAccessToken(context.Background(), token); err == nil {
			t.Fatalf("家族撤销后 access 应失效")
		}
	}
	// 其他家族不受影响。
	if _, err := env.oauthService.ValidateAccessToken(context.Background(), access2); err != nil {
		t.Fatalf("其他家族 access 应仍有效: %v", err)
	}
}

// issuer 不合规（http 或带路径前缀）时协议面整体 503 + ASCII 配置提示；
// REST/Web 的 public_url 语义不变（这里只断言协议端点）。
func TestOAuthIssuerRequiresHTTPSOrigin(t *testing.T) {
	for _, publicURL := range []string{"http://fs.example.com", "https://fs.example.com/fastship"} {
		env := setupRouterTestEnv(t, func(c *config.Config) {
			c.Server.PublicURL = publicURL
		})
		for _, path := range []string{
			"/.well-known/oauth-protected-resource",
			"/.well-known/oauth-authorization-server",
			"/.well-known/oauth-protected-resource/mcp",
		} {
			code, body := oauthGetJSON(t, env, path)
			if code != http.StatusServiceUnavailable || body["error"] != "temporarily_unavailable" {
				t.Fatalf("%s（public_url=%s）应 503 temporarily_unavailable: %d %v", path, publicURL, code, body)
			}
		}
		// 注册端点也不可用：不能写库签发永远无法使用的客户端。
		code, body := oauthPostJSON(t, env, "/oauth/register",
			`{"client_name":"x","redirect_uris":["https://client.example.com/cb"]}`, nil)
		if code != http.StatusServiceUnavailable || body["error"] != "temporarily_unavailable" {
			t.Fatalf("/oauth/register（public_url=%s）应 503: %d %v", publicURL, code, body)
		}
		// 无 Bearer 的 /mcp 也按 503（写不出绝对 resource_metadata）。
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("/mcp（public_url=%s）应 503，得到 %d", publicURL, rec.Code)
		}
	}
}
