package handler

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// peekJSONBatchArray 只根据首个非空白字符判断请求体是否是 JSON-RPC 批处理
// 数组，并且不消耗请求体（前导空白除外）。
func TestPeekJSONBatchArray(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		batch bool
		// rest 是判定后仍能读到的请求体（前导空白允许被丢掉）。
		rest string
	}{
		{"数组", `[{"jsonrpc":"2.0"}]`, true, `[{"jsonrpc":"2.0"}]`},
		{"空数组", `[]`, true, `[]`},
		{"前导空白后的数组", "\n\t  [ {\"jsonrpc\":\"2.0\"} ]", true, `[ {"jsonrpc":"2.0"} ]`},
		{"单条对象", `{"jsonrpc":"2.0","id":1}`, false, `{"jsonrpc":"2.0","id":1}`},
		{"前导空白后的对象", "  \r\n{\"jsonrpc\":\"2.0\"}", false, `{"jsonrpc":"2.0"}`},
		{"非 JSON", `not json`, false, `not json`},
		{"空体", ``, false, ``},
		{"只有空白", "  \n\t ", false, ``},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			batch, body, err := peekJSONBatchArray(io.NopCloser(strings.NewReader(tc.body)))
			if err != nil {
				t.Fatalf("peek: %v", err)
			}
			if batch != tc.batch {
				t.Fatalf("batch = %v, want %v", batch, tc.batch)
			}
			if body == nil {
				t.Fatalf("请求体不应变成 nil")
			}
			rest, err := io.ReadAll(body)
			if err != nil {
				t.Fatalf("read rest: %v", err)
			}
			if string(rest) != tc.rest {
				t.Fatalf("判定后剩余请求体 = %q, want %q", rest, tc.rest)
			}
		})
	}

	// nil 请求体（无 body 的 GET/HEAD 复用同一路径）视为非批处理。
	if batch, body, err := peekJSONBatchArray(nil); batch || body != nil || err != nil {
		t.Fatalf("nil body: batch=%v body=%v err=%v", batch, body, err)
	}
}

// INT-247 审查：上传类工具把文件放进 JSON 的 content_base64，请求体必须在
// 入口封顶。声明了 Content-Length 的超限请求直接 413；没声明的靠
// MaxBytesReader 在读满时中断，内存驻留不随客户端发送量增长。
func TestMCPHandleRejectsOversizedBody(t *testing.T) {
	const maxUploadBytes = 1024
	h := &MCPHandler{maxUploadBytes: maxUploadBytes}
	limit := mcpRequestBodyLimit(maxUploadBytes)
	if limit <= maxUploadBytes {
		t.Fatalf("请求体上限必须容纳 base64 膨胀: %d", limit)
	}

	// 声明的 Content-Length 超限：不读体、直接 413。
	big := strings.NewReader(strings.Repeat("a", int(limit)+1))
	req := httptest.NewRequest(http.MethodPost, "/mcp", big)
	req.ContentLength = int64(limit) + 1
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	h.Handle(c)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超限请求体应 413，得到 %d", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("413 也应带 no-store: %q", rec.Header().Get("Cache-Control"))
	}

	// chunked（无 Content-Length）超限：入口不拦，但读体被封顶——后续读
	// 会拿到 *http.MaxBytesError，而不是一路读进内存。
	chunked := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	chunked.ContentLength = -1
	chunked.Body = io.NopCloser(strings.NewReader(strings.Repeat("a", int(limit)+1)))
	wrapped := http.MaxBytesReader(httptest.NewRecorder(), chunked.Body, limit)
	if _, err := io.ReadAll(wrapped); err == nil {
		t.Fatal("无长度的超限请求体应在读满上限时报错")
	} else {
		var maxBytesErr *http.MaxBytesError
		if !errors.As(err, &maxBytesErr) {
			t.Fatalf("应返回 *http.MaxBytesError，得到 %v", err)
		}
	}

	// 未配置上传上限（0）时不限制，与 REST 上传端点同口径。
	if got := mcpRequestBodyLimit(0); got != 0 {
		t.Fatalf("maxUploadBytes=0 应不限制，得到 %d", got)
	}
}
