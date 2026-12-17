package service

import (
	"context"
	"errors"
	"strings"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
)

// MCP 服务（INT-222）：/mcp Streamable HTTP 端点的工具层。每个已鉴权请求
// 构造独立的 mcpsdk.Server（工具闭包绑定该请求的用户与 scope），由
// mcpsdk.NewStreamableHTTPHandler 的 per-request factory 调用；Bearer 鉴权
// 挑战在 middleware.RequireMCPToken 完成。
//
// 工具全部以授权用户身份走 IssueService（与 JWT 同一条链，含归属校验），
// 不登记进机器人动作注册表、不接入机器人工具循环。
// 工具命名用 fastship_ 前缀：工具名字符集（字母/数字/_-.）允许下划线，
// 与模块语义 fastship 保持同源可读。

const (
	// MCPServerName MCP server 实现名（initialize 响应的 serverInfo.name）。
	MCPServerName = "fast-ship"
	// mcpServerVersion serverInfo.version；站内无全局版本常量，此处独立维护。
	mcpServerVersion = "1.0.0"

	// mcpToolPrefix 第一期工具命名前缀。
	mcpToolPrefix = "fastship_"
)

// ---- scope 强制 ----

// mcpCheckScope 工具层 scope 判定：读工具要求 read（write 隐含 read），
// 写工具要求 write。项目从工具入参或 issue 归属解析。
//
// 返回的类型化错误（*MCPInsufficientScopeError）由 requireScope 补上挑战
// scope 并按请求记录；普通工具失败仍走各自分支。
func mcpCheckScope(scopes, projectID string, write bool) error {
	if write {
		if !ScopeHasWrite(scopes, projectID) {
			return &MCPInsufficientScopeError{RequiredScope: mcpRequiredScope(projectID, true)}
		}
		return nil
	}
	if !ScopeHasRead(scopes, projectID) {
		return &MCPInsufficientScopeError{RequiredScope: mcpRequiredScope(projectID, false)}
	}
	return nil
}

// mcpServiceError 把 IssueService 的 AppError 归类成工具层文案；内部错误
// 不外泄细节。
func mcpServiceError(err error) error {
	var appErr *errs.AppError
	if errors.As(err, &appErr) {
		if appErr.Code == errs.ErrInternal.Code {
			return errors.New("服务器内部错误")
		}
		return errors.New(appErr.Message)
	}
	return errors.New("服务器内部错误")
}

// mcpPendingApprovalPayload 是 GitHub 来源 Issue 的 add_comment 返回体：只有
// 待审信息，没有任何评论 ID——不存在的 id 字段是「未发」的硬信号（INT-252）。
func mcpPendingApprovalPayload(draft *CommentDraftResponse, reviewURL string) map[string]any {
	return map[string]any{
		"status":      "pending_approval",
		"published":   false,
		"draft_id":    draft.Id,
		"issue_id":    draft.IssueId,
		"review_url":  reviewURL,
		"expires_at":  draft.ExpiresAt,
		"actor_login": draft.ActorLogin,
	}
}

// mcpIssueToolError 把 issue 级工具的失败归一：归属已由 ResolveIssueProjectAccess
// 校验过，之后的「项目不存在」只可能来自数据被并发删除/转移，对外与「问题
// 不存在」同一文案，不给存在性探测留残余窗口（INT-247）。
func mcpIssueToolError(err error) error {
	var appErr *errs.AppError
	if errors.As(err, &appErr) && appErr.Code == errs.ErrProjectNotFound.Code {
		return errors.New(errs.ErrIssueNotFound.Message)
	}
	return mcpServiceError(err)
}

// ---- 请求 context 携带的令牌信息 ----

type mcpAuthKey struct{}

// ContextWithMCPAuth 把校验通过的 access token 信息注入 context
// （middleware.RequireMCPToken 调用）。
func ContextWithMCPAuth(ctx context.Context, info *OAuthAccessTokenInfo) context.Context {
	return context.WithValue(ctx, mcpAuthKey{}, info)
}

// MCPAuthFromContext 取出当前请求的令牌信息；未鉴权返回 nil。
func MCPAuthFromContext(ctx context.Context) *OAuthAccessTokenInfo {
	info, _ := ctx.Value(mcpAuthKey{}).(*OAuthAccessTokenInfo)
	return info
}

// ---- 工具入参 ----

type mcpListIssuesIn struct {
	ProjectID string `json:"project_id" jsonschema:"项目 ID（UUID），必填"`
	// State open / closed；空串表示全部（与 /api/projects/:id/issues 的 state 过滤同语义）。
	State    string `json:"state,omitempty" jsonschema:"按状态过滤：open 或 closed，缺省为全部"`
	Query    string `json:"q,omitempty" jsonschema:"关键词搜索标题与正文"`
	Label    string `json:"label,omitempty" jsonschema:"按标签名过滤"`
	Page     int    `json:"page,omitempty" jsonschema:"页码，从 1 开始，缺省 1"`
	PageSize int    `json:"page_size,omitempty" jsonschema:"每页条数（1-100），缺省 20"`
}

type mcpGetIssueIn struct {
	IssueID string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
}

type mcpCreateIssueIn struct {
	ProjectID      string `json:"project_id" jsonschema:"项目 ID（UUID），必填"`
	Title          string `json:"title" jsonschema:"Issue 标题，trim 后须非空"`
	Body           string `json:"body,omitempty" jsonschema:"Issue 正文（Markdown），可选"`
	WorkflowStatus string `json:"workflow_status,omitempty" jsonschema:"工作流状态：todo / in_progress / done，可选"`
}

type mcpUpdateIssueIn struct {
	IssueID string   `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	Title   string   `json:"title,omitempty" jsonschema:"新标题；缺省不修改"`
	Body    string   `json:"body,omitempty" jsonschema:"新正文（Markdown），整体替换；缺省不修改"`
	Labels  []string `json:"labels,omitempty" jsonschema:"标签名数组，整体替换；缺省不修改"`
}

type mcpCloseIssueIn struct {
	IssueID string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	// Reason completed / not_planned；缺省按 completed 关闭。
	Reason string `json:"reason,omitempty" jsonschema:"关闭原因：completed 或 not_planned，缺省 completed"`
}

type mcpReopenIssueIn struct {
	IssueID string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
}

type mcpAddCommentIn struct {
	IssueID string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	Body    string `json:"body" jsonschema:"评论正文（Markdown），trim 后须非空"`
}

// 接单闭环工具（INT-247）：一律以 issue_id UUID 定位，不接受调用者指定
// 项目/作者/令牌；身份取本请求 OAuth 用户。
type mcpListCommentsIn struct {
	IssueID  string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	Page     int    `json:"page,omitempty" jsonschema:"页码，从 1 开始，缺省 1"`
	PageSize int    `json:"page_size,omitempty" jsonschema:"每页条数（1-100），缺省 50"`
}

type mcpSetWorkflowStatusIn struct {
	IssueID        string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	WorkflowStatus string `json:"workflow_status" jsonschema:"工作流状态：todo / in_progress / done"`
}

type mcpSetCollabDocumentIn struct {
	IssueID string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	Kind    string `json:"kind" jsonschema:"文档种类：consensus（共识）或 summary（总结）"`
	Body    string `json:"body" jsonschema:"文档正文（Markdown），trim 后须非空"`
}

type mcpAttachPullRequestIn struct {
	IssueID string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	Url     string `json:"url" jsonschema:"PR 链接：https://github.com/<owner>/<repo>/pull/<n> 或 http(s)://<host>/<owner>/<repo>/pulls/<n>"`
}

type mcpSyncPullRequestsIn struct {
	IssueID string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
}

// ---- 纯参数构造（单测覆盖点） ----

// mcpListParams 归一化 list 入参：page/page_size 夹取到合法区间。
func mcpListParams(in mcpListIssuesIn) (IssueListFilters, int, int) {
	state := strings.TrimSpace(in.State)
	filters := IssueListFilters{
		State: state,
		Query: in.Query,
		Label: in.Label,
	}
	page := in.Page
	if page < 1 {
		page = 1
	}
	pageSize := in.PageSize
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return filters, page, pageSize
}

// mcpUpdateRequest 从入参构造 issue 更新请求；全空（没有任何要改的字段）
// 返回错误。
func mcpUpdateRequest(in mcpUpdateIssueIn) (UpdateInternalIssueRequest, error) {
	req := UpdateInternalIssueRequest{}
	changed := false
	if title := strings.TrimSpace(in.Title); title != "" {
		req.Title = &title
		changed = true
	}
	if in.Body != "" {
		body := in.Body
		req.Body = &body
		changed = true
	}
	if len(in.Labels) > 0 {
		req.Labels = in.Labels
		changed = true
	}
	if !changed {
		return req, errors.New("未提供任何要修改的字段（title / body / labels 至少一项）")
	}
	return req, nil
}

// mcpCloseRequest 关闭请求：state=closed，reason 仅接受 completed/not_planned，缺省 completed。
func mcpCloseRequest(in mcpCloseIssueIn) (UpdateInternalIssueRequest, error) {
	state := model.IssueStateClosed
	req := UpdateInternalIssueRequest{State: &state}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "completed"
	}
	if reason != "completed" && reason != "not_planned" {
		return req, errors.New("reason 仅接受 completed 或 not_planned")
	}
	value := reason
	req.StateReason = (*api.UpdateIssueRequestStateReason)(&value)
	return req, nil
}

// mcpReopenRequest 重开请求：state=open（reason 置空即清空 state_reason）。
func mcpReopenRequest() UpdateInternalIssueRequest {
	state := model.IssueStateOpen
	return UpdateInternalIssueRequest{State: &state}
}

// mcpListCommentsParams 归一化 list_comments 入参（INT-247）：page<1 → 1；
// page_size<1 → 50；page_size>100 → 100（与 REST 评论列表同区间）。
func mcpListCommentsParams(in mcpListCommentsIn) (int, int) {
	page := in.Page
	if page < 1 {
		page = 1
	}
	pageSize := in.PageSize
	if pageSize < 1 {
		pageSize = 50
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return page, pageSize
}

// mcpWorkflowStatusParams 校验 set_workflow_status 的状态值（INT-247）：仅
// 接受 todo/in_progress/done（含空串在内的其余值按 ErrInvalidParams 文案
// 拒绝，不进服务层，避免无谓的查库与 scope 判定）。
func mcpWorkflowStatusParams(in mcpSetWorkflowStatusIn) (model.IssueWorkflowStatus, error) {
	status := model.IssueWorkflowStatus(strings.TrimSpace(in.WorkflowStatus))
	switch status {
	case model.IssueWorkflowStatusTodo, model.IssueWorkflowStatusInProgress, model.IssueWorkflowStatusDone:
		return status, nil
	default:
		return "", errors.New(errs.ErrInvalidParams.Message)
	}
}

// mcpCollabKindParams 校验 set_collab_document 的文档种类（INT-247）：仅
// 接受 consensus/summary（model.CollabDocumentKind 的 Valid），同上不进
// 服务层。正文非空与长度约束由协作区服务层判定，这里不重复实现。
func mcpCollabKindParams(in mcpSetCollabDocumentIn) (model.CollabDocumentKind, error) {
	kind := model.CollabDocumentKind(strings.TrimSpace(in.Kind))
	if !kind.Valid() {
		return "", errors.New(errs.ErrInvalidParams.Message)
	}
	return kind, nil
}

// ---- 投影 ----

// slimIssue 工具响应的精简投影：不携带 body_html、标注、PR 列表等 Web 专有
// 大字段。标签取 internal meta（内建）或 github meta（镜像）两处来源。
func slimIssue(resp *IssueResponse) map[string]any {
	if resp == nil {
		return nil
	}
	labels := []string{}
	if resp.InternalMeta != nil {
		for _, l := range resp.InternalMeta.Labels {
			labels = append(labels, l.Name)
		}
	}
	if resp.Github != nil {
		for _, l := range resp.Github.Labels {
			labels = append(labels, l.Name)
		}
	}
	workflowStatus := ""
	if resp.InternalMeta != nil {
		workflowStatus = string(resp.InternalMeta.WorkflowStatus)
	}
	return map[string]any{
		"id":              resp.Id,
		"reference":       resp.Reference,
		"project_id":      resp.ProjectId,
		"title":           resp.Title,
		"state":           resp.State,
		"state_reason":    resp.StateReason,
		"source":          resp.Source,
		"author":          resp.Author.Login,
		"labels":          labels,
		"workflow_status": workflowStatus,
		"body":            resp.Body,
		"created_at":      resp.CreatedAt,
		"updated_at":      resp.UpdatedAt,
		"closed_at":       resp.ClosedAt,
	}
}

func slimIssues(items []IssueResponse) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for i := range items {
		out = append(out, slimIssue(&items[i]))
	}
	return out
}

// mcpIssueDetail get_issue 专有的详情投影（INT-247）：在 slimIssue 键上不变
// 地增补 collab 与 pull_requests 两键；list_issues 继续用 slimIssue 保持精简。
// 附加数据读取失败时（调用方已记 warn）以 nil 传入，对应键整体缺省——
// 「键缺失 = 读取失败」与「键存在且为空 = 确实没有」可区分；成功路径形状
// 不变：collab 无文档时两端为 null，PR 无关联时为空数组（不能是 null）。
func mcpIssueDetail(resp *IssueResponse, collab *IssueCollabAreaResponse, pullRequests []IssuePullRequestResponse) map[string]any {
	detail := slimIssue(resp)
	if collab != nil {
		detail["collab"] = collab
	}
	if pullRequests != nil {
		detail["pull_requests"] = pullRequests
	}
	// 第二阶段新增两键（INT-247）：checklist 与 attachments 键恒存在——无内容
	// 为空数组，Agent 不会把「键缺失」误读成读取失败；list_issues 继续用
	// slimIssue 保持精简，不带这两键。
	checklist := make([]map[string]any, 0, len(mcpIssueChecklist(resp)))
	for _, item := range mcpIssueChecklist(resp) {
		checklist = append(checklist, map[string]any{
			"id":           item.Id,
			"title":        item.Title,
			"is_completed": item.IsCompleted,
		})
	}
	detail["checklist"] = checklist
	attachments := make([]map[string]any, 0, len(resp.Attachments))
	for _, attachment := range resp.Attachments {
		attachments = append(attachments, map[string]any{
			"id":           attachment.Id,
			"file_name":    attachment.FileName,
			"file_size":    attachment.FileSize,
			"mime_type":    attachment.MimeType,
			"download_url": attachment.DownloadUrl,
			"uploader":     attachment.Uploader,
			"created_at":   attachment.CreatedAt,
		})
	}
	detail["attachments"] = attachments
	return detail
}

// mcpIssueChecklist 取 issue 详情响应里的 checklist 条目；无 meta 或无清单时返回 nil。
func mcpIssueChecklist(resp *IssueResponse) []IssueChecklistItemResponse {
	if resp == nil || resp.InternalMeta == nil {
		return nil
	}
	return resp.InternalMeta.Checklist
}

// ---- MCPService ----

// MCPService /mcp 端点的工具宿主：按请求构造绑定用户 scope 的 mcpsdk.Server。
type MCPService struct {
	issues *IssueService
	// collab 协作区服务（INT-247）：get_issue 详情投影与 set_collab_document
	// 写入复用同一条服务链（非空/长度约束、访问校验都在服务层）。
	collab *IssueCollabService
	// 第二阶段工具（INT-247）：截图库、标注、附件与推荐，工具层仍是这些
	// 服务的薄适配器；授权前置用各自的 Resolve*ProjectAccess。
	screenshots     *ScreenshotService
	annotations     *ScreenshotAnnotationService
	attachments     *IssueAttachmentService
	recommendations *IssueRecommendationService
}

// NewMCPService 构造 MCPService；工具全部以授权用户身份走 IssueService /
// IssueCollabService / 截图库·标注·附件·推荐服务（与 JWT 同一条链，含归属校验）。
func NewMCPService(issues *IssueService, collab *IssueCollabService, screenshots *ScreenshotService, annotations *ScreenshotAnnotationService, attachments *IssueAttachmentService, recommendations *IssueRecommendationService) *MCPService {
	return &MCPService{
		issues:          issues,
		collab:          collab,
		screenshots:     screenshots,
		annotations:     annotations,
		attachments:     attachments,
		recommendations: recommendations,
	}
}

// NewServer 为单个已鉴权请求构造 MCP server（StreamableHTTPHandler 的
// per-request factory 调用；auth 由 middleware 注入请求 context，rec 是本次
// 请求的 scope 错误记录器，由 handler 在调用 SDK 前建立）。
func (s *MCPService) NewServer(auth *OAuthAccessTokenInfo, rec *MCPToolErrorRecorder) *mcpsdk.Server {
	server := mcpsdk.NewServer(
		&mcpsdk.Implementation{Name: MCPServerName, Version: mcpServerVersion},
		&mcpsdk.ServerOptions{SupportedProtocolVersions: MCPSupportedProtocolVersions()},
	)
	s.registerTools(server, auth, rec)
	return server
}

// mcpPublishedProtocolVersions 是本端点明确发布的协议版本（INT-245）。早期带
// JSON-RPC 批处理语义的 2025-03-26 / 2024-11-05 永不发布；SDK 将来新增的更新
// 版本也要先在这里确认适配层语义再列出。
var mcpPublishedProtocolVersions = []string{"2026-07-28", "2025-11-25", "2025-06-18"}

// MCPSupportedProtocolVersions 是 SDK 支持版本与发布白名单的交集：既不会发布
// 适配层没实现的新版本，也不会把 SDK 不认识的版本交给它（那会 panic）。
// 交集为空说明 SDK 与本端点的协议面已经不兼容，宁可在启动时失败。
var mcpSupportedProtocolVersions = computeMCPSupportedProtocolVersions()

func computeMCPSupportedProtocolVersions() []string {
	supported := make(map[string]bool, len(mcpsdk.SupportedProtocolVersions()))
	for _, version := range mcpsdk.SupportedProtocolVersions() {
		supported[version] = true
	}
	versions := make([]string, 0, len(mcpPublishedProtocolVersions))
	for _, version := range mcpPublishedProtocolVersions {
		if supported[version] {
			versions = append(versions, version)
		}
	}
	if len(versions) == 0 {
		panic("MCP SDK 不再支持本端点发布的任何协议版本: " + strings.Join(mcpPublishedProtocolVersions, ", "))
	}
	return versions
}

// MCPSupportedProtocolVersions 返回本端点发布给客户端的协议版本（新版本在前）。
func MCPSupportedProtocolVersions() []string {
	return append([]string(nil), mcpSupportedProtocolVersions...)
}

// requireScope 在已确认目标项目访问权之后判定 scope。不足时按请求记录类型化
// 错误并返回它：HTTP 适配层据此把这次 tools/call 的响应改写成 403 +
// insufficient_scope 挑战。挑战里的 scope 只列用户仍可访问的项目。
func (s *MCPService) requireScope(ctx context.Context, rec *MCPToolErrorRecorder, auth *OAuthAccessTokenInfo, projectID string, write bool) error {
	scopes, userID := "", ""
	if auth != nil {
		scopes, userID = auth.Scopes, auth.UserID
	}
	err := mcpCheckScope(scopes, projectID, write)
	if err == nil {
		return nil
	}
	insufficient, ok := err.(*MCPInsufficientScopeError)
	if !ok {
		return err
	}
	accessible, lookupErr := s.issues.AccessibleProjectIDs(ctx, userID)
	if lookupErr != nil {
		// 查不到可访问项目时算不出完整的挑战 scope：按普通服务错误返回，不引导
		// 客户端按残缺 scope 重新授权。
		return mcpServiceError(lookupErr)
	}
	insufficient.ChallengeScope = buildMCPChallengeScope(scopes, accessible, insufficient.RequiredScope)
	rec.Record(insufficient)
	return insufficient
}

// issueAccess 轻量解析 issue 归属并对归属项目做 scope 判定（INT-247）：
// 归属用只查 issue 行与项目行的 ResolveIssueProjectAccess，不再经
// IssueService.Get 做授权前置——那条路既会为一次 403 读附件/标注，又对
// 「不存在」与「存在但无权」给出不同文案、泄露归属。归属校验在前：两种
// 情况同一文案，只有确认访问权之后才可能给出 scope 挑战。scope 判定在
// 方法内完成，projectID 不外抛；需要完整详情的工具在授权通过后自行调
// IssueService.Get。registerTools 里的 issue 级工具与第二阶段新增的
// issue 级写工具共用这一段逻辑，不再各自复制。
func (s *MCPService) issueAccess(ctx context.Context, auth *OAuthAccessTokenInfo, rec *MCPToolErrorRecorder, issueID string, write bool) error {
	userID := ""
	if auth != nil {
		userID = auth.UserID
	}
	projectID, err := s.issues.ResolveIssueProjectAccess(ctx, issueID, userID)
	if err != nil {
		return mcpServiceError(err)
	}
	return s.requireScope(ctx, rec, auth, projectID, write)
}

// registerTools 登记全部工具。闭包持有本次请求的 scopes/userID 与 scope
// 错误记录器，实现不同用户间的 scope 隔离。
func (s *MCPService) registerTools(server *mcpsdk.Server, auth *OAuthAccessTokenInfo, rec *MCPToolErrorRecorder) {
	userID := ""
	if auth != nil {
		userID = auth.UserID
	}

	// resolveIssue 现在是 issueAccess 的薄委托（INT-247 第二阶段）：第二阶段
	// 新增的 issue 级写工具在各自注册函数里直接调 s.issueAccess，不再复制
	// 同一段归属+scope 逻辑。
	resolveIssue := func(ctx context.Context, issueID string, write bool) error {
		return s.issueAccess(ctx, auth, rec, issueID, write)
	}

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "list_issues",
		Description: "列出指定 Fast Ship 项目的 Issue（分页；支持状态/关键词/标签过滤）",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpListIssuesIn) (*mcpsdk.CallToolResult, any, error) {
		if err := s.issues.EnsureProjectAccess(ctx, in.ProjectID, userID); err != nil {
			return nil, nil, mcpServiceError(err)
		}
		if err := s.requireScope(ctx, rec, auth, in.ProjectID, false); err != nil {
			return nil, nil, err
		}
		filters, page, pageSize := mcpListParams(in)
		items, total, err := s.issues.List(ctx, in.ProjectID, userID, filters, page, pageSize)
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		return nil, map[string]any{"total": total, "issues": slimIssues(items)}, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "get_issue",
		Description: "获取单个 Issue 详情（标题、正文、状态、标签，附协作区 collab、已关联 PR pull_requests、清单 checklist 与附件 attachments）",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpGetIssueIn) (*mcpsdk.CallToolResult, any, error) {
		// 顺序：轻量归属 → read scope → 确认访问权后才取完整详情与附加数据
		//（INT-247）。
		if err := resolveIssue(ctx, in.IssueID, false); err != nil {
			return nil, nil, err
		}
		resp, err := s.issues.Get(in.IssueID, userID)
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		// 附加数据读取失败时键整体缺省（INT-247）：「键缺失 = 读取
		// 失败（已记 warn）」与「键存在且为空 = 确实没有」可区分，Agent 不会
		// 把暂时读不到误判成用户清空了协作区或没有关联 PR；成功路径的形状
		// 不变（collab 两端 null、PR 空数组）。每次降级记一条 warn。
		collab, err := s.collab.GetArea(in.IssueID, userID)
		if err != nil {
			s.issues.logger.Warn("MCP get_issue 读取协作区失败，详情省略 collab 键",
				zap.String("issue_id", in.IssueID), zap.String("user_id", userID), zap.Error(err))
			collab = nil
		}
		pullRequests, err := s.issues.ListIssuePullRequests(in.IssueID)
		if err != nil {
			s.issues.logger.Warn("MCP get_issue 读取 PR 关联失败，详情省略 pull_requests 键",
				zap.String("issue_id", in.IssueID), zap.String("user_id", userID), zap.Error(err))
			pullRequests = nil
		}
		return nil, mcpIssueDetail(resp, collab, pullRequests), nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "create_issue",
		Description: "在指定 Fast Ship 项目创建 internal Issue",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpCreateIssueIn) (*mcpsdk.CallToolResult, any, error) {
		if err := s.issues.EnsureProjectAccess(ctx, in.ProjectID, userID); err != nil {
			return nil, nil, mcpServiceError(err)
		}
		if err := s.requireScope(ctx, rec, auth, in.ProjectID, true); err != nil {
			return nil, nil, err
		}
		createReq := api.CreateIssueRequest{Title: strings.TrimSpace(in.Title)}
		if in.Body != "" {
			body := in.Body
			createReq.Body = &body
		}
		if ws := strings.TrimSpace(in.WorkflowStatus); ws != "" {
			status := model.IssueWorkflowStatus(ws)
			createReq.WorkflowStatus = &status
		}
		resp, err := s.issues.CreateInternalIssue(in.ProjectID, userID, createReq)
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		return nil, slimIssue(resp), nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "update_issue",
		Description: "更新 Issue（标题/正文/标签，缺省字段不修改）",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpUpdateIssueIn) (*mcpsdk.CallToolResult, any, error) {
		updateReq, err := mcpUpdateRequest(in)
		if err != nil {
			return nil, nil, err
		}
		if err := resolveIssue(ctx, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		resp, err := s.issues.UpdateInternalIssueContext(ctx, in.IssueID, userID, updateReq)
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, slimIssue(resp), nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "close_issue",
		Description: "关闭 Issue（reason 可选 completed / not_planned，缺省 completed）。只在用户明确要求时关闭，不擅自关单",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpCloseIssueIn) (*mcpsdk.CallToolResult, any, error) {
		updateReq, err := mcpCloseRequest(in)
		if err != nil {
			return nil, nil, err
		}
		if err := resolveIssue(ctx, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		resp, err := s.issues.UpdateInternalIssueContext(ctx, in.IssueID, userID, updateReq)
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, slimIssue(resp), nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "reopen_issue",
		Description: "重开已关闭的 Issue",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpReopenIssueIn) (*mcpsdk.CallToolResult, any, error) {
		if err := resolveIssue(ctx, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		resp, err := s.issues.UpdateInternalIssueContext(ctx, in.IssueID, userID, mcpReopenRequest())
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, slimIssue(resp), nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: mcpToolPrefix + "add_comment",
		Description: "为 Issue 提请发评论（Markdown 正文）。internal Issue 直接落库并返回评论；" +
			"GitHub 来源 Issue 不会直接发出，只落一条待审草稿，返回 {status: pending_approval, draft_id, review_url}：" +
			"默认把内容写进 Issue 协作区（set_collab_document）或直接问用户；收到 pending_approval 时只把审核链接交给用户，" +
			"绝不可声称已发表，也不要重复提请催发。",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpAddCommentIn) (*mcpsdk.CallToolResult, any, error) {
		if err := resolveIssue(ctx, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		result, err := s.issues.CreateMCPComment(ctx, in.IssueID, userID,
			api.CreateIssueCommentJSONBody{Body: in.Body}, "MCP")
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		if result.Comment != nil {
			return nil, map[string]any{
				"id":         result.Comment.Id,
				"issue_id":   result.Comment.IssueId,
				"body":       result.Comment.Body,
				"created_at": result.Comment.CreatedAt,
			}, nil
		}
		return nil, mcpPendingApprovalPayload(result.Draft,
			s.issues.CommentDraftReviewURL(ctx, result.Draft.IssueId, result.Draft.Id)), nil
	})

	// ---- 接单闭环工具（INT-247）----

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "list_comments",
		Description: "列出 Issue 的评论（分页；条目形状与 GET /api/issues/{iid}/comments 一致）",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpListCommentsIn) (*mcpsdk.CallToolResult, any, error) {
		page, pageSize := mcpListCommentsParams(in)
		if err := resolveIssue(ctx, in.IssueID, false); err != nil {
			return nil, nil, err
		}
		comments, total, err := s.issues.ListComments(in.IssueID, userID, page, pageSize)
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, map[string]any{
			"total":     total,
			"page":      page,
			"page_size": pageSize,
			"comments":  comments,
		}, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "set_workflow_status",
		Description: "设置 Issue 的站内工作流状态（todo/in_progress/done）。不改 open/closed 状态、不同步上游；会刷新 issue 的 updated_at，置 in_progress/done 还会移除该 issue 的推荐记录。只写用户明确要求的状态，不擅自关单",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpSetWorkflowStatusIn) (*mcpsdk.CallToolResult, any, error) {
		// 先做入参校验再 resolveIssue：非法值不产生 scope 挑战、也不查库。
		status, err := mcpWorkflowStatusParams(in)
		if err != nil {
			return nil, nil, err
		}
		if err := resolveIssue(ctx, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		meta, err := s.issues.UpdateInternalMeta(in.IssueID, userID, status, "MCP")
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, map[string]any{
			"issue_id":        in.IssueID,
			"workflow_status": meta.WorkflowStatus,
		}, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "set_collab_document",
		Description: "写入 Issue 协作区文档（kind=consensus 共识 / summary 总结）。仅覆盖指定块，无删除工具；summary 默认用于记录代理分析、开发进展与交接意见；consensus 写前先读现状，用户已清空的内容不要写回，只写已确认的共识",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpSetCollabDocumentIn) (*mcpsdk.CallToolResult, any, error) {
		// kind 在工具层先验（与 set_workflow_status 同口径）；正文非空与长度
		// 约束由服务层给。
		kind, err := mcpCollabKindParams(in)
		if err != nil {
			return nil, nil, err
		}
		if err := resolveIssue(ctx, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		doc, err := s.collab.Upsert(in.IssueID, userID, model.CollabAuthorAgent, kind, UpsertIssueCollabRequest{Body: in.Body})
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, doc, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "attach_pull_request",
		Description: "把一个 PR 关联到 Issue（入参为 PR URL）。同一 PR 重复关联不会重复建行；上游拉取失败不落关联行；仅在用户允许且确实创建了 PR 时调用，关联后应读回确认",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpAttachPullRequestIn) (*mcpsdk.CallToolResult, any, error) {
		// 顺序很重要：先归属与 scope 判定，再触达上游/forge（INT-247）。
		if err := resolveIssue(ctx, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		link, err := s.issues.AttachIssuePullRequest(in.IssueID, userID, AttachIssuePullRequestRequest{Url: in.Url})
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, link, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "sync_pull_requests",
		Description: "从远端 forge 刷新 Issue 已关联 PR 的快照（会写库）。逐行失败不整体报错：成功行在 items，失败行在 failures；PR 合并后调用并检查 failures",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpSyncPullRequestsIn) (*mcpsdk.CallToolResult, any, error) {
		if err := resolveIssue(ctx, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		result, err := s.issues.SyncIssuePullRequests(ctx, in.IssueID, userID)
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, result, nil
	})

	// ---- 第二阶段工具（INT-247）：发现、截图库、issue 附加写操作 ----
	s.registerDiscoveryTools(server, auth, rec)
	s.registerScreenshotTools(server, auth, rec)
	s.registerIssueExtraTools(server, auth, rec)
}
