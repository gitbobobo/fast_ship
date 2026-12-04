package service

import (
	"sort"
	"strings"
	"testing"
)

// scope 不足的类型化错误、按请求记录与挑战 scope 计算（INT-245 B3）。

func TestMCPCheckScopeReturnsTypedError(t *testing.T) {
	projectID := "0f7c3a10-1111-4222-8333-444455556666"
	readOnly := BuildOAuthScopes([]string{projectID}, false)

	err := mcpCheckScope(readOnly, projectID, true)
	insufficient, ok := err.(*MCPInsufficientScopeError)
	if !ok {
		t.Fatalf("写工具缺 scope 应返回 *MCPInsufficientScopeError，得到 %T", err)
	}
	if insufficient.RequiredScope != "project:"+projectID+":write" {
		t.Fatalf("RequiredScope 错误: %q", insufficient.RequiredScope)
	}

	err = mcpCheckScope(readOnly, "other-project", false)
	insufficient, ok = err.(*MCPInsufficientScopeError)
	if !ok {
		t.Fatalf("读工具缺 scope 应返回 *MCPInsufficientScopeError，得到 %T", err)
	}
	if insufficient.RequiredScope != "project:other-project:read" {
		t.Fatalf("RequiredScope 错误: %q", insufficient.RequiredScope)
	}

	if err := mcpCheckScope(readOnly, projectID, false); err != nil {
		t.Fatalf("读 scope 可读: %v", err)
	}
}

func TestMCPToolErrorRecorderFirstWins(t *testing.T) {
	var nilRecorder *MCPToolErrorRecorder
	nilRecorder.Record(&MCPInsufficientScopeError{})
	if nilRecorder.Insufficient() != nil {
		t.Fatalf("nil 记录器应为空")
	}

	recorder := &MCPToolErrorRecorder{}
	if recorder.Insufficient() != nil {
		t.Fatalf("新记录器应为空")
	}
	first := &MCPInsufficientScopeError{RequiredScope: "project:a:read"}
	recorder.Record(first)
	recorder.Record(&MCPInsufficientScopeError{RequiredScope: "project:b:write"})
	if got := recorder.Insufficient(); got != first {
		t.Fatalf("应保留第一次记录，得到 %+v", got)
	}
}

func TestBuildMCPChallengeScope(t *testing.T) {
	projectA := "0f7c3a10-1111-4222-8333-444455556666"
	projectB := "aaaa3a10-1111-4222-8333-444455556666"
	projectC := "bbbb3a10-1111-4222-8333-444455556666"

	tokenScopes := BuildOAuthScopes([]string{projectA, projectB}, false)
	accessible := map[string]bool{projectA: true, projectB: true}

	// 并集：所需 A:write（同项目 write 覆盖已有的 read）+ 令牌里仍可访问的
	// B:read；去重排序。
	got := buildMCPChallengeScope(tokenScopes, accessible, "project:"+projectA+":write")
	want := []string{"project:" + projectA + ":write", "project:" + projectB + ":read"}
	sort.Strings(want)
	if got != strings.Join(want, " ") {
		t.Fatalf("挑战 scope 错误:\n got %q\nwant %q", got, strings.Join(want, " "))
	}

	// 令牌里有、但用户已无权访问的项目不进挑战。
	tokenScopesWithLost := tokenScopes + " project:" + projectC + ":read"
	accessibleWithoutC := map[string]bool{projectA: true, projectB: true}
	got = buildMCPChallengeScope(tokenScopesWithLost, accessibleWithoutC, "project:"+projectA+":write")
	if strings.Contains(got, projectC) {
		t.Fatalf("不可访问的项目不应进挑战: %q", got)
	}

	// 非 project scope 不参与计算；所需 scope 自身即使不在可访问集合也会出现
	// （调用方已确认访问权）。
	got = buildMCPChallengeScope("", map[string]bool{}, "project:"+projectA+":read")
	if got != "project:"+projectA+":read" {
		t.Fatalf("空令牌应只回所需 scope，得到 %q", got)
	}
	got = buildMCPChallengeScope("openid profile project:"+projectA+":read", accessible, "project:"+projectA+":read")
	if got != "project:"+projectA+":read" {
		t.Fatalf("非 project scope 不应进挑战，得到 %q", got)
	}
}
