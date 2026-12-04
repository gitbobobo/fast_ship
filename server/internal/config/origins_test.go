package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MCP/OAuth 协议端点的允许来源（INT-245）：只接受纯 origin，http 仅限回环
// 地址，规范化后用于与浏览器 Origin 精确比较。
func TestNormalizeOrigin(t *testing.T) {
	valid := map[string]string{
		"https://app.example.com":       "https://app.example.com",
		"HTTPS://App.Example.COM":       "https://app.example.com",
		"https://app.example.com:443":   "https://app.example.com",
		"https://app.example.com:8443":  "https://app.example.com:8443",
		"http://localhost:5173":         "http://localhost:5173",
		"http://127.0.0.1":              "http://127.0.0.1",
		"http://127.0.0.1:80":           "http://127.0.0.1",
		"http://[::1]:5088":             "http://[::1]:5088",
		"  https://app.example.com  ":   "https://app.example.com",
		"https://xn--fsq.example.com":   "https://xn--fsq.example.com",
		"https://app.example.com:65535": "https://app.example.com:65535",
		"http://localhost":              "http://localhost",
		"https://app.example.com:80":    "https://app.example.com:80",
	}
	for raw, want := range valid {
		got, err := NormalizeOrigin(raw)
		if err != nil {
			t.Fatalf("NormalizeOrigin(%q) 应通过，got %v", raw, err)
		}
		if got != want {
			t.Fatalf("NormalizeOrigin(%q) = %q, want %q", raw, got, want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"app.example.com",                   // 缺 scheme
		"https://",                          // 缺 host
		"ftp://app.example.com",             // 非 http(s)
		"https://app.example.com/",          // 带路径（尾部斜杠）
		"https://app.example.com/app",       // 带路径前缀
		"https://app.example.com?x=1",       // query
		"https://app.example.com#frag",      // fragment
		"https://app.example.com#",          // 空 fragment 分隔符同样不是 origin
		"https://user:pass@app.example.com", // 用户信息
		"https://user@app.example.com",      // 用户信息
		"https://*.example.com",             // 通配符
		"*",                                 // 通配符
		"http://app.example.com",            // 非回环地址不给 http
		"http://192.168.1.10:8080",          // 同上（内网 IP 也不行）
		"http://[::2]:80",                   // 非回环 IPv6
		"https://app.example.com:abc",       // 非法端口
		"https://app.example.com:",          // 空端口
		"https://app.example.com.",          // 尾点（与浏览器 Origin 永不相等）
		"https://app.example.com:0443",      // 端口前导零
	}
	for _, raw := range invalid {
		if got, err := NormalizeOrigin(raw); err == nil {
			t.Fatalf("NormalizeOrigin(%q) 应报错，got %q", raw, got)
		}
	}
}

// 部署公开基址可能带路径前缀：派生允许来源时只取 origin，不影响 public_url
// 本身的语义。
func TestOriginOfURL(t *testing.T) {
	cases := map[string]string{
		"https://fs.example.com":             "https://fs.example.com",
		"https://fs.example.com/":            "https://fs.example.com",
		"https://fs.example.com/fastship":    "https://fs.example.com",
		"https://fs.example.com:8443/prefix": "https://fs.example.com:8443",
		"http://127.0.0.1:5088":              "http://127.0.0.1:5088",
	}
	for raw, want := range cases {
		got, ok := OriginOfURL(raw)
		if !ok || got != want {
			t.Fatalf("OriginOfURL(%q) = (%q, %v), want %q", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "fs.example.com", "https://", "mailto:a@b", "https://user@fs.example.com"} {
		if got, ok := OriginOfURL(raw); ok {
			t.Fatalf("OriginOfURL(%q) 应失败，got %q", raw, got)
		}
	}
}

// 请求 Origin 只接受 scheme://host[:port]，`null` 与任何变形都不放行。
func TestParseRequestOrigin(t *testing.T) {
	cases := map[string]string{
		"https://fs.example.com":     "https://fs.example.com",
		"HTTPS://FS.EXAMPLE.COM":     "https://fs.example.com",
		"https://fs.example.com:443": "https://fs.example.com",
		"http://localhost:5173":      "http://localhost:5173",
		"http://127.0.0.1:5088":      "http://127.0.0.1:5088",
	}
	for raw, want := range cases {
		got, ok := ParseRequestOrigin(raw)
		if !ok || got != want {
			t.Fatalf("ParseRequestOrigin(%q) = (%q, %v), want %q", raw, got, ok, want)
		}
	}
	for _, raw := range []string{
		"",
		"null",
		"NULL",
		"https://fs.example.com/app",
		"https://fs.example.com?x=1",
		"https://fs.example.com#f",
		"https://fs.example.com#",
		"https://user@fs.example.com",
		"fs.example.com",
		"https://fs.example.com:",
	} {
		if got, ok := ParseRequestOrigin(raw); ok {
			t.Fatalf("ParseRequestOrigin(%q) 应失败，got %q", raw, got)
		}
	}
}

func writeServerOriginConfig(t *testing.T, origins string) string {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	body := baseConfigYAML
	if origins != "" {
		// baseConfigYAML 已有 server 段：在其中插入，避免重复键。
		body = strings.Replace(body, "  web_dist_dir: \"\"\n",
			"  web_dist_dir: \"\"\n  mcp_allowed_origins: ["+origins+"]\n", 1)
	}
	if err := os.WriteFile(configPath, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return configPath
}

func TestLoadMCPAllowedOrigins(t *testing.T) {
	// 段落缺失（或空列表）时默认空：不额外放行任何浏览器来源。
	cfg, err := Load(writeServerOriginConfig(t, ""))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Server.MCPAllowedOrigins) != 0 {
		t.Fatalf("默认应为空，got %v", cfg.Server.MCPAllowedOrigins)
	}

	cfg, err = Load(writeServerOriginConfig(t, `"https://app.example.com", "http://localhost:5173"`))
	if err != nil {
		t.Fatalf("load with origins: %v", err)
	}
	if len(cfg.Server.MCPAllowedOrigins) != 2 ||
		cfg.Server.MCPAllowedOrigins[0] != "https://app.example.com" ||
		cfg.Server.MCPAllowedOrigins[1] != "http://localhost:5173" {
		t.Fatalf("mcp_allowed_origins = %v", cfg.Server.MCPAllowedOrigins)
	}

	// 环境变量逗号分隔（viper 的 StringToSlice 钩子）。
	t.Setenv("FAST_SHIP_SERVER_MCP_ALLOWED_ORIGINS", "https://a.example.com,http://127.0.0.1:3000")
	cfg, err = Load(writeServerOriginConfig(t, ""))
	if err != nil {
		t.Fatalf("load from env: %v", err)
	}
	if len(cfg.Server.MCPAllowedOrigins) != 2 ||
		cfg.Server.MCPAllowedOrigins[0] != "https://a.example.com" ||
		cfg.Server.MCPAllowedOrigins[1] != "http://127.0.0.1:3000" {
		t.Fatalf("env mcp_allowed_origins = %v", cfg.Server.MCPAllowedOrigins)
	}
}

// 坏配置启动即报错：这些写法永远匹配不上浏览器 Origin，静默接受等于没配。
func TestLoadMCPAllowedOriginsValidation(t *testing.T) {
	for _, entry := range []string{
		`"http://app.example.com"`,       // 非回环地址必须 https
		`"https://app.example.com/path"`, // 带路径
		`"https://app.example.com/"`,     // 尾部斜杠也是路径
		`"https://*.example.com"`,        // 通配符
		`"https://user@app.example.com"`, // 用户信息
		`"https://app.example.com?x=1"`,  // query
		`"https://app.example.com#f"`,    // fragment
		`"https://app.example.com#"`,     // 空 fragment 分隔符
		`"https://app.example.com."`,     // 尾点
		`"app.example.com"`,              // 缺 scheme
		`"ftp://app.example.com"`,        // 非 http(s)
	} {
		if _, err := Load(writeServerOriginConfig(t, entry)); err == nil {
			t.Fatalf("entry %s 应被拒绝，Load 却成功了", entry)
		}
	}

	for _, entry := range []string{
		`"https://app.example.com"`,
		`"http://localhost:5173"`,
		`"http://127.0.0.1:5088"`,
		`"http://[::1]:5088"`,
		`""`, // 空段丢弃
	} {
		if _, err := Load(writeServerOriginConfig(t, entry)); err != nil {
			t.Fatalf("entry %s 应通过校验，got %v", entry, err)
		}
	}
}
