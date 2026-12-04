package config

import (
	"fmt"
	"net/url"
	"strings"
)

// Origin 归一化（INT-245）：MCP/OAuth 协议端点的跨域来源是「允许来源」固定的
// 白名单，来源只从部署公开基址与 server.mcp_allowed_origins 取，绝不从请求的
// Host 或转发头推断。浏览器送来的 Origin 与实际允许来源都先归一到
// `scheme://host[:port]` 再按字符串比较：scheme 与 host 小写、默认端口
// （http:80 / https:443）省略，因此 `HTTPS://App.Example.com:443` 与
// `https://app.example.com` 视为同一来源。

// NormalizeOrigin 校验并归一化一条允许来源配置。只接受纯粹的 origin：
// 携带用户信息、路径（含尾部 `/`）、query、fragment、通配符或非 http(s)
// scheme 的写法一律报错——这些写法永远匹配不上浏览器送来的 Origin，静默
// 接受等于配置了却不起作用。http 只允许回环地址（本地开发），其余必须
// https。
func NormalizeOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("来源不能为空")
	}
	if strings.Contains(trimmed, "*") {
		return "", fmt.Errorf("不支持通配符，请逐条列出确切来源")
	}
	// 空的 fragment 分隔符（`https://a.example#`）解析后 Fragment 为空，靠字段
	// 检查看不出来，但浏览器发来的 Origin 永远不带 `#`，这种写法必然匹配不上。
	if strings.Contains(trimmed, "#") {
		return "", fmt.Errorf("不得含 fragment")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("不是合法 URL: %v", err)
	}
	if u.Opaque != "" || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("必须是带 scheme 与主机的绝对 origin（如 https://app.example.com）")
	}
	if u.User != nil {
		return "", fmt.Errorf("不得含用户信息")
	}
	if u.Path != "" {
		return "", fmt.Errorf("不得含路径（包括尾部斜杠）")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", fmt.Errorf("不得含 query")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return "", fmt.Errorf("不得含 fragment")
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("端口为空")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("scheme 只支持 http / https，当前 %q", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.ContainsAny(host, " \t\r\n") {
		return "", fmt.Errorf("主机名非法")
	}
	// 尾点（`https://app.example.com.`）与带前导零的端口（`:0443`）都与浏览器
	// 送来的 Origin 字面不同，写进白名单永远不会命中：直接拒绝，不让配置
	// 悄悄失效。
	if strings.HasSuffix(host, ".") {
		return "", fmt.Errorf("主机名不得以点结尾")
	}
	if port := u.Port(); len(port) > 1 && port[0] == '0' {
		return "", fmt.Errorf("端口不得带前导零")
	}
	if scheme == "http" && !isLoopbackOriginHost(host) {
		return "", fmt.Errorf("http 只允许回环地址（localhost / 127.0.0.1 / [::1]），其他来源必须用 https")
	}
	return canonicalOrigin(scheme, u.Host), nil
}

// OriginOfURL 从任意绝对 URL 取归一化 origin（忽略路径、query 与 fragment），
// 供部署公开基址（public_url 允许带路径前缀）派生允许来源；host 缺失或
// scheme 不是 http(s) 时返回 false，调用方按「没有可放行的公开源」处理。
func OriginOfURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Opaque != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	if strings.ToLower(u.Hostname()) == "" {
		return "", false
	}
	return canonicalOrigin(scheme, u.Host), true
}

// ParseRequestOrigin 归一化请求里的 Origin 头：浏览器送来的 Origin 是
// `scheme://host[:port]` 或字符串 `null`；后者以及带路径、用户信息、
// query、fragment 的变形一律拒绝（返回 false），空串表示没有 Origin。
func ParseRequestOrigin(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if strings.EqualFold(trimmed, "null") {
		return "", false
	}
	if strings.Contains(trimmed, "#") {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return "", false
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	return canonicalOrigin(scheme, u.Host), true
}

// canonicalOrigin 把 scheme 与已经小写化的 host[:port] 拼成规范 origin，
// 省略默认端口。
func canonicalOrigin(scheme, host string) string {
	host = strings.ToLower(host)
	port := ""
	hostname := host
	if idx := strings.LastIndex(host, ":"); idx >= 0 && !strings.HasSuffix(host, "]") {
		// host 不含方括号结尾时冒号后是端口；url.URL.Host 保证 IPv6 形如
		// `[::1]:443`，其中最后一个冒号仍是端口分隔符。
		port = host[idx+1:]
		hostname = host[:idx]
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		host = hostname
	}
	return scheme + "://" + host
}

// isLoopbackOriginHost 判定 http origin 是否指向本机回环地址。只认部署文档
// 写明的三种字面量，不用「任意 loopback IP」放宽（127.0.0.2、IPv4 映射的
// IPv6 等写法不应让配置悄悄生效）。
func isLoopbackOriginHost(host string) bool {
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

// NormalizedMCPAllowedOrigins 返回归一化后的允许来源列表（忽略空段），
// 调用方只需比较集合。Load 已经校验过每一条，这里的错误在正常启动路径上
// 不会出现；返回错误而不是 panic，测试与嵌入式调用都能看到原因。
func NormalizedMCPAllowedOrigins(origins []string) ([]string, error) {
	out := make([]string, 0, len(origins))
	for i, raw := range origins {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		normalized, err := NormalizeOrigin(raw)
		if err != nil {
			return nil, fmt.Errorf("server.mcp_allowed_origins[%d] %q 非法: %w", i, raw, err)
		}
		out = append(out, normalized)
	}
	return out, nil
}

// validate 启动期拒绝非法允许来源：坏配置在启动时就报错，而不是等到浏览器
// 预检失败再排查。
func (c ServerConfig) validate() error {
	_, err := NormalizedMCPAllowedOrigins(c.MCPAllowedOrigins)
	return err
}
