package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/godbobo/fast_ship/server/internal/config"
)

// 授权/登录页的防嵌入与不缓存头（INT-245 B4）：只作用于
// `/oauth/authorize`、`/oauth/consent` 与 `/login` 的 HTML，其余站内页面
// 的响应头不变。
func TestAuthPagesCarryFrameGuards(t *testing.T) {
	webDistDir := t.TempDir()
	indexHTML := []byte("<!doctype html><html><body><div id=\"root\"></div></body></html>")
	if err := os.WriteFile(filepath.Join(webDistDir, "index.html"), indexHTML, 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	env := setupRouterTestEnv(t, func(cfg *config.Config) {
		cfg.Server.WebDistDir = webDistDir
	})

	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		return rec
	}

	for _, path := range []string{
		"/oauth/authorize?client_id=x&redirect_uri=" + url.QueryEscape("https://client.example.com/cb"),
		"/oauth/consent?state=abc",
	} {
		rec := get(path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 应返回 SPA HTML，得到 %d", path, rec.Code)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'none'" {
			t.Fatalf("%s CSP 错误: %q", path, got)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
			t.Fatalf("%s X-Frame-Options 错误: %q", path, got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s 带授权上下文应 no-store，得到 %q", path, got)
		}
	}

	// 登录页：始终防嵌入；带授权回跳（?next=/oauth/authorize…）时不缓存。
	login := get("/login")
	if login.Code != http.StatusOK {
		t.Fatalf("/login 应 200，得到 %d", login.Code)
	}
	if got := login.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'none'" {
		t.Fatalf("/login CSP 错误: %q", got)
	}
	if got := login.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("/login X-Frame-Options 错误: %q", got)
	}
	if got := login.Header().Get("Cache-Control"); got != "" {
		t.Fatalf("普通登录页不应强制 no-store，得到 %q", got)
	}

	next := url.QueryEscape("/oauth/authorize?client_id=x&code_challenge=y")
	loginWithNext := get("/login?next=" + next)
	if got := loginWithNext.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("授权上下文的登录页应 no-store，得到 %q", got)
	}
	if got := loginWithNext.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("授权上下文的登录页仍应防嵌入，得到 %q", got)
	}

	// 其他站内页面不改：无 CSP / X-Frame-Options / no-store。
	for _, path := range []string{"/", "/dashboard", "/projects/123"} {
		rec := get(path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 应 200，得到 %d", path, rec.Code)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != "" {
			t.Fatalf("%s 不应加 CSP，得到 %q", path, got)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "" {
			t.Fatalf("%s 不应加 X-Frame-Options，得到 %q", path, got)
		}
		if got := rec.Header().Get("Cache-Control"); got == "no-store" {
			t.Fatalf("%s 不应强制 no-store", path)
		}
	}
}

// 保留既有 CSP 的其他指令：只补 frame-ancestors。
func TestSetFrameGuardHeadersPreservesCSP(t *testing.T) {
	header := http.Header{}
	header.Set("Content-Security-Policy", "default-src 'self'")
	setFrameGuardHeaders(header)
	if got := header.Get("Content-Security-Policy"); got != "default-src 'self'; frame-ancestors 'none'" {
		t.Fatalf("应在既有 CSP 后追加 frame-ancestors，得到 %q", got)
	}
	if got := header.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options 错误: %q", got)
	}

	already := http.Header{}
	already.Set("Content-Security-Policy", "frame-ancestors 'self'")
	setFrameGuardHeaders(already)
	if got := already.Get("Content-Security-Policy"); got != "frame-ancestors 'self'" {
		t.Fatalf("已有 frame-ancestors 时不应改写，得到 %q", got)
	}
}
