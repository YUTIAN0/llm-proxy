package relay

import (
	"context"
	"io"
	"net/http"
	"strings"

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
// It forwards agent-identifying client headers and attaches the request ID.
func newUpstreamRequest(c *gin.Context, info *RelayInfo, method, url string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(requestContext(c), method, url, body)
	if err != nil {
		return nil, err
	}
	copyClientHeadersToUpstream(req, c)
	if info != nil && info.RequestID != "" {
		req.Header.Set("X-Request-ID", info.RequestID)
	}
	return req, nil
}

func isForwardedClientHeader(lower string) bool {
	switch lower {
	case "user-agent", "accept", "accept-language", "originator", "x-app",
		"x-client-version", "x-client-name", "x-agent-type", "x-agent-version",
		"x-title", "http-referer", "referer", "anthropic-version", "anthropic-beta",
		"openai-beta", "openai-organization", "openai-project",
		"x-goog-api-client", "x-goog-user-project":
		return true
	}
	return strings.HasPrefix(lower, "x-stainless-")
}

func copyClientHeadersToUpstream(req *http.Request, c *gin.Context) {
	if req == nil || c == nil || c.Request == nil {
		return
	}
	for name, values := range c.Request.Header {
		if !isForwardedClientHeader(strings.ToLower(name)) {
			continue
		}
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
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
