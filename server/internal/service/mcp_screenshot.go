package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/godbobo/fast_ship/server/internal/api"
	"github.com/godbobo/fast_ship/server/internal/pkg/errs"
)

// MCP 截图库工具（INT-247 第二阶段）：标注列表、标注/截图图片读取、截图
// 上传与标注解决。授权前置统一「先归属后 scope」：标注/截图先经各自的
// Resolve*ProjectAccess 解析归属项目（只查库行，不解码图片），确认访问权
// 后才判 scope，最后才读图片内容。错误文案统一：标注→「截图标注不存在」、
// 界面→「界面不存在」，不泄露「存在但无权」。

// mcpMaxImageBytes MCP 图片内容块的原图体积上限：8 MiB。更大的原图走
// REST content 端点；MCP 里给出可读错误并建议 crop 变体。
const mcpMaxImageBytes = 8 << 20

// mcpErrImageTooLarge 原图超限的统一文案。
var mcpErrImageTooLarge = errors.New("原图过大，请用 crop 变体查看")

// mcpErrCropTooLarge 裁剪图超限：裁剪区域占满整张原始图时 PNG 可能同样很
// 大，与 full 变体同一上限，并指向不经过 MCP 上下文的读图入口。
var mcpErrCropTooLarge = errors.New("标注区域过大，请在 Fast Ship 界面上查看该截图")

// errMCPSourceTooLarge mcpReadCappedBytes 的内部信号：源超过 mcpMaxImageBytes。
// 不直接对外——crop/full 各自的引导文案由调用方决定。
var errMCPSourceTooLarge = errors.New("mcp image source exceeds cap")

type mcpListScreenshotAnnotationsIn struct {
	ProjectID string `json:"project_id" jsonschema:"项目 ID（UUID），必填"`
	Status    string `json:"status,omitempty" jsonschema:"按状态过滤：open 或 resolved，缺省全部"`
	Outdated  *bool  `json:"outdated,omitempty" jsonschema:"按过期标记过滤：true 只看过期，false 只看未过期，缺省全部"`
	IssueID   string `json:"issue_id,omitempty" jsonschema:"按关联 Issue ID（UUID）过滤"`
	ScreenID  string `json:"screen_id,omitempty" jsonschema:"按所属截图 ID（UUID）过滤"`
	Platform  string `json:"platform,omitempty" jsonschema:"按平台过滤，逗号分隔多值；__none__ 表示未标注"`
	Locale    string `json:"locale,omitempty" jsonschema:"按语言过滤，逗号分隔多值；__none__ 表示未标注"`
	Theme     string `json:"theme,omitempty" jsonschema:"按主题过滤：light / dark，逗号分隔多值；__none__ 表示未标注"`
}

type mcpGetAnnotationImageIn struct {
	AnnotationID string `json:"annotation_id" jsonschema:"截图标注 ID（UUID），必填"`
	Variant      string `json:"variant,omitempty" jsonschema:"图片变体：crop（标注区域裁剪，缺省）或 full（所属截图原图）"`
}

type mcpGetScreenshotImageIn struct {
	ScreenID string `json:"screen_id" jsonschema:"截图 ID（UUID），必填"`
}

type mcpUploadScreenshotIn struct {
	ProjectID     string  `json:"project_id" jsonschema:"项目 ID（UUID），必填"`
	ScreenKey     string  `json:"screen_key" jsonschema:"界面标识（1-100 字符，服务端统一转小写），必填"`
	ContentBase64 string  `json:"content_base64" jsonschema:"图片文件内容，标准 base64 编码（PNG/JPEG/WebP/GIF）；大小受服务端上传上限约束"`
	FileName      string  `json:"file_name,omitempty" jsonschema:"文件名，可选"`
	Title         string  `json:"title,omitempty" jsonschema:"界面显示名，可选；非空才覆盖"`
	Platform      *string `json:"platform,omitempty" jsonschema:"平台，三态：字段缺省表示继承同 key 既有截图；空串清除为未标注；有值设置"`
	Locale        *string `json:"locale,omitempty" jsonschema:"语言（BCP 47），三态：字段缺省表示继承同 key 既有截图；空串清除为未标注；有值设置"`
	Theme         *string `json:"theme,omitempty" jsonschema:"主题 light/dark，三态：字段缺省表示继承同 key 既有截图；空串清除为未标注；有值设置"`
}

type mcpResolveScreenshotAnnotationIn struct {
	AnnotationID string `json:"annotation_id" jsonschema:"截图标注 ID（UUID），必填"`
}

// registerScreenshotTools 登记截图库工具。
func (s *MCPService) registerScreenshotTools(server *mcpsdk.Server, auth *OAuthAccessTokenInfo, rec *MCPToolErrorRecorder) {
	userID := ""
	if auth != nil {
		userID = auth.UserID
	}

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "list_screenshot_annotations",
		Description: "列出项目的截图标注（与 GET /api/projects/{id}/screenshot-annotations 同形）。写共识/定位视觉问题前先看 open 与 outdated 标注；resolved 标注是历史结论",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpListScreenshotAnnotationsIn) (*mcpsdk.CallToolResult, any, error) {
		filters, err := mcpScreenshotAnnotationFilters(in)
		if err != nil {
			return nil, nil, err
		}
		if err := s.issues.EnsureProjectAccess(ctx, in.ProjectID, userID); err != nil {
			return nil, nil, mcpServiceError(err)
		}
		if err := s.requireScope(ctx, rec, auth, in.ProjectID, false); err != nil {
			return nil, nil, err
		}
		result, err := s.annotations.List(in.ProjectID, userID, filters)
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		return nil, map[string]any{"items": result.Items}, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "get_annotation_image",
		Description: "读取截图标注对应的图片内容：crop 变体是标注区域的裁剪 PNG（缺省），full 变体是所属截图原图（超 8 MiB 拒绝）。返回文本摘要 + 图片内容块",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpGetAnnotationImageIn) (*mcpsdk.CallToolResult, any, error) {
		// 先校验变体：非法值不查库、不产生 scope 挑战。
		variant, err := mcpAnnotationVariant(in.Variant)
		if err != nil {
			return nil, nil, err
		}
		projectID, screenID, err := s.annotations.ResolveAnnotationProjectAccess(ctx, in.AnnotationID, userID)
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		if err := s.requireScope(ctx, rec, auth, projectID, false); err != nil {
			return nil, nil, err
		}
		summary, err := s.mcpAnnotationSummary(in.AnnotationID, userID)
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		var imageMime string
		var imageData []byte
		if variant == "crop" {
			// Crop 输出统一 PNG；release 必须在 PNG 字节读完之后调用
			//（解码信号量覆盖编码缓冲的驻留期）。
			reader, release, err := s.annotations.Crop(ctx, in.AnnotationID, userID)
			if err != nil {
				return nil, nil, mcpServiceError(err)
			}
			imageData, err = mcpReadCappedBytes(reader)
			release()
			if err != nil {
				return nil, nil, mcpImageSizeError(err, mcpErrCropTooLarge)
			}
			imageMime = "image/png"
		} else {
			data, mime, err := s.mcpReadScreenImage(screenID, userID)
			if err != nil {
				return nil, nil, err
			}
			imageData, imageMime = data, mime
		}
		return mcpImageToolResult(summary, imageData, imageMime)
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "get_screenshot_image",
		Description: "读取一张截图的原图内容（超 8 MiB 拒绝，建议改用 get_annotation_image 的 crop 变体）。返回截图元数据 + 图片内容块",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpGetScreenshotImageIn) (*mcpsdk.CallToolResult, any, error) {
		projectID, err := s.screenshots.ResolveScreenProjectAccess(ctx, in.ScreenID, userID)
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		if err := s.requireScope(ctx, rec, auth, projectID, false); err != nil {
			return nil, nil, err
		}
		imageData, mime, err := s.mcpReadScreenImage(in.ScreenID, userID)
		if err != nil {
			return nil, nil, err
		}
		summary, err := json.Marshal(map[string]any{
			"screen_id": in.ScreenID,
			"mime_type": mime,
			"file_size": len(imageData),
		})
		if err != nil {
			return nil, nil, mcpServiceError(errs.ErrInternal)
		}
		return mcpImageToolResult(string(summary), imageData, mime)
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "upload_screenshot",
		Description: "向项目截图库上传/覆盖一张截图（PNG/JPEG/WebP/GIF，标准 base64）。同 (screen_key, platform, locale, theme) 已有截图即覆盖文件；覆盖会把该截图上的 open 标注置为 outdated。platform/locale/theme 三态：字段缺省=继承同 key 既有截图，空串=清除为未标注，有值=设置；省略后无法唯一定位变体会被拒",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpUploadScreenshotIn) (*mcpsdk.CallToolResult, any, error) {
		if err := s.issues.EnsureProjectAccess(ctx, in.ProjectID, userID); err != nil {
			return nil, nil, mcpServiceError(err)
		}
		if err := s.requireScope(ctx, rec, auth, in.ProjectID, true); err != nil {
			return nil, nil, err
		}
		content, err := mcpBase64Content(in.ContentBase64)
		if err != nil {
			return nil, nil, err
		}
		result, err := s.screenshots.Upload(&ScreenshotUploadInput{
			ProjectID:  in.ProjectID,
			UserID:     userID,
			ScreenKey:  in.ScreenKey,
			Title:      in.Title,
			Platform:   in.Platform,
			Locale:     in.Locale,
			Theme:      in.Theme,
			FileName:   in.FileName,
			UploadedBy: "MCP",
			Reader:     content,
		})
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		return nil, result, nil
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        mcpToolPrefix + "resolve_screenshot_annotation",
		Description: "把一条截图标注标记为已解决（status=resolved）。幂等；不改标注文字与 issue 关联，也不做批量——逐条解决，只处理用户确认过的标注",
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpResolveScreenshotAnnotationIn) (*mcpsdk.CallToolResult, any, error) {
		projectID, _, err := s.annotations.ResolveAnnotationProjectAccess(ctx, in.AnnotationID, userID)
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		if err := s.requireScope(ctx, rec, auth, projectID, true); err != nil {
			return nil, nil, err
		}
		status := api.ScreenshotAnnotationStatusResolved
		resp, err := s.annotations.Update(in.AnnotationID, userID, &UpdateScreenshotAnnotationRequest{Status: &status}, false)
		if err != nil {
			return nil, nil, mcpServiceError(err)
		}
		return nil, resp, nil
	})
}

// mcpScreenshotAnnotationFilters 归一化 list_screenshot_annotations 入参：
// 维度过滤与 REST query 完全同口径（ParseScreenshot*Filter，__none__ =
// 未标注桶，非法值 40001 文案）；status/outdated 的最终校验在服务层。
func mcpScreenshotAnnotationFilters(in mcpListScreenshotAnnotationsIn) (ScreenshotAnnotationListFilters, error) {
	filters := ScreenshotAnnotationListFilters{
		Status:   strings.TrimSpace(in.Status),
		IssueID:  in.IssueID,
		ScreenID: in.ScreenID,
		Outdated: in.Outdated,
	}
	var err error
	if filters.Platforms, filters.IncludeNoPlat, err = ParseScreenshotPlatformFilter(in.Platform); err != nil {
		return filters, err
	}
	if filters.Locales, filters.IncludeNoLocale, err = ParseScreenshotLocaleFilter(in.Locale); err != nil {
		return filters, err
	}
	if filters.Themes, filters.IncludeNoTheme, err = ParseScreenshotThemeFilter(in.Theme); err != nil {
		return filters, err
	}
	return filters, nil
}

// mcpAnnotationVariant 校验 get_annotation_image 的变体：缺省 crop；仅接受 crop/full。
func mcpAnnotationVariant(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		v = "crop"
	}
	if v != "crop" && v != "full" {
		return "", errors.New(errs.ErrInvalidParams.Message)
	}
	return v, nil
}

// mcpAnnotationSummary 组装标注摘要 JSON（get_annotation_image 的文本块）：
// 复用标注服务的组装链，字段口径与 REST 列表一致。
func (s *MCPService) mcpAnnotationSummary(annotationID, userID string) (string, error) {
	annotation, err := s.annotations.loadAccessibleAnnotation(annotationID, userID)
	if err != nil {
		return "", err
	}
	resp, err := s.annotations.respondWithAnnotation(annotation)
	if err != nil {
		return "", err
	}
	summary, err := json.Marshal(map[string]any{
		"id":              resp.Id,
		"body":            resp.Body,
		"status":          resp.Status,
		"outdated":        resp.Outdated,
		"x":               resp.X,
		"y":               resp.Y,
		"width":           resp.Width,
		"height":          resp.Height,
		"pixel_rect":      resp.PixelRect,
		"screen_key":      resp.ScreenKey,
		"screen_title":    resp.ScreenTitle,
		"screen_platform": resp.ScreenPlatform,
		"screen_locale":   resp.ScreenLocale,
		"screen_theme":    resp.ScreenTheme,
		"image_width":     resp.ImageWidth,
		"image_height":    resp.ImageHeight,
		"issue_id":        resp.IssueId,
		"issue_reference": resp.IssueReference,
		"issue_title":     resp.IssueTitle,
	})
	if err != nil {
		return "", errs.ErrInternal
	}
	return string(summary), nil
}

// mcpReadCappedBytes 读出图片字节并施加 mcpMaxImageBytes 上限：多读一个
// 字节用来判定「超了」，返回 errMCPSourceTooLarge 区分「超限」与「读失败」。
// crop 与 full 两个变体都走这里，避免只给 full 设闸而 crop 能绕过。
func mcpReadCappedBytes(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, mcpMaxImageBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > mcpMaxImageBytes {
		return nil, errMCPSourceTooLarge
	}
	return data, nil
}

// mcpImageSizeError 把 mcpReadCappedBytes 的错误映射成工具级错误：超限用调用
// 方给的文案（crop/full 各自的引导不同），其余按读取失败处理。
func mcpImageSizeError(err error, tooLarge error) error {
	if errors.Is(err, errMCPSourceTooLarge) {
		return tooLarge
	}
	return mcpServiceError(errs.ErrInternal)
}

// mcpReadScreenImage 读取截图原图并施加 8 MiB 上限：超限返回可读错误，
// 引导改用 crop 变体。调用方已确认归属与 scope。
func (s *MCPService) mcpReadScreenImage(screenID, userID string) ([]byte, string, error) {
	reader, mime, size, err := s.screenshots.GetScreenContent(screenID, userID)
	if err != nil {
		return nil, "", mcpServiceError(err)
	}
	defer reader.Close()
	if size > mcpMaxImageBytes {
		return nil, "", mcpErrImageTooLarge
	}
	data, err := mcpReadCappedBytes(reader)
	if err != nil {
		return nil, "", mcpImageSizeError(err, mcpErrImageTooLarge)
	}
	return data, mime, nil
}

// mcpImageToolResult 组装图片工具的内容块：文本摘要（JSON）+ 图片
// 内容块。SDK 的 ImageContent.Data 是 []byte，json.Marshal 会把它按 base64
// 编成 wire 的 data 字段；这里必须传**原始字节**，再手工编一次会让客户端解出
// base64 文本而不是图片（INT-247 实测发现，单测已改为解码后验 PNG 魔数）。
func mcpImageToolResult(summary string, imageData []byte, mime string) (*mcpsdk.CallToolResult, any, error) {
	return &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{
			&mcpsdk.TextContent{Text: summary},
			&mcpsdk.ImageContent{Data: imageData, MIMEType: mime},
		},
	}, nil, nil
}

// mcpBase64Content 校验并返回上传类工具入参的**流式**解码器（INT-247）：
// 先做一遍语法的 O(n)/O(1) 预校验（字母表、长度、padding 位置），非法编码在
// 工具层就变成 ErrInvalidParams 文案（40001），不会带进服务层读出「服务器内部
// 错误」；校验通过后 base64 解码器不可能中途出错，因此可以直接交给服务层。
// 服务层各自带 io.LimitReader(maxFileSize+1) + 流式落盘，工具层不再把解码结果
// 整体读进内存——500MB 的附件不会变成「base64 串 + 解码缓冲」两份驻留。
func mcpBase64Content(raw string) (io.Reader, error) {
	if !isCanonicalStdBase64(raw) {
		return nil, errors.New(errs.ErrInvalidParams.Message)
	}
	return base64.NewDecoder(base64.StdEncoding, strings.NewReader(raw)), nil
}

// isCanonicalStdBase64 判断字符串是否是标准 base64（RFC 4648 §4，带 padding）：
// 长度是 4 的倍数、非 padding 字符都在字母表内、padding 只出现在末尾且不超过两个。
// 满足这些条件时 encoding/base64 的 StdEncoding 解码必然成功。
func isCanonicalStdBase64(raw string) bool {
	if raw == "" || len(raw)%4 != 0 {
		return false
	}
	padding := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/':
			if padding > 0 {
				// padding 之后不允许再出现数据字符
				return false
			}
		case c == '=':
			// padding 只能落在最后一或两个位置
			if i < len(raw)-2 {
				return false
			}
			padding++
		default:
			return false
		}
	}
	return padding <= 2
}
