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
}

// NewMCPHandler 构造 /mcp 端点；svc.NewServer 作为 per-request server factory。
func NewMCPHandler(svc *service.MCPService, oauthService *service.OAuthService) *MCPHandler {
	handler := &MCPHandler{oauthService: oauthService}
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
		// 挑战响应已经写出，丢弃 SDK 的工具错误体。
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
