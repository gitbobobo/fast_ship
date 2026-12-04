package service

import (
	"context"
	"sort"
	"strings"
	"sync"
)

// MCP scope 不足的类型化错误与按请求记录（INT-245）。
//
// 工具层只区分两种失败：普通工具失败（参数、业务、服务错误，保持 SDK 的
// `isError` 语义）与真实的 OAuth scope 不足。后者必须是可识别的类型，并由
// HTTP 适配层在写出 SDK JSON 之前改写成 403 + `insufficient_scope` 挑战，
// 不能靠文案猜。

// MCPInsufficientScopeError 表示调用所需的 OAuth scope 未被当前访问令牌授予。
// 只在已经确认用户对目标项目有访问权之后产生（不泄露归属）。
type MCPInsufficientScopeError struct {
	// RequiredScope 是本次调用所需的 scope（project:<uuid>:read|write）。
	RequiredScope string
	// ChallengeScope 是挑战里回给客户端的 scope 串：本令牌中用户仍可访问的
	// 项目 scope 与本次所需 scope 的并集（同项目 write 覆盖 read，去重排序）。
	ChallengeScope string
}

func (e *MCPInsufficientScopeError) Error() string {
	return "缺少 scope " + e.RequiredScope
}

// MCPToolErrorRecorder 按请求记录工具层判定的 scope 不足。工具调用与 HTTP
// 写出在同一请求里串行发生，记录加锁只是为了并发调用不产生数据竞争。
type MCPToolErrorRecorder struct {
	mu           sync.Mutex
	insufficient *MCPInsufficientScopeError
}

// Record 记录一次 scope 不足（同一请求多次出现时以第一次为准）。
func (r *MCPToolErrorRecorder) Record(err *MCPInsufficientScopeError) {
	if r == nil || err == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.insufficient == nil {
		r.insufficient = err
	}
}

// Insufficient 返回本请求记录的 scope 不足；没有则返回 nil。
func (r *MCPToolErrorRecorder) Insufficient() *MCPInsufficientScopeError {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.insufficient
}

type mcpToolErrorKey struct{}

// ContextWithMCPToolErrors 把本请求的 scope 错误记录器注入请求 context；
// /mcp handler 在交给 SDK 之前调用，per-request server factory 取出后交给
// 工具层。
func ContextWithMCPToolErrors(ctx context.Context, rec *MCPToolErrorRecorder) context.Context {
	return context.WithValue(ctx, mcpToolErrorKey{}, rec)
}

// MCPToolErrorsFromContext 取出本请求的 scope 错误记录器；没有时返回 nil。
func MCPToolErrorsFromContext(ctx context.Context) *MCPToolErrorRecorder {
	rec, _ := ctx.Value(mcpToolErrorKey{}).(*MCPToolErrorRecorder)
	return rec
}

// mcpRequiredScope 返回一次工具调用所需的 scope 串。
func mcpRequiredScope(projectID string, write bool) string {
	if write {
		return "project:" + projectID + ":write"
	}
	return "project:" + projectID + ":read"
}

// buildMCPChallengeScope 计算 insufficient_scope 挑战里的 scope 串：
// 令牌中用户仍可访问的项目 scope 与本次所需 scope 的并集。同项目的 write
// 覆盖 read，结果去重排序，便于客户端比较与展示。
func buildMCPChallengeScope(tokenScopes string, accessible map[string]bool, required string) string {
	levels := make(map[string]string)
	merge := func(scope string) {
		projectID, level, ok := splitProjectScope(scope)
		if !ok {
			return
		}
		if current, seen := levels[projectID]; !seen || (current == "read" && level == "write") {
			levels[projectID] = level
		}
	}
	for _, scope := range strings.Fields(tokenScopes) {
		projectID, _, ok := splitProjectScope(scope)
		if !ok || !accessible[projectID] {
			continue
		}
		merge(scope)
	}
	merge(required)

	scopes := make([]string, 0, len(levels))
	for projectID, level := range levels {
		scopes = append(scopes, "project:"+projectID+":"+level)
	}
	sort.Strings(scopes)
	return strings.Join(scopes, " ")
}

// splitProjectScope 拆解 `project:<uuid>:read|write`；其他形态（含占位符、
// 未来新增的 scope 族）一律不参与挑战计算。
func splitProjectScope(scope string) (projectID, level string, ok bool) {
	parts := strings.Split(scope, ":")
	if len(parts) != 3 || parts[0] != "project" || parts[1] == "" {
		return "", "", false
	}
	if parts[2] != "read" && parts[2] != "write" {
		return "", "", false
	}
	return parts[1], parts[2], true
}
