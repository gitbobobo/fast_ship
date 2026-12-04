package middleware

import (
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
)

// CORS 站内 REST/Web 的全局跨域中间件（`*`）。MCP/OAuth 协议端点不走它：
// 这些路径由 MCPOriginCORS 按允许来源逐条校验（INT-245），全局 `*` 会让
// 任意网页发起跨域调用。
func CORS() gin.HandlerFunc {
	global := cors.New(cors.Config{
		AllowOrigins:     []string{"*"},
		AllowMethods:     []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Authorization"},
		ExposeHeaders:    []string{"Content-Length", "Content-Disposition"},
		AllowCredentials: false,
		MaxAge:           12 * time.Hour,
	})
	return func(c *gin.Context) {
		if IsMCPCORSPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		global(c)
	}
}
