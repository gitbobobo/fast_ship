package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
)

// MCP 工具层单测（INT-222）：scope 判定（read 可读、write 隐含 read、越权
// 拒绝）与工具入参构造校验。端到端见 router/mcp_rest_test.go。

func mcpTestScopes(projectID string, write bool) string {
	return BuildOAuthScopes([]string{projectID}, write)
}

// read scope：读工具通过、写工具拒绝；write scope：读写都通过（write 隐含 read）。
func TestMCPCheckScope(t *testing.T) {
	const pid = "0f7c3a10-1111-4222-8333-444455556666"

	readOnly := mcpTestScopes(pid, false)
	if err := mcpCheckScope(readOnly, pid, false); err != nil {
		t.Fatalf("read scope 应可读: %v", err)
	}
	if err := mcpCheckScope(readOnly, pid, true); err == nil {
		t.Fatalf("read scope 调写工具应被拒")
	}

	readWrite := mcpTestScopes(pid, true)
	if err := mcpCheckScope(readWrite, pid, false); err != nil {
		t.Fatalf("write scope 应隐含 read: %v", err)
	}
	if err := mcpCheckScope(readWrite, pid, true); err != nil {
		t.Fatalf("write scope 应可写: %v", err)
	}

	// 越权：scope 只覆盖其他项目。
	if err := mcpCheckScope(readWrite, "aaaa3a10-1111-4222-8333-444455556666", false); err == nil {
		t.Fatalf("scope 外项目应拒绝")
	}
	// 空 scope 一律拒绝。
	if err := mcpCheckScope("", pid, false); err == nil {
		t.Fatalf("空 scope 应拒绝读")
	}

	// 文案不含令牌前缀，不泄凭证形态。
	err := mcpCheckScope(readOnly, pid, true)
	if strings.Contains(err.Error(), "fsm_") || strings.Contains(err.Error(), "Bearer") {
		t.Fatalf("scope 错误文案不应含令牌形态: %v", err)
	}
}

// list 入参：page/page_size 缺省与夹取。
func TestMCPListParams(t *testing.T) {
	filters, page, pageSize := mcpListParams(mcpListIssuesIn{ProjectID: "p"})
	if page != 1 || pageSize != 20 {
		t.Fatalf("缺省分页应为 1/20: %d/%d", page, pageSize)
	}
	if filters.State != "" || filters.Query != "" || filters.Label != "" {
		t.Fatalf("缺省过滤器应为空: %+v", filters)
	}

	filters, page, pageSize = mcpListParams(mcpListIssuesIn{
		State: " open ", Query: "登录", Label: "bug", Page: -3, PageSize: 500,
	})
	if filters.State != "open" {
		t.Fatalf("state 应去空白: %q", filters.State)
	}
	if filters.Query != "登录" || filters.Label != "bug" {
		t.Fatalf("过滤器透传错误: %+v", filters)
	}
	if page != 1 || pageSize != 100 {
		t.Fatalf("越界分页应夹取: %d/%d", page, pageSize)
	}
}

// update 入参：全空拒绝；字段映射正确。
func TestMCPUpdateRequest(t *testing.T) {
	if _, err := mcpUpdateRequest(mcpUpdateIssueIn{IssueID: "i"}); err == nil {
		t.Fatalf("全空更新应拒绝")
	}

	req, err := mcpUpdateRequest(mcpUpdateIssueIn{IssueID: "i", Title: " 新标题 ", Body: "正文", Labels: []string{"a", "b"}})
	if err != nil {
		t.Fatalf("合法更新应通过: %v", err)
	}
	if req.Title == nil || *req.Title != "新标题" {
		t.Fatalf("title 应 trim: %v", req.Title)
	}
	if req.Body == nil || *req.Body != "正文" {
		t.Fatalf("body 映射错误: %v", req.Body)
	}
	if len(req.Labels) != 2 {
		t.Fatalf("labels 映射错误: %v", req.Labels)
	}
}

// close 入参：reason 只接受 completed/not_planned；reopen 固定 open。
func TestMCPCloseAndReopenRequest(t *testing.T) {
	if _, err := mcpCloseRequest(mcpCloseIssueIn{IssueID: "i", Reason: "wontfix"}); err == nil {
		t.Fatalf("非法 reason 应拒绝")
	}

	req, err := mcpCloseRequest(mcpCloseIssueIn{IssueID: "i", Reason: "not_planned"})
	if err != nil {
		t.Fatalf("not_planned 应通过: %v", err)
	}
	if req.State == nil || *req.State != "closed" {
		t.Fatalf("close 应置 closed: %v", req.State)
	}
	if req.StateReason == nil || *req.StateReason != "not_planned" {
		t.Fatalf("reason 映射错误: %v", req.StateReason)
	}

	req, err = mcpCloseRequest(mcpCloseIssueIn{IssueID: "i"})
	if err != nil {
		t.Fatalf("缺省关闭应通过: %v", err)
	}
	if req.StateReason == nil || *req.StateReason != "completed" {
		t.Fatalf("缺省关闭应设 completed: %v", req.StateReason)
	}

	reopen := mcpReopenRequest()
	if reopen.State == nil || *reopen.State != "open" {
		t.Fatalf("reopen 应置 open: %v", reopen.State)
	}
	if reopen.StateReason != nil {
		t.Fatalf("reopen 不应带 reason（清空语义）: %v", reopen.StateReason)
	}
}

// INT-247 接单闭环工具的入参归一化纯函数单测。

// list_comments 入参：page<1 → 1；page_size<1 → 50；page_size>100 → 100。
func TestMCPListCommentsParams(t *testing.T) {
	page, pageSize := mcpListCommentsParams(mcpListCommentsIn{IssueID: "i"})
	if page != 1 || pageSize != 50 {
		t.Fatalf("缺省分页应为 1/50: %d/%d", page, pageSize)
	}

	page, pageSize = mcpListCommentsParams(mcpListCommentsIn{IssueID: "i", Page: -2, PageSize: 500})
	if page != 1 || pageSize != 100 {
		t.Fatalf("越界分页应夹取: %d/%d", page, pageSize)
	}

	page, pageSize = mcpListCommentsParams(mcpListCommentsIn{IssueID: "i", Page: 3, PageSize: 25})
	if page != 3 || pageSize != 25 {
		t.Fatalf("合法分页应透传: %d/%d", page, pageSize)
	}
}

// set_workflow_status 入参：仅接受 todo/in_progress/done，其余（含空串、带
// 空白的合法值 trim 后通过）按 ErrInvalidParams 文案处理。
func TestMCPWorkflowStatusParams(t *testing.T) {
	for _, ok := range []string{"todo", "in_progress", "done", " done "} {
		got, err := mcpWorkflowStatusParams(mcpSetWorkflowStatusIn{IssueID: "i", WorkflowStatus: ok})
		if err != nil {
			t.Fatalf("合法值 %q 应通过: %v", ok, err)
		}
		if string(got) != strings.TrimSpace(ok) {
			t.Fatalf("合法值应 trim: %q", got)
		}
	}
	for _, bad := range []string{"", " ", "donee", "open"} {
		_, err := mcpWorkflowStatusParams(mcpSetWorkflowStatusIn{IssueID: "i", WorkflowStatus: bad})
		if err == nil || err.Error() != errs.ErrInvalidParams.Message {
			t.Fatalf("非法值 %q 应按 ErrInvalidParams 文案拒绝: %v", bad, err)
		}
	}
}

// set_collab_document 入参：kind 仅接受 consensus/summary；body 校验留给服务层。
func TestMCPCollabKindParams(t *testing.T) {
	for _, ok := range []string{"consensus", "summary", " summary "} {
		got, err := mcpCollabKindParams(mcpSetCollabDocumentIn{IssueID: "i", Kind: ok})
		if err != nil {
			t.Fatalf("合法 kind %q 应通过: %v", ok, err)
		}
		if string(got) != strings.TrimSpace(ok) {
			t.Fatalf("kind 应 trim: %q", got)
		}
	}
	for _, bad := range []string{"", "notes", "Consensus"} {
		_, err := mcpCollabKindParams(mcpSetCollabDocumentIn{IssueID: "i", Kind: bad})
		if err == nil || err.Error() != errs.ErrInvalidParams.Message {
			t.Fatalf("非法 kind %q 应按 ErrInvalidParams 文案拒绝: %v", bad, err)
		}
	}
}

// ---- INT-247 第二阶段：新增工具的入参归一化纯函数单测 ----

// list_screenshot_annotations 入参：维度过滤与 REST query 同口径
// （逗号多值、__none__ 未标注桶、非法值按 ErrInvalidParams 文案拒绝），
// status/outdated/issue_id/screen_id 直接透传。
func TestMCPScreenshotAnnotationFilters(t *testing.T) {
	filters, err := mcpScreenshotAnnotationFilters(mcpListScreenshotAnnotationsIn{
		ProjectID: "p", Status: " open ", Platform: "iOS, android ,__NONE__", Locale: " en-us ", Theme: "light,dark",
	})
	if err != nil {
		t.Fatalf("合法入参应通过: %v", err)
	}
	if filters.Status != "open" {
		t.Fatalf("status 应 trim: %q", filters.Status)
	}
	// platform：值小写 + 未标注桶；locale：BCP 47 大小写规范化
	if len(filters.Platforms) != 2 || filters.Platforms[0] != "ios" || filters.Platforms[1] != "android" || !filters.IncludeNoPlat {
		t.Fatalf("platform 过滤解析错误: %v none=%v", filters.Platforms, filters.IncludeNoPlat)
	}
	if len(filters.Locales) != 1 || filters.Locales[0] != "en-US" {
		t.Fatalf("locale 过滤解析错误: %v", filters.Locales)
	}
	if len(filters.Themes) != 2 || filters.IncludeNoTheme {
		t.Fatalf("theme 过滤解析错误: %v none=%v", filters.Themes, filters.IncludeNoTheme)
	}

	// 缺省：全部为空、无未标注桶。
	filters, err = mcpScreenshotAnnotationFilters(mcpListScreenshotAnnotationsIn{ProjectID: "p"})
	if err != nil {
		t.Fatalf("缺省入参应通过: %v", err)
	}
	if filters.Platforms != nil || filters.IncludeNoPlat || filters.Locales != nil || filters.IncludeNoLocale || filters.Themes != nil || filters.IncludeNoTheme {
		t.Fatalf("缺省过滤应为空: %+v", filters)
	}

	// 非法维度值：按 ErrInvalidParams 拒绝（与 REST query 同口径，错误是带码的
	// AppError，与既有 filter 解析同一实例）。
	if _, err = mcpScreenshotAnnotationFilters(mcpListScreenshotAnnotationsIn{ProjectID: "p", Theme: "Light"}); !errors.Is(err, errs.ErrInvalidParams) {
		t.Fatalf("非法 theme 应拒绝: %v", err)
	}
	if _, err = mcpScreenshotAnnotationFilters(mcpListScreenshotAnnotationsIn{ProjectID: "p", Locale: "en-a"}); !errors.Is(err, errs.ErrInvalidParams) {
		t.Fatalf("非法 locale 应拒绝: %v", err)
	}
}

// get_annotation_image 入参：variant 缺省 crop；仅接受 crop/full。
func TestMCPAnnotationVariant(t *testing.T) {
	for raw, want := range map[string]string{"": "crop", " ": "crop", "crop": "crop", " full ": "full"} {
		got, err := mcpAnnotationVariant(raw)
		if err != nil || got != want {
			t.Fatalf("variant %q 应为 %s: %q %v", raw, want, got, err)
		}
	}
	for _, bad := range []string{"thumb", "CROP"} {
		if _, err := mcpAnnotationVariant(bad); err == nil || err.Error() != errs.ErrInvalidParams.Message {
			t.Fatalf("非法 variant %q 应按 ErrInvalidParams 文案拒绝: %v", bad, err)
		}
	}
}

// replace_checklist 入参：id trim 后空串不透传（服务层生成新 id）、非空透传；
// is_completed 缺省 nil（服务层按 false 处理）、显式值透传。
func TestMCPChecklistItems(t *testing.T) {
	completed := true
	items := mcpChecklistItems([]mcpChecklistItemIn{
		{Title: "保留旧条目", ID: " old-id ", IsCompleted: &completed},
		{Title: "新建条目"},
		{Title: "  "},
	})
	if len(items) != 3 {
		t.Fatalf("条目数应透传: %d", len(items))
	}
	if items[0].Id == nil || *items[0].Id != "old-id" {
		t.Fatalf("非空 id 应 trim 透传: %v", items[0].Id)
	}
	if items[0].IsCompleted == nil || !*items[0].IsCompleted {
		t.Fatalf("is_completed 应透传: %v", items[0].IsCompleted)
	}
	if items[1].Id != nil || items[1].IsCompleted != nil {
		t.Fatalf("缺省 id/is_completed 应为 nil: %+v", items[1])
	}
	if items[2].Title != "  " {
		t.Fatalf("title 由服务层校验，工具层不重复 trim: %q", items[2].Title)
	}
}

// set_recommendation 入参：priority 与 REST 同口径，只接受 model 枚举的小写
// 值（trim 后匹配，空串=缺省 medium），非法值按 ErrInvalidParams 文案拒绝；
// reason/dependencies 原样透传。
func TestMCPRecommendationParams(t *testing.T) {
	upsert, err := mcpRecommendationParams(mcpSetRecommendationIn{
		IssueID: "i", Reason: "先修登录", Priority: " high ", Dependencies: []string{"d1", " d1 ", "d2"},
	})
	if err != nil {
		t.Fatalf("合法 priority 应通过: %v", err)
	}
	if upsert.Priority == nil || *upsert.Priority != "high" {
		t.Fatalf("priority 应 trim 透传: %v", upsert.Priority)
	}
	if len(upsert.Dependencies) != 3 {
		t.Fatalf("dependencies 应原样透传（去重归一在服务层）: %v", upsert.Dependencies)
	}

	upsert, err = mcpRecommendationParams(mcpSetRecommendationIn{IssueID: "i", Reason: "r"})
	if err != nil || upsert.Priority != nil {
		t.Fatalf("缺省 priority 应为 nil（服务层落 medium）: %v %v", upsert.Priority, err)
	}

	_, err = mcpRecommendationParams(mcpSetRecommendationIn{IssueID: "i", Reason: "r", Priority: "urgent"})
	// 40001 文案：错误码与具体原因都在文案里，Agent 能直接修正入参。
	if err == nil || !strings.Contains(err.Error(), "40001") || !strings.Contains(err.Error(), "priority 仅接受 high / medium / low") {
		t.Fatalf("非法 priority 应按 40001 文案拒绝: %v", err)
	}
	if _, err = mcpRecommendationParams(mcpSetRecommendationIn{IssueID: "i", Reason: "r", Priority: "HIGH"}); err == nil {
		t.Fatalf("大写 priority 应拒绝（与 REST 同口径）: %v", err)
	}
}

// 上传类工具入参：先做 O(n) 语法预校验再交流式解码器；非法 base64 与空内容按
// ErrInvalidParams 文案拒绝（不落到服务层的「服务器内部错误」），合法内容可
// 逐段读出——工具层不把整份内容读进内存。
func TestMCPBase64Content(t *testing.T) {
	reader, err := mcpBase64Content("aGVsbG8=")
	if err != nil {
		t.Fatalf("合法 base64 应通过: %v", err)
	}
	decoded, readErr := io.ReadAll(reader)
	if readErr != nil || string(decoded) != "hello" {
		t.Fatalf("解码内容错误: %q %v", decoded, readErr)
	}

	// 大内容也不整体读进内存：Reader 仍是流式的（这里只验证能完整读完）。
	large := bytes.Repeat([]byte("fast-ship"), 4096)
	encoded := base64.StdEncoding.EncodeToString(large)
	stream, err := mcpBase64Content(encoded)
	if err != nil {
		t.Fatalf("大内容合法 base64 应通过: %v", err)
	}
	roundTrip, readErr := io.ReadAll(stream)
	if readErr != nil || !bytes.Equal(roundTrip, large) {
		t.Fatalf("大内容解码应逐字节一致: %d %v", len(roundTrip), readErr)
	}

	// 拒绝名单：非字母表、长度不是 4 的倍数、padding 位置不对、padding 后还有数据。
	for _, bad := range []string{
		"not-base64!!", // 字母表外字符
		"aGVsbG8",      // 长度不是 4 的倍数
		"",             // 空
		"aG=sbG8=",     // padding 后还有数据字符
		"aGVsbG8==",    // 长度不是 4 的倍数
		"aGVsbG8=\n",   // 尾部换行不属于字母表
		"aGVsbG8===",   // padding 超过两个
	} {
		if _, err = mcpBase64Content(bad); err == nil || err.Error() != errs.ErrInvalidParams.Message {
			t.Fatalf("非法 base64 %q 应按 ErrInvalidParams 文案拒绝: %v", bad, err)
		}
	}
}

// INT-247 审查：非 UTF-8 的文本附件不能当字符串直接写出——json.Marshal 会把
// 非法字节替换成 U+FFFD，客户端只看到乱码。GBK「你好，世界」正好是 Go 嗅探成
// text/plain; charset=utf-8 的反例。
func TestMCPAttachmentToolResultNonUTF8Text(t *testing.T) {
	gbk := []byte{0xC4, 0xE3, 0xBA, 0xC3, 0xA3, 0xAC, 0xCA, 0xC0, 0xBD, 0xE7}
	result := mcpAttachmentToolResult("issue-1", "gbk.log", gbk)
	if len(result.Content) != 2 {
		t.Fatalf("应返回两块内容: %d", len(result.Content))
	}
	header, _ := result.Content[0].(*mcpsdk.TextContent)
	var meta map[string]any
	if err := json.Unmarshal([]byte(header.Text), &meta); err != nil {
		t.Fatalf("文件头应是 JSON: %v", err)
	}
	if meta["encoding"] != "base64" {
		t.Fatalf("非 UTF-8 文本应退回 base64，得到 %v", meta["encoding"])
	}
	if note, _ := meta["encoding_note"].(string); note == "" {
		t.Fatal("退回 base64 时要说明原因，否则 agent 会把 base64 当原文读")
	}
	body, _ := result.Content[1].(*mcpsdk.TextContent)
	decoded, err := base64.StdEncoding.DecodeString(body.Text)
	if err != nil || !bytes.Equal(decoded, gbk) {
		t.Fatalf("base64 应能还原原始字节: %v", err)
	}

	// 合法 UTF-8 文本仍走原文分支。
	utf8Text := []byte("hello 世界")
	result = mcpAttachmentToolResult("issue-1", "ok.log", utf8Text)
	header, _ = result.Content[0].(*mcpsdk.TextContent)
	if err := json.Unmarshal([]byte(header.Text), &meta); err != nil {
		t.Fatalf("文件头应是 JSON: %v", err)
	}
	if meta["encoding"] != "text" {
		t.Fatalf("合法 UTF-8 应给原文，得到 %v", meta["encoding"])
	}
	if body, _ := result.Content[1].(*mcpsdk.TextContent); body.Text != string(utf8Text) {
		t.Fatalf("原文应逐字返回，得到 %q", body.Text)
	}
}

// INT-247 第二阶段：裁剪图与原图共用同一条字节闸。crop 变体此前没有上限，
// 标注框占满整图时会把整张 PNG 塞进单个 JSON-RPC 体；这里锁住「超限走调用方
// 给的文案、读取失败仍按内部错误、未超限原样返回」。
func TestMCPReadCappedBytes(t *testing.T) {
	// 上限之内原样返回。
	small := bytes.Repeat([]byte("a"), 1024)
	data, err := mcpReadCappedBytes(bytes.NewReader(small))
	if err != nil || !bytes.Equal(data, small) {
		t.Fatalf("未超限应原样返回: %d %v", len(data), err)
	}

	// 恰好等于上限仍放行（边界是 >，不是 >=）。
	exact := bytes.Repeat([]byte("a"), mcpMaxImageBytes)
	if data, err = mcpReadCappedBytes(bytes.NewReader(exact)); err != nil || len(data) != mcpMaxImageBytes {
		t.Fatalf("等于上限应放行: %d %v", len(data), err)
	}

	// 超一个字节即拒绝，并用调用方文案（crop 与 full 的引导不同）。
	if _, err = mcpReadCappedBytes(bytes.NewReader(bytes.Repeat([]byte("a"), mcpMaxImageBytes+1))); !errors.Is(err, errMCPSourceTooLarge) {
		t.Fatalf("超限应返回 errMCPSourceTooLarge: %v", err)
	}
	if got := mcpImageSizeError(errMCPSourceTooLarge, mcpErrCropTooLarge); !errors.Is(got, mcpErrCropTooLarge) {
		t.Fatalf("crop 超限应用裁剪文案: %v", got)
	}
	if got := mcpImageSizeError(errMCPSourceTooLarge, mcpErrImageTooLarge); !errors.Is(got, mcpErrImageTooLarge) {
		t.Fatalf("full 超限应用原图文案: %v", got)
	}
	// 读取失败不是超限，按内部错误对外（不透露存储细节）。
	if got := mcpImageSizeError(errors.New("io boom"), mcpErrImageTooLarge); got.Error() != "服务器内部错误" {
		t.Fatalf("读取失败应归一成内部错误: %v", got)
	}
}

// INT-247 第二阶段：新增授权解析函数的服务级测试。四个解析器都走「只查行、
// 不读文件/不解码」的前置；归属外资源与不存在资源给同一文案，不泄露存在性。
func TestMCPAccessResolvers(t *testing.T) {
	svc := setupTestServices(t)
	user := createTestUser(t, svc.db, "resolver-owner")
	foreign := createTestUser(t, svc.db, "resolver-foreign")
	project := createTestProject(t, svc.db, user.ID)

	result := uploadImageScreenshot(t, svc, project.ID, user.ID, "login", "shot.png", makeTestPNG(t, 20, 10))
	screenID := result.Screen.Id
	annotation := createTestAnnotation(t, svc, screenID, user.ID, validAnnotationRequest())

	issue := createTestIssue(t, svc.db, project.ID, func(i *model.Issue) {
		i.Source = model.IssueSourceInternal
	})
	attachment, err := svc.attachmentService.Upload(issue.ID, user.ID, "a.txt", bytes.NewReader([]byte("x")), user.Username)
	if err != nil {
		t.Fatalf("upload attachment: %v", err)
	}

	ctx := context.Background()
	const missingID = "00000000-0000-4000-8000-00000000beef"

	// 标注归属：返回项目与所属截图；不存在/越权统一 ErrScreenshotAnnotationNotFound。
	gotProject, gotScreen, err := svc.annotationService.ResolveAnnotationProjectAccess(ctx, annotation.Id, user.ID)
	if err != nil || gotProject != project.ID || gotScreen != screenID {
		t.Fatalf("标注归属解析错误: %q %q %v", gotProject, gotScreen, err)
	}
	if _, _, err = svc.annotationService.ResolveAnnotationProjectAccess(ctx, annotation.Id, foreign.ID); !errors.Is(err, errs.ErrScreenshotAnnotationNotFound) {
		t.Fatalf("越权标注应统一按不存在: %v", err)
	}
	if _, _, err = svc.annotationService.ResolveAnnotationProjectAccess(ctx, missingID, user.ID); !errors.Is(err, errs.ErrScreenshotAnnotationNotFound) {
		t.Fatalf("缺失标注应统一按不存在: %v", err)
	}

	// 截图归属：不存在/越权统一 ErrScreenshotScreenNotFound。
	gotProject, err = svc.screenshotService.ResolveScreenProjectAccess(ctx, screenID, user.ID)
	if err != nil || gotProject != project.ID {
		t.Fatalf("截图归属解析错误: %q %v", gotProject, err)
	}
	if _, err = svc.screenshotService.ResolveScreenProjectAccess(ctx, screenID, foreign.ID); !errors.Is(err, errs.ErrScreenshotScreenNotFound) {
		t.Fatalf("越权截图应统一按不存在: %v", err)
	}
	if _, err = svc.screenshotService.ResolveScreenProjectAccess(ctx, missingID, user.ID); !errors.Is(err, errs.ErrScreenshotScreenNotFound) {
		t.Fatalf("缺失截图应统一按不存在: %v", err)
	}

	// 附件归属：返回项目与 issue；不存在/越权统一 ErrIssueAttachmentNotFound。
	gotProject, gotIssue, err := svc.attachmentService.ResolveAttachmentProjectAccess(ctx, attachment.Id, user.ID)
	if err != nil || gotProject != project.ID || gotIssue != issue.ID {
		t.Fatalf("附件归属解析错误: %q %q %v", gotProject, gotIssue, err)
	}
	if _, _, err = svc.attachmentService.ResolveAttachmentProjectAccess(ctx, attachment.Id, foreign.ID); !errors.Is(err, errs.ErrIssueAttachmentNotFound) {
		t.Fatalf("越权附件应统一按不存在: %v", err)
	}
	if _, _, err = svc.attachmentService.ResolveAttachmentProjectAccess(ctx, missingID, user.ID); !errors.Is(err, errs.ErrIssueAttachmentNotFound) {
		t.Fatalf("缺失附件应统一按不存在: %v", err)
	}

	// list_projects 的候选集：该用户自己的项目。
	projects, err := svc.issueService.ListUserProjects(ctx, user.ID)
	if err != nil || len(projects) != 1 || projects[0].ID != project.ID {
		t.Fatalf("ListUserProjects 错误: %v %v", projects, err)
	}
}
