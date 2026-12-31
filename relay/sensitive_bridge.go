package relay

import (
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/sensitive"
)

var sensitiveEnginePtr atomic.Pointer[sensitive.Engine]

func compileSensitiveEngine(cfg *config.Config) *sensitive.Engine {
	if cfg == nil {
		return nil
	}
	eng, err := sensitive.NewEngine(cfg.SensitiveFilter)
	if err != nil {
		logger.Error("failed to compile sensitive filter; feature disabled", logger.Fields{"error": err.Error()})
		return nil
	}
	return eng
}

func currentSensitiveEngine() *sensitive.Engine {
	return sensitiveEnginePtr.Load()
}

// prepareSensitiveRequest creates the request-sensitive session and filters
// the request body when enabled. Invalid/non-standard bodies are forwarded
// unchanged by Session.FilterRequest.
func prepareSensitiveRequest(info *RelayInfo, body []byte) ([]byte, error) {
	eng := currentSensitiveEngine()
	if eng == nil {
		return body, nil
	}
	sess := eng.NewSession()
	info.Sensitive = sess
	if !sess.RequestEnabled {
		return body, nil
	}
	filtered, err := sess.FilterRequest(body)
	if err != nil {
		return nil, err
	}
	return filtered, nil
}

func writeSensitiveLimitError(c *gin.Context, err error) {
	c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": gin.H{
		"message": err.Error(),
		"type":    "sensitive_filter_error",
		"code":    "sensitive_filter_limit_exceeded",
	}})
}

func (info *RelayInfo) redactLog(s string) string {
	if info == nil || info.Sensitive == nil {
		return s
	}
	return info.Sensitive.RedactForLog(s)
}

func redactLogText(info *RelayInfo, s string) string {
	return info.redactLog(s)
}

// debugBytesForLog returns a redacted, truncated body for debug logging. It
// avoids redaction work entirely when debug logging is disabled.
func debugBytesForLog(info *RelayInfo, b []byte, limit int) string {
	if !isDebugEnabled() {
		return ""
	}
	return truncateDebugString(info.redactLog(string(b)), limit)
}

func debugStringForLog(info *RelayInfo, s string, limit int) string {
	if !isDebugEnabled() {
		return ""
	}
	return truncateDebugString(info.redactLog(s), limit)
}

func truncateDebugString(s string, limit int) string {
	if limit > 0 && len(s) > limit {
		return s[:limit] + "..."
	}
	return s
}

// installSensitiveResponseWriter wraps c.Writer so all response paths go
// through response filtering and vault restoration without modifying each
// adaptor. It returns a restore function that must be deferred.
func installSensitiveResponseWriter(c *gin.Context, info *RelayInfo) func() {
	if info == nil || info.Sensitive == nil || !info.Sensitive.ResponseActive() {
		return func() {}
	}
	orig := c.Writer
	sw := &sensitiveResponseWriter{
		ResponseWriter: orig,
		sess:           info.Sensitive,
		streamHint:     info.IsStream,
	}
	c.Writer = sw
	return func() {
		sw.close()
		if c.Writer == sw {
			c.Writer = orig
		}
	}
}

type sensitiveResponseWriter struct {
	gin.ResponseWriter
	sess       *sensitive.Session
	streamHint bool
	modeChosen bool
	sse        bool
	binary     bool
	proc       *sensitive.ResponseProcessor
	accepted   bool
	closed     bool
}

func (w *sensitiveResponseWriter) chooseMode() {
	if w.modeChosen {
		return
	}
	w.modeChosen = true
	ct := strings.ToLower(w.Header().Get("Content-Type"))
	switch {
	case strings.Contains(ct, "text/event-stream"):
		w.sse = true
		w.proc = w.sess.NewResponseProcessor(true)
	case ct == "" && w.streamHint:
		w.sse = true
		w.proc = w.sess.NewResponseProcessor(true)
	case strings.Contains(ct, "json") || strings.HasPrefix(ct, "text/") || ct == "":
		w.proc = w.sess.NewResponseProcessor(false)
	default:
		// Binary payloads (audio, images, multipart) must pass through untouched.
		w.binary = true
	}
}

func (w *sensitiveResponseWriter) Write(p []byte) (int, error) {
	w.accepted = true
	w.chooseMode()
	if w.proc == nil {
		return w.ResponseWriter.Write(p)
	}
	out := w.proc.Feed(p)
	if len(out) > 0 {
		if _, err := w.ResponseWriter.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *sensitiveResponseWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *sensitiveResponseWriter) Flush() {
	w.chooseMode()
	// Do not flush buffered pipeline tails here; cross-chunk detection needs
	// them held until a safe boundary or stream close.
	w.ResponseWriter.Flush()
}

func (w *sensitiveResponseWriter) Written() bool {
	return w.accepted || w.ResponseWriter.Written()
}

func (w *sensitiveResponseWriter) close() {
	if w.closed {
		return
	}
	w.closed = true
	if !w.accepted {
		return
	}
	w.chooseMode()
	if w.proc != nil {
		if out := w.proc.Flush(); len(out) > 0 {
			_, _ = w.ResponseWriter.Write(out)
		}
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
