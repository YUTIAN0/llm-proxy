package relay

import (
	"context"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
)

// requestContext returns the client request context when available. Using it
// for all upstream requests ensures client disconnects and request deadlines
// cancel in-flight upstream calls.
func requestContext(c *gin.Context) context.Context {
	if c != nil && c.Request != nil {
		return c.Request.Context()
	}
	return context.Background()
}

// newUpstreamRequest builds an upstream request bound to the client context.
func newUpstreamRequest(c *gin.Context, method, url string, body io.Reader) (*http.Request, error) {
	return http.NewRequestWithContext(requestContext(c), method, url, body)
}

// isContextCanceled reports whether the client request context has ended.
func isContextCanceled(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	ctx := c.Request.Context()
	if ctx.Err() == nil {
		return false
	}
	return true
}
