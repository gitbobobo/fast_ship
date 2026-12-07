package handler

import (
	"bufio"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/godbobo/fast_ship/server/internal/middleware"
	"github.com/godbobo/fast_ship/server/internal/service"
)

// MCPHandler /mcp Streamable HTTP 协议端点（INT-222）。
//
// 无状态模式（Stateless）：不分配 Mcp-Session-Id，每个 POST 请求经 per-request
// factory 构造绑定当前用户 scope 的 server（授权隔离，令牌吊销即时生效），
// GET/DELETE 按 SEP-2567 返回 405。JSONResponse 让工具调用以 application/json
// 返回，不经 SSE。
//
// DisableLocalhostProtection 关闭 SDK 的 DNS rebinding 防护：生产部署通常由
// 同机反代经回环地址转发，Host 是公网域名，SDK 默认防护会整体 403；本端点
// 强制 Bearer 令牌，无令牌请求只得到 401 挑战，浏览器侧 rebinding 拿不到
// 任何数据（见 docs/internal/oauth-mcp.md）。
//
// 协议版本（INT-245）：显式发布 2026-07-28 / 2025-11-25 / 2025-06-18，不再
// 发布早期带 JSON-RPC 批处理语义的 2025-03-26 / 2024-11-05。
type MCPHandler struct {
	streamable   *mcpsdk.StreamableHTTPHandler
	oauthService *service.OAuthService
	// maxUploadBytes 与 REST 上传端点同一来源（config.Upload.MaxFileSize）：
	// 上传类工具把文件放进 JSON 的 content_base64，请求体在 JSON-RPC 解码
	// 阶段整份进内存，必须与 REST 一样在入口封顶（INT-247 审查）。0 = 不限。
	maxUploadBytes int64
}

// mcpJSONOverheadBytes 除 base64 内容之外的 JSON-RPC 包体余量（字段名、工具
// 参数、转义），与 REST multipart 的 overhead 同量级。
const mcpJSONOverheadBytes = 1 << 20

// mcpSDKRequestBodyLimit 返回交给 SDK 的请求体上限：0 表示「不限制」。
// 未配置上传上限时传 -1（SDK 约定负数关闭限制），与 REST 保持同口径。
func mcpSDKRequestBodyLimit(maxUploadBytes int64) int64 {
	limit := mcpRequestBodyLimit(maxUploadBytes)
	if limit == 0 {
		return -1
	}
	return limit
}

// mcpRequestBodyLimit 把上传字节上限换算成请求体上限：base64 每个 3 字节组
// 编成 4 字符（向上取整），再加固定余量。maxUploadBytes=0 时返回 0（不限制，
// 与 REST 同口径）。
func mcpRequestBodyLimit(maxUploadBytes int64) int64 {
	if maxUploadBytes <= 0 {
		return 0
	}
	// (n+2)/3*4 恰好是 base64 的精确长度（包括末尾 padding），不靠余量兜底。
	return (maxUploadBytes+2)/3*4 + mcpJSONOverheadBytes
}

// NewMCPHandler 构造 /mcp 端点；svc.NewServer 作为 per-request server factory。
func NewMCPHandler(svc *service.MCPService, oauthService *service.OAuthService, maxUploadBytes int64) *MCPHandler {
	handler := &MCPHandler{oauthService: oauthService, maxUploadBytes: maxUploadBytes}
	handler.streamable = mcpsdk.NewStreamableHTTPHandler(
		func(r *http.Request) *mcpsdk.Server {
			return svc.NewServer(
				service.MCPAuthFromContext(r.Context()),
				service.MCPToolErrorsFromContext(r.Context()),
			)
		},
		&mcpsdk.StreamableHTTPOptions{
			Stateless:                  true,
			JSONResponse:               true,
			DisableLocalhostProtection: true,
			// SDK 默认只收 4 MiB 请求体，上传类工具的 content_base64 会被它
			// 提前挡掉，与「大小受服务端 upload 上限约束」的承诺矛盾。这里
			// 与 REST 上传端点对齐：配了上限就换算成 body 上限，没配就关掉
			// 这一层（与 REST 同样不限制）。SDK 对带不带 Content-Length 的
			// 超限请求统一回 413，不需要我们再包一层 MaxBytesReader。
			MaxRequestBodyBytes: mcpSDKRequestBodyLimit(maxUploadBytes),
		},
	)
	return handler
}

// mcpBatchErrorBody 是分派前拒绝 JSON-RPC 批处理数组的响应体。
var mcpBatchErrorBody = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"JSON-RPC batch requests are not supported"}}`)

// Handle gin 适配：请求 context 已由 middleware.RequireMCPToken 注入令牌信息。
//
// 两层前置处理都在 SDK 分派之前：
//   - 数组请求（JSON-RPC 批处理）直接 400，不执行其中任何工具；
//   - 建立本次请求的 scope 错误记录器，并用响应包装器在首次写出 SDK JSON
//     之前把 tools/call 的 scope 不足改写成 403 挑战。
func (h *MCPHandler) Handle(c *gin.Context) {
	req := c.Request
	if req.Method == http.MethodPost {
		// 请求体上限由 SDK 的 MaxRequestBodyBytes 统一实施（Content-Length /
		// chunked / HTTP/2 都回 413）。这里只补一个入口快速拒绝：声明了长度
		// 的超限请求不必等 SDK 读体就能拒，省掉一次解码尝试。
		if limit := mcpRequestBodyLimit(h.maxUploadBytes); limit > 0 && req.ContentLength > limit {
			writeMCPOversize(c)
			return
		}
		isBatch, body, err := peekJSONBatchArray(req.Body)
		if err != nil {
			c.String(http.StatusBadRequest, "failed to read body")
			return
		}
		req.Body = body
		if isBatch {
			c.Writer.Header().Set("Cache-Control", "no-store")
			c.Writer.Header().Set("Content-Type", "application/json")
			c.Writer.WriteHeader(http.StatusBadRequest)
			_, _ = c.Writer.Write(mcpBatchErrorBody)
			return
		}
	}

	recorder := &service.MCPToolErrorRecorder{}
	req = req.WithContext(service.ContextWithMCPToolErrors(req.Context(), recorder))
	c.Request = req

	writer := &mcpScopeChallengeWriter{
		ResponseWriter: c.Writer,
		recorder:       recorder,
		challenge:      func() string { return h.insufficientScopeChallenge(req, recorder) },
	}
	h.streamable.ServeHTTP(writer, req)
	writer.finish()
}

// mcpOversizeBody 是 413 响应的固定文案（入口与解码阶段两条路径共用）。
const mcpOversizeBody = "request body too large"

// insufficientScopeChallenge 构造 RFC 6750 §3 的 insufficient_scope 挑战头：
// scope 是工具层算好的并集，resource_metadata 指向受保护资源元数据。公开基址
// 缺失时（鉴权中间件已在 401/503 拒绝）只回 error 与 scope。
func (h *MCPHandler) insufficientScopeChallenge(r *http.Request, recorder *service.MCPToolErrorRecorder) string {
	insufficient := recorder.Insufficient()
	if insufficient == nil {
		return ""
	}
	params := []string{`error="insufficient_scope"`}
	if scope := insufficient.ChallengeScope; scope != "" {
		params = append(params, `scope="`+scope+`"`)
	}
	if h.oauthService != nil {
		if issuer, err := h.oauthService.Issuer(r.Context()); err == nil {
			params = append(params, `resource_metadata="`+issuer+middleware.OAuthWellKnownPath+`"`)
		}
	}
	return "Bearer " + strings.Join(params, ", ")
}

// mcpScopeChallengeWriter 在 SDK 首次写出响应之前介入：本请求记录了 scope
// 不足时，丢弃 SDK 的工具错误体，改写为 403 + OAuth JSON + 挑战头。没有记录
// 时是透明包装，不改写内容、不额外缓冲。
type mcpScopeChallengeWriter struct {
	http.ResponseWriter
	recorder  *service.MCPToolErrorRecorder
	challenge func() string

	override   bool
	headerDone bool
	// flushed 记录底层是否已经开始发送：一旦发送，状态码就定了，挑战不能再补写。
	flushed bool
}

func (w *mcpScopeChallengeWriter) WriteHeader(status int) {
	if w.override || w.headerDone {
		// 响应已定案（挑战或 SDK 自己的状态码），丢弃后续状态码。
		return
	}
	if !w.flushed && w.recorder.Insufficient() != nil {
		w.writeChallenge()
		return
	}
	w.headerDone = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *mcpScopeChallengeWriter) Write(p []byte) (int, error) {
	if w.override {
		// 挑战/413 响应已经写出，丢弃 SDK 自己的错误体。
		return len(p), nil
	}
	if !w.headerDone && !w.flushed && w.recorder.Insufficient() != nil {
		w.writeChallenge()
		return len(p), nil
	}
	if !w.headerDone && !w.flushed {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

// Flush 透传给底层 writer（SDK 可能探测 http.Flusher），并记下响应已开始
// 发送——此后不再尝试改写挑战。
func (w *mcpScopeChallengeWriter) Flush() {
	w.flushed = true
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap 供 http.ResponseController 取回底层 writer。
func (w *mcpScopeChallengeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// finish 兜底：SDK 没有写出任何内容却记录了 scope 不足时仍回挑战。
func (w *mcpScopeChallengeWriter) finish() {
	if w.override || w.headerDone || w.flushed {
		return
	}
	if w.recorder.Insufficient() != nil {
		w.writeChallenge()
	}
}

// writeMCPOversize 写入口处的 413：与解码阶段触顶的响应保持同一口径。
func writeMCPOversize(c *gin.Context) {
	c.Writer.Header().Set("Cache-Control", "no-store")
	c.String(http.StatusRequestEntityTooLarge, mcpOversizeBody)
}

// writeChallenge 只生效一次：写 403 + no-store + 挑战头 +
// {"error":"insufficient_scope"}。
func (w *mcpScopeChallengeWriter) writeChallenge() {
	if w.override {
		return
	}
	w.override = true
	w.headerDone = true
	header := w.ResponseWriter.Header()
	header.Del("Content-Type")
	header.Set("Content-Type", "application/json")
	// SDK 可能已按自己的错误体填过长度，换成挑战体后必须清掉。
	header.Del("Content-Length")
	header.Set("Cache-Control", "no-store")
	if w.challenge != nil {
		if challenge := w.challenge(); challenge != "" {
			header.Set("WWW-Authenticate", challenge)
		}
	}
	w.ResponseWriter.WriteHeader(http.StatusForbidden)
	_, _ = w.ResponseWriter.Write([]byte(`{"error":"insufficient_scope"}`))
}

// peekJSONBatchArray 判断 POST 请求体是否是 JSON 数组（批处理）：只看到首个
// 非空白字符为止（用 Peek 而不是 Read，不消耗首字节），不预读整个请求体。
func peekJSONBatchArray(body io.ReadCloser) (bool, io.ReadCloser, error) {
	if body == nil {
		return false, body, nil
	}
	reader := bufio.NewReader(body)
	wrapped := func() io.ReadCloser { return &readCloser{Reader: reader, Closer: body} }
	for {
		peeked, err := reader.Peek(1)
		if err != nil {
			if err == io.EOF {
				return false, wrapped(), nil
			}
			return false, wrapped(), err
		}
		switch peeked[0] {
		case ' ', '\t', '\r', '\n':
			// 丢弃前导空白：对 JSON 解析无影响，保持只前进而非缓冲全量。
			if _, err := reader.Discard(1); err != nil {
				return false, wrapped(), err
			}
			continue
		case '[':
			return true, wrapped(), nil
		default:
			return false, wrapped(), nil
		}
	}
}

// readCloser 把「已缓冲的 reader + 原始 Closer」重新拼成请求体。
type readCloser struct {
	io.Reader
	io.Closer
}
