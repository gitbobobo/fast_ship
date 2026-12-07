package handler

import (
	"encoding/base64"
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
// 入口封顶。上限与 REST 同源（SDK 的 MaxRequestBodyBytes 统一对
// Content-Length / chunked / HTTP/2 回 413），这里只验证换算与入口快速拒绝。
func TestMCPHandleRejectsOversizedBody(t *testing.T) {
	const maxUploadBytes = 1024
	h := &MCPHandler{maxUploadBytes: maxUploadBytes}
	limit := mcpRequestBodyLimit(maxUploadBytes)
	if limit <= maxUploadBytes {
		t.Fatalf("请求体上限必须容纳 base64 膨胀: %d", limit)
	}

	// 声明的 Content-Length 超限：不读体、直接 413。
	req := httptest.NewRequest(http.MethodPost, "/mcp",
		strings.NewReader(strings.Repeat("a", int(limit)+1)))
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

	// 未配置上传上限（0）时不限制，与 REST 上传端点同口径；交给 SDK 的是
	// 负值（SDK 约定负数关闭限制），不能是 0（0 会让 SDK 用它的 4 MiB 默认）。
	if got := mcpRequestBodyLimit(0); got != 0 {
		t.Fatalf("maxUploadBytes=0 应不限制，得到 %d", got)
	}
	if got := mcpSDKRequestBodyLimit(0); got >= 0 {
		t.Fatalf("未配置上限时交给 SDK 的应是负值，得到 %d", got)
	}
	// 配了上限时，SDK 的上限必须能容纳 base64 膨胀后的完整 body——否则
	// 正好等于上传上限的文件会被 SDK 自己的默认值挡掉。
	if got := mcpSDKRequestBodyLimit(maxUploadBytes); got != limit {
		t.Fatalf("SDK 上限应为换算值 %d，得到 %d", limit, got)
	}
}

// INT-247 第 3 轮审查：请求体上限必须严格覆盖 base64 的精确长度，不靠余量
// 兜底——否则函数一旦被复用或余量调小，恰好等于上传上限的内容会被误拒。
func TestMCPRequestBodyLimitCoversBase64Exactly(t *testing.T) {
	for _, n := range []int64{1, 2, 3, 4, 5, 6, 7, 100, 1023, 1024, 4096, 524288000} {
		encoded := base64.StdEncoding.EncodedLen(int(n))
		limit := mcpRequestBodyLimit(n) - mcpJSONOverheadBytes
		if int64(encoded) > limit {
			t.Fatalf("n=%d 的 base64 长度 %d 超出上限余量 %d（差 %d 字节）",
				n, encoded, limit, int64(encoded)-limit)
		}
	}
}

// INT-247 第 4 轮审查：peekJSONBatchArray 对前导空白逐字节 Discard，发生在
// SDK 的 MaxRequestBodyBytes 生效之前。不先把请求体封顶，chunked 请求发一堆
// 空白就能绕过上限（实测 32 MiB 空白被整段读走、状态码 200）。这里锁住
// 「peek 阶段本身受限」这条不变量。
func TestPeekCannotBypassBodyLimit(t *testing.T) {
	const limit = 1024
	// 远超上限的前导空白 + 一个合法 JSON 头。
	body := strings.Repeat(" ", 4<<20) + `{"jsonrpc":"2.0"}`
	rec := httptest.NewRecorder()
	counting := &countingReadCloser{ReadCloser: io.NopCloser(strings.NewReader(body))}

	_, _, err := peekJSONBatchArray(mcpPeekBody(rec, counting, limit))
	if err == nil {
		t.Fatalf("peek 读满上限应报错，实际读走 %d 字节", counting.n)
	}
	if !isBodyTooLarge(err) {
		t.Fatalf("应识别为触顶错误（据此回 413），得到 %v", err)
	}
	// 读取量必须停在上限附近，不能把整段前导空白读走。
	if counting.n > limit+64 {
		t.Fatalf("peek 读走 %d 字节，超过上限 %d", counting.n, limit)
	}

	// limit<=0 时不封顶（与 REST 不限制同口径），body 原样透传。
	plain := io.NopCloser(strings.NewReader(`{}`))
	if got := mcpPeekBody(rec, plain, 0); got != io.ReadCloser(plain) {
		t.Fatal("limit=0 时应原样返回 body")
	}
}

type countingReadCloser struct {
	io.ReadCloser
	n int64
}

func (r *countingReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.n += int64(n)
	return n, err
}
