package relay

import (
	"strings"

	"github.com/gin-gonic/gin"
)

// resolveRequestID reuses a well-formed client X-Request-ID so traces can span
// the proxy, otherwise generates a fresh random ID.
func resolveRequestID(c *gin.Context) string {
	if c == nil {
		return generateRequestID()
	}
	candidate := strings.TrimSpace(c.GetHeader("X-Request-ID"))
	if candidate == "" {
		return generateRequestID()
	}
	if len(candidate) > 128 {
		return generateRequestID()
	}
	for _, r := range candidate {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == ':' {
			continue
		}
		return generateRequestID()
	}
	return candidate
}
