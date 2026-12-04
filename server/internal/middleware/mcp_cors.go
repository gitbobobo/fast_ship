package middleware

import (
	"log/slog"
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
//   - 合法预检（OPTIONS + Origin + Access-Control-Request-Method）在 Bearer
//     之前返回 204，只开放该路由真正支持的方法与固定请求头白名单，精确回显
//     Origin，不用 `*`、不开 credentials；
//   - 不是预检的 OPTIONS 回 404（与注册预检路由之前一致），不送进协议处理；
//   - 每个响应都带 `Vary: Origin`（OPTIONS 另带预检两项），实际响应暴露
//     WWW-Authenticate，浏览器里的客户端
//     才读得到 401/403 的授权挑战。

// MCPProtocolRoute 是一条由 MCPOriginCORS 接管跨域的协议路由。Methods 是该
// 路由实际支持的方法，也是预检唯一能放行的集合。
type MCPProtocolRoute struct {
	Path    string
	Methods []string
	// AnyMethod 表示该路径对所有方法注册：其余方法交给协议处理器自己回答
	//（/mcp 的 GET/DELETE 由 SDK 回 405 + Allow: POST）。
	AnyMethod bool
}

// MCPProtocolRoutes 是协议路由的唯一清单：路由注册与 IsMCPCORSPath 都从这里
// 派生。新增协议端点只加一条，不会出现「注册了路由却忘了跳过全局 `*` CORS」。
var MCPProtocolRoutes = []MCPProtocolRoute{
	{Path: "/.well-known/oauth-protected-resource", Methods: []string{http.MethodGet}},
	{Path: "/.well-known/oauth-protected-resource/mcp", Methods: []string{http.MethodGet}},
	{Path: "/.well-known/oauth-authorization-server", Methods: []string{http.MethodGet}},
	{Path: "/oauth/authorize", Methods: []string{http.MethodGet}},
	{Path: "/oauth/deny", Methods: []string{http.MethodGet}},
	{Path: "/oauth/register", Methods: []string{http.MethodPost}},
	{Path: "/oauth/token", Methods: []string{http.MethodPost}},
	{Path: "/mcp", Methods: []string{http.MethodPost}, AnyMethod: true},
}

// mcpProtectedResourcePathPrefix 是 RFC 9728 §3.1 的路径变体前缀：资源带路径
// 时 well-known 之后跟着资源路径。前缀下将来新增的变体同样不能落回全局 `*`。
const mcpProtectedResourcePathPrefix = "/.well-known/oauth-protected-resource/"

// IsMCPCORSPath 报告路径是否由 MCPOriginCORS 自行处理跨域（全局 CORS 据此
// 跳过）。与路由注册共用 MCPProtocolRoutes，两边不会漂移。
func IsMCPCORSPath(requestPath string) bool {
	for _, route := range MCPProtocolRoutes {
		if route.Path == requestPath {
			return true
		}
	}
	return strings.HasPrefix(requestPath, mcpProtectedResourcePathPrefix)
}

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
		// fail closed：坏条目不放行任何来源，但要留痕——否则嵌入式调用或绕过
		// Load 的构造方式会表现成「配了来源却全被 403」。
		slog.Warn("server.mcp_allowed_origins 校验失败，协议端点只放行 public_url 来源", "error", err)
		staticOrigins = nil
	}
	allowedMethodList := append([]string(nil), methods...)
	allowedHeaders := append([]string(nil), MCPCORSAllowedHeaders...)
	allowMethodsHeader := strings.Join(allowedMethodList, ", ")
	allowHeadersHeader := strings.Join(allowedHeaders, ", ")

	return func(c *gin.Context) {
		req := c.Request
		// 同一 URL 的响应取决于是否带 Origin（OPTIONS 还取决于预检字段），所以
		// **每个**响应都声明对应的 Vary：共享缓存不会把无 Origin 的副本回放给
		// 浏览器的跨源请求，也不会把「不是预检」的 404 回放给真正的预检。那两种
		// 回放都表现成不可诊断的 CORS 失败。
		header := c.Writer.Header()
		header.Add("Vary", "Origin")
		if req.Method == http.MethodOptions {
			// OPTIONS 的响应（含「不是预检」的 404）取决于预检字段。
			header.Add("Vary", "Access-Control-Request-Method")
			header.Add("Vary", "Access-Control-Request-Headers")
		}

		// 预检必须同时带 Origin 与 Access-Control-Request-Method；缺任一项的
		// OPTIONS 不是预检，按注册专用预检路由之前的行为回 404，且不进缓存。
		isPreflight := req.Method == http.MethodOptions &&
			len(req.Header.Values("Origin")) > 0 &&
			req.Header.Get("Access-Control-Request-Method") != ""
		if req.Method == http.MethodOptions && !isPreflight {
			header.Set("Cache-Control", "no-store")
			c.AbortWithStatus(http.StatusNotFound)
			return
		}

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
		rawOrigin := strings.TrimSpace(values[0])
		origin, ok := config.ParseRequestOrigin(rawOrigin)
		if !ok {
			mcpCORSReject(c, "Origin 非法")
			return
		}
		if !mcpOriginAllowed(origin, oauthService, staticOrigins, req) {
			mcpCORSReject(c, "来源未在允许列表内")
			return
		}

		if isPreflight {
			// 先校验再写跨域授权头：被拒的预检不回显 Origin，浏览器拿不到可用
			// 的跨域授权。
			if !mcpCORSPreflightMethodAllowed(req.Header.Values("Access-Control-Request-Method"), allowedMethodList) {
				mcpCORSReject(c, "预检方法未被该路由支持")
				return
			}
			if !mcpCORSHeadersAllowed(req.Header.Values("Access-Control-Request-Headers"), allowedHeaders) {
				mcpCORSReject(c, "预检请求头不在白名单内")
				return
			}
		}

		// 回显请求里的原始 Origin（已校验为单一合法来源）：回显归一化值会在
		// 大小写或显式默认端口上与浏览器自己算出的 origin 不一致。
		header.Set("Access-Control-Allow-Origin", rawOrigin)

		if isPreflight {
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

// mcpCORSPreflightMethodAllowed 校验预检声明的方法：必须唯一、不带列表、且与
// 该路由支持的方法逐字相同（HTTP 方法是大小写敏感的，`post` 不是 `POST`）。
func mcpCORSPreflightMethodAllowed(values []string, allowed []string) bool {
	if len(values) != 1 {
		return false
	}
	requested := strings.TrimSpace(values[0])
	if requested == "" || strings.Contains(requested, ",") {
		return false
	}
	for _, method := range allowed {
		if method == requested {
			return true
		}
	}
	return false
}

// mcpCORSHeadersAllowed 判定预检声明的请求头是否全部在白名单内。头名大小写
// 不敏感（HTTP 头名如此），但空项属于语法不合法，直接拒绝。
func mcpCORSHeadersAllowed(headerValues []string, allowed []string) bool {
	allowedSet := make(map[string]bool, len(allowed))
	for _, h := range allowed {
		allowedSet[strings.ToLower(h)] = true
	}
	for _, value := range headerValues {
		for _, name := range strings.Split(value, ",") {
			name = strings.TrimSpace(name)
			if name == "" || !allowedSet[strings.ToLower(name)] {
				return false
			}
		}
	}
	return true
}

// mcpCORSReject 拒绝来源/预检：不回显 Origin、不写任何 Access-Control-Allow-*，
// 浏览器拿不到可用的跨域授权；Vary 与 no-store 让它不被中间缓存回放。
func mcpCORSReject(c *gin.Context, reason string) {
	// Vary 已由 MCPOriginCORS 在任何拒绝路径之前写好（OPTIONS 三条，其余一条），
	// 这里只补 no-store。
	header := c.Writer.Header()
	header.Set("Cache-Control", "no-store")
	c.String(http.StatusForbidden, "Forbidden: %s", reason)
	c.Abort()
}
