package main

import (
	"bytes"
	"os"
	"testing"
)

// TestGeneratedAPIDocUpToDate 重新渲染 docs/api.md 并逐字节比对，
// 防止改了 api/openapi.yaml 后忘了跑 make api-docs——REST 参考文档是
// CI/自动化消费方构造请求的依据，过期比缺失更糟。
func TestGeneratedAPIDocUpToDate(t *testing.T) {
	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	generated, err := render(raw)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	checkedIn, err := os.ReadFile("../../../docs/api.md")
	if err != nil {
		t.Fatalf("read checked-in docs/api.md: %v", err)
	}
	if !bytes.Equal([]byte(generated), checkedIn) {
		t.Fatal("docs/api.md is stale; run `make api-docs` (or `cd server && go run ./cmd/apidocgen`) and commit the result")
	}
}
