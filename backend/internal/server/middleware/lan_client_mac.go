package middleware

import (
	"github.com/LuckyKuang/sub2api-plus/internal/service"

	"github.com/gin-gonic/gin"
)

// LANClientMAC removes X-LAN-Client-MAC from every inbound request so no
// forwarding path can send it upstream. A single valid value is kept only on
// the request context, where LAN-enabled Anthropic API key accounts derive a
// device ID from it. Missing, repeated or malformed values are ignored.
func LANClientMAC() gin.HandlerFunc {
	return func(c *gin.Context) {
		values := c.Request.Header.Values(service.LANClientMACHeader)
		if len(values) == 0 {
			c.Next()
			return
		}
		c.Request.Header.Del(service.LANClientMACHeader)
		if len(values) == 1 {
			if mac, ok := service.NormalizeLANClientMAC(values[0]); ok {
				c.Request = c.Request.WithContext(service.WithLANClientMAC(c.Request.Context(), mac))
			}
		}
		c.Next()
	}
}
