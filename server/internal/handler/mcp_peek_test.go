package handler

import (
	"io"
	"strings"
	"testing"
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
