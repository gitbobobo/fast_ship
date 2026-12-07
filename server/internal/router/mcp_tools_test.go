package router

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/google/uuid"
)

// INT-247 接单闭环工具的端到端：get_issue 详情投影、list_comments、
// set_workflow_status、set_collab_document、attach/sync_pull_requests 的
// 入参校验、scope 与归属口径。复用 mcp_rest_test.go 的 OAuth 基建
// （oauthEnv / registerAndLoginRouterUser / mcpCreateProject /
// mcpAuthorizeToken / mcpCallTool / mcpCallToolRaw）。
//
// 两种 forge 的关联成功、重复关联不建双行、sync 部分失败已由 service 级
// issue_pull_request*_test.go 覆盖（替身注入 newPRClient）；MCP 层是薄
// 委托，这里只在本地失败边界上验证「失败不落行」，不触网。
//
// mcpStructured 取工具结果的 structuredContent（SDK JSON 模式直返时回退
// 到整个 result，与 mcpFirstIssueID 同口径）。
func mcpStructured(result map[string]interface{}) map[string]interface{} {
	structured, _ := result["structuredContent"].(map[string]interface{})
	if structured == nil {
		structured = result
	}
	return structured
}

// mcpToolError 断言工具以 200 + isError 失败并返回错误文案。
func mcpToolError(t *testing.T, env *routerTestEnv, bearer, name, args string) string {
	t.Helper()
	code, result := mcpCallTool(t, env, bearer, name, args)
	if code != http.StatusOK {
		t.Fatalf("%s 应保持 SDK 语义（200 + isError），得到 %d %v", name, code, result)
	}
	if isError, _ := result["isError"].(bool); !isError {
		t.Fatalf("%s 应被拒: %v", name, result)
	}
	return toolErrorText(result)
}

// mcpCreateToolIssue 用 create_issue 工具建一个 internal issue，返回 id。
func mcpCreateToolIssue(t *testing.T, env *routerTestEnv, token, projectID, title string) string {
	t.Helper()
	code, result := mcpCallTool(t, env, token, "fastship_create_issue",
		`{"project_id":"`+projectID+`","title":"`+title+`"}`)
	if code != http.StatusOK {
		t.Fatalf("create_issue: %d %v", code, result)
	}
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("create_issue 工具错误: %v", result)
	}
	structured := mcpStructured(result)
	id, _ := structured["id"].(string)
	if id == "" {
		t.Fatalf("create_issue 缺 id: %v", result)
	}
	return id
}

// get_issue 附带 collab（初始两端 null）与 pull_requests（空数组非 null）；
// list_issues 条目保持精简投影，不含这两个键。
func TestMCPGetIssueDetailProjection(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-detail", "mcp-detail@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "detail-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)
	issueID := mcpCreateToolIssue(t, env, token, projectID, "详情投影")

	code, result := mcpCallTool(t, env, token, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("get_issue: %d %v", code, result)
	}
	structured := mcpStructured(result)
	collab, ok := structured["collab"].(map[string]interface{})
	if !ok {
		t.Fatalf("get_issue 应带 collab 对象: %v", result)
	}
	if v, has := collab["consensus"]; !has || v != nil {
		t.Fatalf("初始 consensus 应为 null: %v", collab)
	}
	if v, has := collab["summary"]; !has || v != nil {
		t.Fatalf("初始 summary 应为 null: %v", collab)
	}
	prs, ok := structured["pull_requests"].([]interface{})
	if !ok || len(prs) != 0 {
		t.Fatalf("pull_requests 应为空数组而非 null: %v", structured["pull_requests"])
	}

	code, result = mcpCallTool(t, env, token, "fastship_list_issues", `{"project_id":"`+projectID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("list_issues: %d %v", code, result)
	}
	structured = mcpStructured(result)
	issues, _ := structured["issues"].([]interface{})
	if len(issues) == 0 {
		t.Fatalf("list_issues 应含新建 issue: %v", result)
	}
	item, _ := issues[0].(map[string]interface{})
	for _, key := range []string{"collab", "pull_requests"} {
		if _, has := item[key]; has {
			t.Fatalf("list_issues 条目不应带 %s 键（保持精简）: %v", key, item)
		}
	}
}

// list_comments：缺省分页与夹取（page_size>100 → 100）、total 与条目形状。
func TestMCPListComments(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-comments", "mcp-comments@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "comments-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)
	issueID := mcpCreateToolIssue(t, env, token, projectID, "评论列表")

	for _, body := range []string{"第一条", "第二条", "第三条"} {
		code, result := mcpCallTool(t, env, token, "fastship_add_comment",
			`{"issue_id":"`+issueID+`","body":"`+body+`"}`)
		if isError, _ := result["isError"].(bool); isError {
			t.Fatalf("add_comment 工具错误: %v", result)
		}
		if code != http.StatusOK {
			t.Fatalf("add_comment: %d %v", code, result)
		}
	}

	// 缺省：page=1、page_size=50，total 为全量。
	code, result := mcpCallTool(t, env, token, "fastship_list_comments", `{"issue_id":"`+issueID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("list_comments: %d %v", code, result)
	}
	structured := mcpStructured(result)
	if structured["total"] != float64(3) {
		t.Fatalf("total 应为 3: %v", result)
	}
	if structured["page"] != float64(1) || structured["page_size"] != float64(50) {
		t.Fatalf("缺省分页应为 1/50: %v", structured)
	}
	comments, ok := structured["comments"].([]interface{})
	if !ok || len(comments) != 3 {
		t.Fatalf("comments 应为 3 条的数组: %v", structured["comments"])
	}
	first, _ := comments[0].(map[string]interface{})
	for _, key := range []string{"id", "body", "author", "created_at"} {
		if _, has := first[key]; !has {
			t.Fatalf("评论条目缺 %s 键: %v", key, first)
		}
	}

	// 夹取：page_size=500 → 100（仍返回全部 3 条）。
	code, result = mcpCallTool(t, env, token, "fastship_list_comments",
		`{"issue_id":"`+issueID+`","page_size":500}`)
	structured = mcpStructured(result)
	if structured["page_size"] != float64(100) {
		t.Fatalf("page_size>100 应夹取到 100: %v", structured)
	}
	comments, _ = structured["comments"].([]interface{})
	if len(comments) != 3 {
		t.Fatalf("夹取后第 1 页应仍是 3 条: %v", structured["comments"])
	}

	// 分页：每页 2 条，第 2 页剩 1 条。
	code, result = mcpCallTool(t, env, token, "fastship_list_comments",
		`{"issue_id":"`+issueID+`","page":2,"page_size":2}`)
	structured = mcpStructured(result)
	if structured["page"] != float64(2) || structured["page_size"] != float64(2) {
		t.Fatalf("分页参数应透传: %v", structured)
	}
	comments, _ = structured["comments"].([]interface{})
	if len(comments) != 1 {
		t.Fatalf("第 2 页应只剩 1 条: %v", structured["comments"])
	}

	// page_size=0 → 50 缺省。
	code, result = mcpCallTool(t, env, token, "fastship_list_comments",
		`{"issue_id":"`+issueID+`","page_size":0}`)
	structured = mcpStructured(result)
	if structured["page_size"] != float64(50) {
		t.Fatalf("page_size<1 应落 50: %v", structured)
	}
}

// set_workflow_status：非法值拒绝且不改库；合法值生效可读回；GitHub 镜像
// Issue 上本地推进只动 internal meta（state 仍 open、source 仍 github）。
func TestMCPSetWorkflowStatus(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-wf", "mcp-wf@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "wf-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)
	issueID := mcpCreateToolIssue(t, env, token, projectID, "工作流状态")

	// 非法值（含空串）被拒。
	for _, bad := range []string{"donee", ""} {
		text := mcpToolError(t, env, token, "fastship_set_workflow_status",
			`{"issue_id":"`+issueID+`","workflow_status":"`+bad+`"}`)
		if text != "请求参数无效" {
			t.Fatalf("非法 workflow_status(%q) 应按 ErrInvalidParams 文案拒绝: %q", bad, text)
		}
	}

	// 被拒后读回：workflow_status 未变（初始为空串）。
	_, result := mcpCallTool(t, env, token, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	structured := mcpStructured(result)
	if structured["workflow_status"] != "" {
		t.Fatalf("被拒调用不应改 internal meta: %v", structured["workflow_status"])
	}

	// 合法值生效并能读回（返回持久化后的值）。
	_, result = mcpCallTool(t, env, token, "fastship_set_workflow_status",
		`{"issue_id":"`+issueID+`","workflow_status":"in_progress"}`)
	structured = mcpStructured(result)
	if structured["workflow_status"] != "in_progress" {
		t.Fatalf("set_workflow_status 应返回持久化值: %v", result)
	}
	_, result = mcpCallTool(t, env, token, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	if structured := mcpStructured(result); structured["workflow_status"] != "in_progress" {
		t.Fatalf("get_issue 应读回 in_progress: %v", structured["workflow_status"])
	}

	// GitHub 镜像 Issue：本地推进只改 internal meta，state/source 不动
	//（sequence_number 错开，避免与 MCP 创建的 issue 撞唯一键）。
	mirror := createRouterTestIssue(t, env.db, projectID, func(i *model.Issue) {
		i.SequenceNumber = 99
	})
	_, result = mcpCallTool(t, env, token, "fastship_set_workflow_status",
		`{"issue_id":"`+mirror.ID+`","workflow_status":"done"}`)
	structured = mcpStructured(result)
	if structured["workflow_status"] != "done" {
		t.Fatalf("镜像 Issue 推进应生效: %v", result)
	}
	_, result = mcpCallTool(t, env, token, "fastship_get_issue", `{"issue_id":"`+mirror.ID+`"}`)
	structured = mcpStructured(result)
	if structured["workflow_status"] != "done" || structured["state"] != "open" || structured["source"] != "github" {
		t.Fatalf("镜像 Issue 只应动 internal meta（state 仍 open、source 仍 github）: %v", map[string]interface{}{
			"workflow_status": structured["workflow_status"],
			"state":           structured["state"],
			"source":          structured["source"],
		})
	}
}

// set_collab_document：非法 kind 与空正文/纯空白拒绝；consensus 与 summary
// 互不覆盖；写入内容能在 get_issue 的 collab 里读回。
func TestMCPSetCollabDocument(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-collab", "mcp-collab@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "collab-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)
	issueID := mcpCreateToolIssue(t, env, token, projectID, "协作区")

	// 非法 kind 被拒。
	if text := mcpToolError(t, env, token, "fastship_set_collab_document",
		`{"issue_id":"`+issueID+`","kind":"notes","body":"内容"}`); text != "请求参数无效" {
		t.Fatalf("非法 kind 应按 ErrInvalidParams 文案拒绝: %q", text)
	}
	// 空正文 / 纯空白由服务层拒绝（反引号原始字面量让 payload 里的控制字符
	// 保持转义形态，JSON 才合法）。
	for _, bad := range []string{"", `   \n\t `} {
		mcpToolError(t, env, token, "fastship_set_collab_document",
			`{"issue_id":"`+issueID+`","kind":"consensus","body":"`+bad+`"}`)
	}

	// 写 consensus 后 summary 仍为 null。
	_, result := mcpCallTool(t, env, token, "fastship_set_collab_document",
		`{"issue_id":"`+issueID+`","kind":"consensus","body":"共识初版"}`)
	structured := mcpStructured(result)
	if structured["body"] != "共识初版" {
		t.Fatalf("set_collab_document 应返回保存后的文档: %v", result)
	}
	_, result = mcpCallTool(t, env, token, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	collab := mcpStructured(result)["collab"].(map[string]interface{})
	if collab["consensus"] == nil || collab["summary"] != nil {
		t.Fatalf("写 consensus 后 summary 应仍为 null: %v", collab)
	}

	// 再写 summary：consensus 内容不变（互不覆盖）。
	_, result = mcpCallTool(t, env, token, "fastship_set_collab_document",
		`{"issue_id":"`+issueID+`","kind":"summary","body":"交付总结"}`)
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("写 summary 工具错误: %v", result)
	}
	_, result = mcpCallTool(t, env, token, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	collab = mcpStructured(result)["collab"].(map[string]interface{})
	consensus, _ := collab["consensus"].(map[string]interface{})
	summary, _ := collab["summary"].(map[string]interface{})
	if consensus == nil || summary == nil {
		t.Fatalf("两份文档都应存在: %v", collab)
	}
	if consensus["body"] != "共识初版" || summary["body"] != "交付总结" {
		t.Fatalf("consensus 与 summary 互不覆盖: %v", collab)
	}
}

// 只读 scope：list_comments 成功；全部写工具 403 + insufficient_scope 挑战
// 且无副作用（workflow_status 不变、collab 仍 null、无评论落库）。
func TestMCPReadOnlyScopeWriteToolsRejected(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-ro", "mcp-ro@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "ro-project")
	readToken := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, false)
	writeToken := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)
	issueID := mcpCreateToolIssue(t, env, writeToken, projectID, "只读边界")

	// 读工具只需 read scope。
	code, result := mcpCallTool(t, env, readToken, "fastship_list_comments", `{"issue_id":"`+issueID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("list_comments: %d %v", code, result)
	}
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("只读 list_comments 不应失败: %v", result)
	}

	// 写工具逐个 403（set_workflow_status / set_collab_document /
	// attach_pull_request / sync_pull_requests 四个新工具 + 原有 add_comment
	// 作口径参照），挑战 scope 是同项目 write。
	calls := []struct{ name, args string }{
		{"fastship_set_workflow_status", `{"issue_id":"` + issueID + `","workflow_status":"done"}`},
		{"fastship_set_collab_document", `{"issue_id":"` + issueID + `","kind":"consensus","body":"不该写入"}`},
		{"fastship_attach_pull_request", `{"issue_id":"` + issueID + `","url":"https://github.com/octocat/Hello-World/pull/7"}`},
		{"fastship_sync_pull_requests", `{"issue_id":"` + issueID + `"}`},
		{"fastship_add_comment", `{"issue_id":"` + issueID + `","body":"不该写入"}`},
	}
	for _, call := range calls {
		code, header, body := mcpCallToolRaw(t, env, readToken, call.name, call.args)
		if code != http.StatusForbidden {
			t.Fatalf("%s 只读 scope 应 403，得到 %d %v", call.name, code, body)
		}
		if errCode, _ := body["error"].(string); errCode != "insufficient_scope" {
			t.Fatalf("%s 403 响应体应为 insufficient_scope: %v", call.name, body)
		}
		want := `Bearer error="insufficient_scope", scope="project:` + projectID + `:write"`
		if got := header.Get("WWW-Authenticate"); !strings.HasPrefix(got, want) {
			t.Fatalf("%s 挑战头应以 %q 开头，得到 %q", call.name, want, got)
		}
	}

	// 无副作用：workflow_status 未变、collab 仍 null、pull_requests 仍空。
	code, result = mcpCallTool(t, env, readToken, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	structured := mcpStructured(result)
	if structured["workflow_status"] != "" {
		t.Fatalf("被拒的 set_workflow_status 不应有副作用: %v", structured["workflow_status"])
	}
	collab, _ := structured["collab"].(map[string]interface{})
	if collab == nil || collab["consensus"] != nil || collab["summary"] != nil {
		t.Fatalf("被拒的 set_collab_document 不应有副作用: %v", structured["collab"])
	}
	prs, ok := structured["pull_requests"].([]interface{})
	if !ok || len(prs) != 0 {
		t.Fatalf("被拒的 attach/sync 不应落行: %v", structured["pull_requests"])
	}
	code, result = mcpCallTool(t, env, readToken, "fastship_list_comments", `{"issue_id":"`+issueID+`"}`)
	if total := mcpStructured(result)["total"]; total != float64(0) {
		t.Fatalf("被拒的 add_comment 不应落评论: %v", total)
	}
}

// 归属不泄露（INT-247）：同一个他人令牌分别打「真实他人 issue」
// 与「随机不存在的 UUID」，全部 10 个 issue 级工具两种情况文案相同（都是
// 「问题不存在」）、都 200+isError、无 scope 挑战、文案不回显 issue id——攻击者
// 无法用错误差异探测某个 UUID 是否存在。公开注册仅首个用户可用，所以目标
// issue 的归属者用 createRouterTestUser 直接入库（与 mcp_rest_test.go 同口径）。
func TestMCPIssueOwnershipNotLeaked(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-owner", "mcp-owner@example.com", "Password123")
	ownProjectID := mcpCreateProject(t, env, auth.Token, "owner-project")
	intruderToken := mcpAuthorizeToken(t, env, auth.Token, []string{ownProjectID}, true)

	// 他人的真实 issue：入库构造，不经 API。
	otherUser := createRouterTestUser(t, env.db, uuid.NewString(), "mcp-foreign-owner", "mcp-foreign-owner@example.com")
	foreignProjectID := createRouterTestProject(t, env.db, otherUser.ID).ID
	foreignIssueID := createRouterTestIssue(t, env.db, foreignProjectID).ID
	// 随机不存在的 UUID：格式合法但库里没有。
	missingID := uuid.NewString()

	calls := []struct{ name, args string }{
		{"fastship_get_issue", `{"issue_id":"%s"}`},
		{"fastship_list_comments", `{"issue_id":"%s"}`},
		{"fastship_set_workflow_status", `{"issue_id":"%s","workflow_status":"done"}`},
		{"fastship_set_collab_document", `{"issue_id":"%s","kind":"consensus","body":"x"}`},
		{"fastship_attach_pull_request", `{"issue_id":"%s","url":"https://github.com/octocat/Hello-World/pull/7"}`},
		{"fastship_sync_pull_requests", `{"issue_id":"%s"}`},
		{"fastship_update_issue", `{"issue_id":"%s","title":"x"}`},
		{"fastship_close_issue", `{"issue_id":"%s"}`},
		{"fastship_reopen_issue", `{"issue_id":"%s"}`},
		{"fastship_add_comment", `{"issue_id":"%s","body":"x"}`},
	}
	for _, targetID := range []string{foreignIssueID, missingID} {
		var firstText string
		for i, call := range calls {
			name, args := call.name, fmt.Sprintf(call.args, targetID)
			code, header, body := mcpCallToolRaw(t, env, intruderToken, name, args)
			if code != http.StatusOK {
				t.Fatalf("%s(%v) 应保持 SDK 语义（200 + isError），得到 %d %v", name, targetID, code, body)
			}
			res, _ := body["result"].(map[string]interface{})
			if isError, _ := res["isError"].(bool); !isError {
				t.Fatalf("%s(%v) 应被拒: %v", name, targetID, body)
			}
			text := toolErrorText(res)
			if text != "问题不存在" {
				t.Fatalf("%s(%v) 应报「问题不存在」而非泄露归属: %q", name, targetID, text)
			}
			if got := header.Get("WWW-Authenticate"); strings.Contains(got, "insufficient_scope") {
				t.Fatalf("%s(%v) 归属失败不应给 scope 挑战: %q", name, targetID, got)
			}
			if strings.Contains(text, targetID) {
				t.Fatalf("%s(%v) 错误文案不应回显 issue id: %q", name, targetID, text)
			}
			if i == 0 {
				firstText = text
			} else if text != firstText {
				t.Fatalf("各工具对 %v 应给同一文案: %q vs %q", targetID, firstText, text)
			}
		}
	}
}

// 反例（INT-247）：真正的 scope 不足不能和归属失败混为一谈——
// 同一用户的令牌只授权了项目 A，调自己另一个项目 B 的 issue 级工具（B 未
// 被 scope 覆盖），应给 403 + insufficient_scope 挑战，且挑战里含 B 的
// read scope。归属已通过（issue 属于自己），与「问题不存在」是两回事。
func TestMCPScopeShortfallStillChallenged(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-scope", "mcp-scope@example.com", "Password123")
	projectA := mcpCreateProject(t, env, auth.Token, "scope-project-a")
	projectB := mcpCreateProject(t, env, auth.Token, "scope-project-b")
	// 项目 B 的 issue 用另一支 scope 覆盖 B 的令牌建（在建的这支不影响
	// 后面被测令牌的 scope）。
	tokenB := mcpAuthorizeToken(t, env, auth.Token, []string{projectB}, true)
	issueB := mcpCreateToolIssue(t, env, tokenB, projectB, "B 项目 issue")

	// 被测令牌 scope 只覆盖 A：调 B 的 issue 是真正的 scope 不足。
	tokenA := mcpAuthorizeToken(t, env, auth.Token, []string{projectA}, true)
	code, header, body := mcpCallToolRaw(t, env, tokenA, "fastship_list_comments", `{"issue_id":"`+issueB+`"}`)
	if code != http.StatusForbidden {
		t.Fatalf("scope 外项目应 403，得到 %d %v", code, body)
	}
	if errCode, _ := body["error"].(string); errCode != "insufficient_scope" {
		t.Fatalf("403 响应体应为 insufficient_scope: %v", body)
	}
	// 挑战 scope 是令牌 scope 与所需 scope 的并集（按整串排序，顺序随
	// UUID 而定，不断言次序）：A 的 write（已有）+ B 的 read。
	challenge := header.Get("WWW-Authenticate")
	for _, want := range []string{
		`Bearer error="insufficient_scope"`,
		`scope="`,
		"project:" + projectA + ":write",
		"project:" + projectB + ":read",
	} {
		if !strings.Contains(challenge, want) {
			t.Fatalf("挑战头应含 %q，得到 %q", want, challenge)
		}
	}
}

// get_issue 附加数据读取失败的形状（INT-247）：故障注入（drop
// 协作区表）后响应没有 collab 键而非 {consensus:null,summary:null}，
// pull_requests 键仍在；恢复表后 collab 键回来且两端为 null——「键缺失 =
// 读取失败」与「键存在且为空 = 确实没有」两种响应形状可区分，Agent 不会
// 把暂时读不到误判成用户清空了协作区。
func TestMCPGetIssueOmitsKeysOnReadFailure(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-degrade", "mcp-degrade@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "degrade-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)
	issueID := mcpCreateToolIssue(t, env, token, projectID, "降级形状")

	// 基线：表健康时 collab 键存在、确实为空（两端 null）。
	_, result := mcpCallTool(t, env, token, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	collab, has := mcpStructured(result)["collab"].(map[string]interface{})
	if !has || collab["consensus"] != nil || collab["summary"] != nil {
		t.Fatalf("基线 collab 键应存在且两端 null: %v", mcpStructured(result)["collab"])
	}

	// 故障注入：drop 协作区表 → GetArea 读库失败 → collab 键整体缺省；
	// PR 表未受影响，pull_requests 仍为空数组。
	if err := env.db.Migrator().DropTable(&model.IssueCollabDocument{}); err != nil {
		t.Fatalf("drop collab 表: %v", err)
	}
	_, result = mcpCallTool(t, env, token, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	structured := mcpStructured(result)
	if _, has := structured["collab"]; has {
		t.Fatalf("collab 读取失败时响应不应带 collab 键: %v", structured["collab"])
	}
	prs, ok := structured["pull_requests"].([]interface{})
	if !ok || len(prs) != 0 {
		t.Fatalf("PR 表未受影响，pull_requests 仍应为空数组: %v", structured["pull_requests"])
	}

	// 恢复表后 collab 键回来：键存在且两端 null（确实没有），与上面的
	// 键缺失形状不同。
	if err := env.db.AutoMigrate(&model.IssueCollabDocument{}); err != nil {
		t.Fatalf("恢复 collab 表: %v", err)
	}
	_, result = mcpCallTool(t, env, token, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	collab, has = mcpStructured(result)["collab"].(map[string]interface{})
	if !has || collab["consensus"] != nil || collab["summary"] != nil {
		t.Fatalf("恢复表后 collab 键应存在且两端 null: %v", mcpStructured(result)["collab"])
	}
}

// attach_pull_request：无法识别的 URL 被拒；本地配置性失败（无集成）不落
// 关联行。GitHub 匿名客户端会触达真实上游，不在 router 测试里走那条路径
// ——「上游失败不落行」由 service 级测试以 newPRClient 替身覆盖。
func TestMCPAttachPullRequest(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-attach", "mcp-attach@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "attach-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)
	issueID := mcpCreateToolIssue(t, env, token, projectID, "关联 PR")

	// 无法识别的 URL 被拒。
	text := mcpToolError(t, env, token, "fastship_attach_pull_request",
		`{"issue_id":"`+issueID+`","url":"not-a-pr-url"}`)
	if !strings.Contains(text, "无法识别的 PR 链接") {
		t.Fatalf("无法识别的 URL 应按服务层文案拒绝: %q", text)
	}

	// 本地配置性失败：项目未配置代码仓库，Forgejo 链接在触达上游前就被拒，
	// 失败不落行。
	text = mcpToolError(t, env, token, "fastship_attach_pull_request",
		`{"issue_id":"`+issueID+`","url":"https://git.example.com/owner/repo/pulls/1"}`)
	if !strings.Contains(text, "未配置") {
		t.Fatalf("未配置集成的 Forgejo 链接应被本地拒绝: %q", text)
	}

	// 读回：pull_requests 仍为空数组。
	_, result := mcpCallTool(t, env, token, "fastship_get_issue", `{"issue_id":"`+issueID+`"}`)
	prs, ok := mcpStructured(result)["pull_requests"].([]interface{})
	if !ok || len(prs) != 0 {
		t.Fatalf("attach 失败后 pull_requests 仍应为空数组: %v", mcpStructured(result)["pull_requests"])
	}
}

// sync_pull_requests：无关联时原样返回 items: [] 与 failures: []，不报错。
func TestMCPSyncPullRequestsNoLinks(t *testing.T) {
	env := oauthEnv(t)
	auth := registerAndLoginRouterUser(t, env.router, "mcp-sync", "mcp-sync@example.com", "Password123")
	projectID := mcpCreateProject(t, env, auth.Token, "sync-project")
	token := mcpAuthorizeToken(t, env, auth.Token, []string{projectID}, true)
	issueID := mcpCreateToolIssue(t, env, token, projectID, "同步 PR")

	code, result := mcpCallTool(t, env, token, "fastship_sync_pull_requests", `{"issue_id":"`+issueID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("sync_pull_requests: %d %v", code, result)
	}
	if isError, _ := result["isError"].(bool); isError {
		t.Fatalf("无关联时 sync 不应失败: %v", result)
	}
	structured := mcpStructured(result)
	items, ok := structured["items"].([]interface{})
	if !ok || len(items) != 0 {
		t.Fatalf("items 应为空数组: %v", structured["items"])
	}
	failures, ok := structured["failures"].([]interface{})
	if !ok || len(failures) != 0 {
		t.Fatalf("failures 应为空数组: %v", structured["failures"])
	}
}
