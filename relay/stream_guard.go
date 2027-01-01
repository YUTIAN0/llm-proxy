package relay

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

var errEmptyUpstreamStream = errors.New("upstream stream ended before any data")

// firstByteGuard buffers an SSE response until the first meaningful data event
// is produced. If the upstream fails before that point nothing is committed to
// the client, so the outer retry/fallback loop can try another channel.
type firstByteGuard struct {
	gin.ResponseWriter
	underlying gin.ResponseWriter
	header     http.Header
	status     int
	buf        bytes.Buffer
	committed  bool
}

func installFirstByteGuard(c *gin.Context) (*firstByteGuard, func()) {
	if c == nil {
		return nil, func() {}
	}
	orig := c.Writer
	g := &firstByteGuard{
		ResponseWriter: orig,
		underlying:     orig,
		header:         orig.Header().Clone(),
		status:         http.StatusOK,
	}
	c.Writer = g
	restore := func() {
		if c.Writer == g {
			c.Writer = orig
		}
	}
	return g, restore
}

func (g *firstByteGuard) Header() http.Header { return g.header }

func (g *firstByteGuard) WriteHeader(code int) {
	if g.committed {
		g.underlying.WriteHeader(code)
		return
	}
	if code > 0 {
		g.status = code
	}
}

func (g *firstByteGuard) WriteHeaderNow() {
	if g.committed {
		g.underlying.WriteHeaderNow()
	}
}

func (g *firstByteGuard) Write(p []byte) (int, error) {
	if g.committed {
		return g.underlying.Write(p)
	}
	n, err := g.buf.Write(p)
	if hasMeaningfulSSEData(g.buf.Bytes()) {
		g.commit()
	}
	return n, err
}

func (g *firstByteGuard) WriteString(s string) (int, error) {
	return g.Write([]byte(s))
}

func (g *firstByteGuard) Status() int {
	if g.committed {
		return g.underlying.Status()
	}
	return g.status
}

func (g *firstByteGuard) Size() int {
	if g.committed {
		return g.underlying.Size()
	}
	return g.buf.Len()
}

func (g *firstByteGuard) Written() bool {
	if g.committed {
		return g.underlying.Written()
	}
	return false
}

func (g *firstByteGuard) Flush() {
	if g.committed {
		g.underlying.Flush()
	}
}

func (g *firstByteGuard) commit() {
	if g.committed {
		return
	}
	g.committed = true
	dst := g.underlying.Header()
	for k := range dst {
		delete(dst, k)
	}
	for k, values := range g.header {
		dst[k] = append([]string(nil), values...)
	}
	status := g.status
	if status == 0 {
		status = http.StatusOK
	}
	g.underlying.WriteHeader(status)
	if g.buf.Len() > 0 {
		_, _ = g.underlying.Write(g.buf.Bytes())
	}
	g.buf.Reset()
	g.underlying.Flush()
}

func (g *firstByteGuard) wasCommitted() bool {
	return g != nil && g.committed
}

func hasMeaningfulSSEData(buf []byte) bool {
	for _, rawLine := range bytes.Split(buf, []byte("\n")) {
		line := strings.TrimSpace(string(rawLine))
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		return true
	}
	return false
}

type streamIdleTimeoutError struct {
	timeout time.Duration
}

func (e *streamIdleTimeoutError) Error() string {
	return "upstream stream idle timeout after " + e.timeout.String()
}

func (e *streamIdleTimeoutError) Timeout() bool   { return true }
func (e *streamIdleTimeoutError) Temporary() bool { return true }

// idleTimeoutReadCloser closes the underlying body when a Read blocks longer
// than timeout, unblocking scanners so the request can fail over or terminate.
type idleTimeoutReadCloser struct {
	rc      io.ReadCloser
	timeout time.Duration
	closed  atomic.Bool
}

func newIdleTimeoutReadCloser(rc io.ReadCloser, timeout time.Duration) io.ReadCloser {
	if rc == nil || timeout <= 0 {
		return rc
	}
	return &idleTimeoutReadCloser{rc: rc, timeout: timeout}
}

func (r *idleTimeoutReadCloser) Read(p []byte) (int, error) {
	if r.timeout <= 0 || r.closed.Load() {
		return r.rc.Read(p)
	}
	var timedOut atomic.Bool
	timer := time.AfterFunc(r.timeout, func() {
		timedOut.Store(true)
		_ = r.rc.Close()
	})
	n, err := r.rc.Read(p)
	timer.Stop()
	if timedOut.Load() {
		return n, &streamIdleTimeoutError{timeout: r.timeout}
	}
	return n, err
}

func (r *idleTimeoutReadCloser) Close() error {
	r.closed.Store(true)
	return r.rc.Close()
}

func wrapStreamIdleTimeout(resp *http.Response, info *RelayInfo) {
	if resp == nil || resp.Body == nil {
		return
	}
	if info != nil && !info.IsStream {
		return
	}
	if _, already := resp.Body.(*idleTimeoutReadCloser); already {
		return
	}
	if timeout := getStreamIdleTimeout(); timeout > 0 {
		resp.Body = newIdleTimeoutReadCloser(resp.Body, timeout)
	}
}
