package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/godbobo/fast_ship/server/internal/model"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
)

// MCP issue 附加写工具（INT-247 第二阶段）：附件/正文图片上传、清单替换、
// 推荐写入与删除、PR 关联解除。全部以 issue_id UUID 定位，先归属后 scope
//（复用 mcp.go 的 issueAccess），不接受调用者指定作者/令牌；身份取本请求
// OAuth 用户，操作者记为 "MCP"。

type mcpUploadIssueFileIn struct {
	IssueID       string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	FileName      string `json:"file_name" jsonschema:"文件名，必填"`
	ContentBase64 string `json:"content_base64" jsonschema:"文件内容，标准 base64 编码；大小受服务端上传上限约束"`
}

type mcpReplaceChecklistIn struct {
	IssueID string               `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	Items   []mcpChecklistItemIn `json:"items" jsonschema:"清单条目，整组替换：没带上的旧条目会被删除；空数组清空清单并重置进度"`
}

type mcpChecklistItemIn struct {
	ID          string `json:"id,omitempty" jsonschema:"条目 ID；传旧 id 复用条目，缺省新建"`
	Title       string `json:"title" jsonschema:"条目标题，trim 后须非空"`
	IsCompleted *bool  `json:"is_completed,omitempty" jsonschema:"是否已完成，缺省 false"`
}

type mcpSetRecommendationIn struct {
	IssueID      string   `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	Reason       string   `json:"reason" jsonschema:"推荐理由，trim 后 1-500 字符"`
	Priority     string   `json:"priority,omitempty" jsonschema:"优先级：high / medium / low，缺省 medium"`
	Dependencies []string `json:"dependencies,omitempty" jsonschema:"前置依赖 Issue UUID 数组，整组替换，不含自身"`
}

type mcpDeleteRecommendationIn struct {
	IssueID string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
}

type mcpDetachPullRequestIn struct {
	IssueID string `json:"issue_id" jsonschema:"Issue ID（UUID），必填"`
	LinkID  string `json:"link_id" jsonschema:"PR 关联行 ID（来自 get_issue 的 pull_requests 条目 id），必填"`
}

type mcpDownloadIssueAttachmentIn struct {
	AttachmentID string `json:"attachment_id" jsonschema:"附件 ID（UUID，来自 get_issue 的 attachments 条目 id），必填"`
}

// mcpMaxAttachmentBytes 附件下载工具的体积上限：10 MiB。MCP 响应是单个
// JSON-RPC 体，大文件应该走 REST 下载链接（带 fsk_ API Key）而不是塞进上下文。
const mcpMaxAttachmentBytes = 10 << 20

var mcpErrAttachmentTooLarge = errors.New("附件过大，请改用 download_url 走 REST 下载")

// registerIssueExtraTools 登记 issue 附加写工具。
func (s *MCPService) registerIssueExtraTools(server *mcpsdk.Server, auth *OAuthAccessTokenInfo, rec *MCPToolErrorRecorder) {
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "upload_issue_attachment",
		Description: "为 internal Issue 上传文件附件（任意类型，标准 base64）。github 来源 Issue 只读，会得到 40908「该问题为只读问题」；同名附件不去重",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpUploadIssueFileIn) (*mcpsdk.CallToolResult, any, error) {
		if err := s.issueAccess(ctx, auth, rec, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		content, err := mcpBase64Content(in.ContentBase64)
		if err != nil {
			return nil, nil, err
		}
		attachment, err := s.attachments.Upload(in.IssueID, mcpUserID(auth), in.FileName, content, "MCP")
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, attachment, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "upload_issue_image",
		Description: "为 internal Issue 正文上传内嵌图片（仅图片类型，标准 base64），返回可直接插入 Markdown 的 content_url 与 markdown 片段。github 来源 Issue 只读",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpUploadIssueFileIn) (*mcpsdk.CallToolResult, any, error) {
		if err := s.issueAccess(ctx, auth, rec, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		content, err := mcpBase64Content(in.ContentBase64)
		if err != nil {
			return nil, nil, err
		}
		asset, err := s.issues.UploadInternalIssueAsset(in.IssueID, mcpUserID(auth), in.FileName, 0, content, "MCP")
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, asset, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "replace_checklist",
		Description: "整体替换 Issue 的清单（checklist）。items 是全量：没带上的旧条目会被删除，items=[] 清空清单并重置进度；要改单条时先从 get_issue 的 checklist 取现状再全量带回。返回更新后的 internal meta（含条目、完成数与进度百分比）",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpReplaceChecklistIn) (*mcpsdk.CallToolResult, any, error) {
		items := mcpChecklistItems(in.Items)
		if err := s.issueAccess(ctx, auth, rec, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		meta, err := s.issues.ReplaceChecklist(in.IssueID, mcpUserID(auth), ReplaceIssueChecklistRequest{Items: items}, "MCP")
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, meta, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "download_issue_attachment",
		Description: "读取 Issue 附件的文件内容（文本类直接给文本，图片给图片内容块，其余给 base64 片段）。超过 10 MiB 拒绝——这种文件用 get_issue 里附件的 download_url 走 REST 下载，不要塞进上下文",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpDownloadIssueAttachmentIn) (*mcpsdk.CallToolResult, any, error) {
		projectID, issueID, err := s.attachments.ResolveAttachmentProjectAccess(ctx, in.AttachmentID, mcpUserID(auth))
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		if err := s.requireScope(ctx, rec, auth, projectID, false); err != nil {
			return nil, nil, err
		}
		reader, fileName, err := s.attachments.Download(in.AttachmentID, mcpUserID(auth))
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		defer reader.Close()
		data, err := io.ReadAll(io.LimitReader(reader, mcpMaxAttachmentBytes+1))
		if err != nil {
			return nil, nil, mcpIssueToolError(errs.ErrInternal)
		}
		if len(data) > mcpMaxAttachmentBytes {
			return nil, nil, mcpErrAttachmentTooLarge
		}
		return mcpAttachmentToolResult(issueID, fileName, data), nil, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "set_recommendation",
		Description: "写入/整体覆盖 Issue 的推荐（reason/priority/dependencies）。幂等 upsert：同 issue 再写即覆盖旧的推荐理由与依赖；只能推荐 open 且工作流为 todo/未设置的 issue；被用户延后的推荐不可覆盖（40911）",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpSetRecommendationIn) (*mcpsdk.CallToolResult, any, error) {
		// 先做入参校验再 issueAccess：非法 priority 不产生 scope 挑战、不查库。
		upsert, err := mcpRecommendationParams(in)
		if err != nil {
			return nil, nil, err
		}
		if err := s.issueAccess(ctx, auth, rec, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		recResp, err := s.recommendations.Upsert(in.IssueID, mcpUserID(auth), "MCP", upsert)
		if err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, recResp, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "delete_recommendation",
		Description: "删除 Issue 的推荐记录（删除=遗忘，之后可再被推荐）。被用户延后的推荐不可删除（40911），这是用户压制的信号，不要尝试绕过",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpDeleteRecommendationIn) (*mcpsdk.CallToolResult, any, error) {
		if err := s.issueAccess(ctx, auth, rec, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		// isJWT=false：MCP 与 API Key 同口径，删延后项返回 40911。
		if err := s.recommendations.Delete(in.IssueID, mcpUserID(auth), false); err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, map[string]any{"deleted": true, "issue_id": in.IssueID}, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "detach_pull_request",
		Description: "解除 Issue 与一个 PR 的关联（按关联行 id）。关联不存在得 40412「PR 关联不存在」；只在用户明确要求时调用，不影响远端 PR 本身",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpDetachPullRequestIn) (*mcpsdk.CallToolResult, any, error) {
		if err := s.issueAccess(ctx, auth, rec, in.IssueID, true); err != nil {
			return nil, nil, err
		}
		if err := s.issues.DetachIssuePullRequest(in.IssueID, mcpUserID(auth), in.LinkID); err != nil {
			return nil, nil, mcpIssueToolError(err)
		}
		return nil, map[string]any{"deleted": true, "issue_id": in.IssueID, "link_id": in.LinkID}, nil
	})
}

// mcpChecklistItems 转换 checklist 条目入参：id 去空白（空串交给服务层生成）、
// is_completed 缺省 false。标题非空与长度约束由服务层判定（40001）。
func mcpChecklistItems(in []mcpChecklistItemIn) []IssueChecklistItemInput {
	items := make([]IssueChecklistItemInput, 0, len(in))
	for _, item := range in {
		converted := IssueChecklistItemInput{Title: item.Title, IsCompleted: item.IsCompleted}
		if id := strings.TrimSpace(item.ID); id != "" {
			converted.Id = &id
		}
		items = append(items, converted)
	}
	return items
}

// mcpRecommendationParams 构造推荐 upsert 请求：priority 只接受 model 定义的
// 枚举值（空串=缺省 medium），非法值按 ErrInvalidParams 文案拒绝，不进服务层。
func mcpRecommendationParams(in mcpSetRecommendationIn) (UpsertIssueRecommendationRequest, error) {
	upsert := UpsertIssueRecommendationRequest{
		Reason:       in.Reason,
		Dependencies: in.Dependencies,
	}
	if raw := strings.TrimSpace(in.Priority); raw != "" {
		priority := model.IssueRecommendationPriority(raw)
		if !model.IsValidIssueRecommendationPriority(priority) {
			return upsert, errs.New(errs.ErrInvalidParams.Code, "priority 仅接受 high / medium / low")
		}
		upsert.Priority = &priority
	}
	return upsert, nil
}

// mcpUserID 取请求的 OAuth 用户 ID；auth 为 nil 时返回空串（与既有工具同口径）。
func mcpUserID(auth *OAuthAccessTokenInfo) string {
	if auth == nil {
		return ""
	}
	return auth.UserID
}

// mcpAttachmentToolResult 把附件内容变成工具结果：文本类给 TextContent，图片给
// ImageContent，其余（二进制）给一句说明 + base64。MCP 客户端并不都能落盘二进制，
// 所以文本/图片优先——这两种占了 agent 读附件的绝大多数场景（日志、截图、JSON）。
//
// 文本分支要求字节真的是合法 UTF-8：Go 的嗅探对 GBK/UTF-16 同样返回 text/*，
// 把这些字节直接当字符串写出，SDK 的 json.Marshal 会把非法字节默默换成
// U+FFFD，客户端拿到乱码且毫无提示（INT-247 审查）。非法 UTF-8 退回 base64
// 分支，并在 header 的 encoding 里说明。
func mcpAttachmentToolResult(issueID, fileName string, data []byte) *mcpsdk.CallToolResult {
	mime := http.DetectContentType(data)
	header := map[string]any{
		"issue_id":  issueID,
		"file_name": fileName,
		"mime_type": mime,
		"file_size": len(data),
	}
	switch {
	case isMCPTextMime(mime) && utf8.Valid(data):
		header["encoding"] = "text"
		summary, _ := json.Marshal(header)
		return &mcpsdk.CallToolResult{
			Content: []mcpsdk.Content{
				&mcpsdk.TextContent{Text: string(summary)},
				&mcpsdk.TextContent{Text: string(data)},
			},
		}
	case strings.HasPrefix(mime, "image/"):
		header["encoding"] = "image"
		summary, _ := json.Marshal(header)
		// Data 传原始字节：SDK 的 json.Marshal 会自动 base64 编码。
		return &mcpsdk.CallToolResult{
			Content: []mcpsdk.Content{
				&mcpsdk.TextContent{Text: string(summary)},
				&mcpsdk.ImageContent{Data: data, MIMEType: mime},
			},
		}
	default:
		header["encoding"] = "base64"
		if isMCPTextMime(mime) {
			// 文本载体但不是 UTF-8（GBK/UTF-16 等）：说明为什么没给原文，
			// 否则 agent 会把 base64 当原文读。
			header["encoding_note"] = "文本内容不是合法 UTF-8，已按 base64 返回"
		}
		summary, _ := json.Marshal(header)
		return &mcpsdk.CallToolResult{
			Content: []mcpsdk.Content{
				&mcpsdk.TextContent{Text: string(summary)},
				&mcpsdk.TextContent{Text: base64.StdEncoding.EncodeToString(data)},
			},
		}
	}
}

// isMCPTextMime 判定附件内容适合直接当文本返回：text/* 与几种常见文本载体
// （JSON、XML、原始二进制嗅探成 text/plain 的也算）。
func isMCPTextMime(mime string) bool {
	if strings.HasPrefix(mime, "text/") {
		return true
	}
	switch mime {
	case "application/json", "application/xml", "application/x-yaml", "application/yaml":
		return true
	}
	return false
}
