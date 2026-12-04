package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/godbobo/fast_ship/server/internal/config"
	"github.com/godbobo/fast_ship/server/internal/service"
)

// MCP 协议端点的跨域来源控制（INT-245）。
//
// 这些端点（/mcp、两份 protected-resource 元数据、授权服务器元数据、
// /oauth/register、/oauth/token）是给 MCP 客户端与浏览器里的 MCP 客户端
// 调用的协议面，不套站内 REST 的全局 `Access-Control-Allow-Origin: *`：
// 允许来源只有部署公开基址（public_url 的 origin）与
// server.mcp_allowed_origins 两条来源，绝不从请求 Host 或转发头推断。
//
// 行为约定：
//   - 没有 Origin 的原生客户端（CLI、Pi 等）照常通过，不做任何跨域处理；
//   - Origin 重复、为 `null`、非法或不在允许集合内 → 在 Bearer 鉴权之前
//     直接 403；
//   - 合法预检（OPTIONS + Access-Control-Request-Method）在 Bearer 之前
//     返回 204，只开放该路由真正支持的方法与固定请求头白名单，精确回显
//     Origin，不用 `*`、不开 credentials；
//   - 实际响应带 `Vary: Origin` 并暴露 WWW-Authenticate，浏览器里的客户端
//     才读得到 401/403 的授权挑战。

// MCPCORSAllowedHeaders 是预检允许的请求头白名单：协议必需的头加上 MCP
// 新版协议的三个调用头。未使用的 Mcp-Param-* 不声明。
var MCPCORSAllowedHeaders = []string{
	"Accept",
	"Authorization",
	"Content-Type",
	"MCP-Protocol-Version",
	"Mcp-Method",
	"Mcp-Name",
}

// mcpCORSMaxAge 预检结果的缓存时长（秒）。
const mcpCORSMaxAge = "600"

// MCPOriginCORS 为一条 MCP/OAuth 协议路由安装来源校验与跨域响应头。
// methods 是该路由实际支持的方法集合（预检只放行这些方法）。
func MCPOriginCORS(oauthService *service.OAuthService, allowedOrigins []string, methods ...string) gin.HandlerFunc {
	// Load 已校验过配置；这里再归一化一次，异常条目直接忽略（不会放行任何
	// 来源），不让一个坏条目把整个协议面变成 500。
	staticOrigins, err := config.NormalizedMCPAllowedOrigins(allowedOrigins)
	if err != nil {
		staticOrigins = nil
	}
	allowedMethodList := append([]string(nil), methods...)
	allowedHeaders := append([]string(nil), MCPCORSAllowedHeaders...)
	allowMethodsHeader := strings.Join(allowedMethodList, ", ")
	allowHeadersHeader := strings.Join(allowedHeaders, ", ")

	return func(c *gin.Context) {
		req := c.Request
		values := req.Header.Values("Origin")
		if len(values) == 0 {
			c.Next()
			return
		}
		// 多个 Origin 头或单头里的逗号列表都是畸形请求：来源不唯一就没有
		// 可回显的确切 origin，按拒绝处理。
		if len(values) > 1 || strings.Contains(values[0], ",") {
			mcpCORSReject(c, "Origin 头重复")
			return
		}
		origin, ok := config.ParseRequestOrigin(values[0])
		if !ok {
			mcpCORSReject(c, "Origin 非法")
			return
		}
		if !mcpOriginAllowed(origin, oauthService, staticOrigins, req) {
			mcpCORSReject(c, "来源未在允许列表内")
			return
		}

		isPreflight := req.Method == http.MethodOptions && req.Header.Get("Access-Control-Request-Method") != ""
		if isPreflight {
			// 先校验再写跨域授权头：被拒的预检不回显 Origin，浏览器拿不到可用
			// 的跨域授权。
			if !mcpCORSMethodAllowed(req.Header.Get("Access-Control-Request-Method"), allowedMethodList) {
				mcpCORSReject(c, "预检方法未被该路由支持")
				return
			}
			if !mcpCORSHeadersAllowed(req.Header.Values("Access-Control-Request-Headers"), allowedHeaders) {
				mcpCORSReject(c, "预检请求头不在白名单内")
				return
			}
		}

		header := c.Writer.Header()
		header.Add("Vary", "Origin")
		header.Set("Access-Control-Allow-Origin", origin)

		if isPreflight {
			header.Add("Vary", "Access-Control-Request-Method")
			header.Add("Vary", "Access-Control-Request-Headers")
			header.Set("Access-Control-Allow-Methods", allowMethodsHeader)
			header.Set("Access-Control-Allow-Headers", allowHeadersHeader)
			header.Set("Access-Control-Max-Age", mcpCORSMaxAge)
			c.Status(http.StatusNoContent)
			c.Abort()
			return
		}

		// 实际请求：暴露 WWW-Authenticate，浏览器里的客户端才能读到
		// insufficient_scope / invalid_token 挑战。
		header.Set("Access-Control-Expose-Headers", "WWW-Authenticate")
		c.Next()
	}
}

// mcpOriginAllowed 判定 origin 是否在允许集合内：公开基址的 origin（按请求
// 现取 DeploymentSettingsService 生效值）+ 配置里的静态来源。
func mcpOriginAllowed(origin string, oauthService *service.OAuthService, staticOrigins []string, req *http.Request) bool {
	if oauthService != nil {
		if publicOrigin, ok := config.OriginOfURL(oauthService.BaseURL(req.Context())); ok && publicOrigin == origin {
			return true
		}
	}
	for _, allowed := range staticOrigins {
		if allowed == origin {
			return true
		}
	}
	return false
}

// mcpCORSMethodAllowed 判定预检请求的方法是否属于该路由（大小写不敏感）。
func mcpCORSMethodAllowed(requested string, allowed []string) bool {
	requested = strings.ToUpper(strings.TrimSpace(requested))
	if requested == "" {
		return false
	}
	for _, method := range allowed {
		if strings.ToUpper(method) == requested {
			return true
		}
	}
	return false
}

// mcpCORSHeadersAllowed 判定预检声明的请求头是否全部在白名单内。
func mcpCORSHeadersAllowed(headerValues []string, allowed []string) bool {
	allowedSet := make(map[string]bool, len(allowed))
	for _, h := range allowed {
		allowedSet[strings.ToLower(h)] = true
	}
	for _, value := range headerValues {
		for _, name := range strings.Split(value, ",") {
			name = strings.ToLower(strings.TrimSpace(name))
			if name == "" {
				continue
			}
			if !allowedSet[name] {
				return false
			}
		}
	}
	return true
}

// mcpCORSReject 拒绝来源/预检：不回显 Origin、不写任何 Access-Control-Allow-*，
// 浏览器拿不到可用的跨域授权。
func mcpCORSReject(c *gin.Context, reason string) {
	c.Writer.Header().Add("Vary", "Origin")
	c.Writer.Header().Set("Cache-Control", "no-store")
	c.String(http.StatusForbidden, "Forbidden: %s", reason)
	c.Abort()
}
