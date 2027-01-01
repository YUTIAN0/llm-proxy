package relay

import (
	"bytes"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/responsecache"
)

type cacheFlightMeta struct {
	ChannelName    string
	UpstreamFormat string
	OriginModel    string
	UpstreamModel  string
}

type cacheFlight struct {
	key  string
	done chan struct{}

	mu    sync.Mutex
	entry *responsecache.Entry
	meta  cacheFlightMeta
	ok    bool
	once  sync.Once
}

type cacheFlightGroup struct {
	mu      sync.Mutex
	flights map[string]*cacheFlight
}

var responseCacheFlights = &cacheFlightGroup{flights: make(map[string]*cacheFlight)}

func beginCacheFlight(key string) (*cacheFlight, bool) {
	responseCacheFlights.mu.Lock()
	defer responseCacheFlights.mu.Unlock()
	if f := responseCacheFlights.flights[key]; f != nil {
		return f, false
	}
	f := &cacheFlight{key: key, done: make(chan struct{})}
	responseCacheFlights.flights[key] = f
	return f, true
}

func (f *cacheFlight) finish(entry *responsecache.Entry, meta cacheFlightMeta) {
	f.once.Do(func() {
		f.mu.Lock()
		if entry != nil {
			cp := *entry
			cp.Body = append([]byte(nil), entry.Body...)
			f.entry = &cp
			f.meta = meta
			f.ok = true
		}
		f.mu.Unlock()
		responseCacheFlights.mu.Lock()
		if responseCacheFlights.flights[f.key] == f {
			delete(responseCacheFlights.flights, f.key)
		}
		responseCacheFlights.mu.Unlock()
		close(f.done)
	})
}

func (f *cacheFlight) result() (*responsecache.Entry, cacheFlightMeta, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.ok || f.entry == nil {
		return nil, cacheFlightMeta{}, false
	}
	return f.entry, f.meta, true
}

// ResponseCacheInFlight returns the number of in-progress cache fill flights.
func ResponseCacheInFlight() int {
	responseCacheFlights.mu.Lock()
	defer responseCacheFlights.mu.Unlock()
	return len(responseCacheFlights.flights)
}

// captureResponseWriter buffers handler output so a cache-fill leader can
// inspect the result before committing it to the real client writer.
type captureResponseWriter struct {
	gin.ResponseWriter
	underlying gin.ResponseWriter
	header     http.Header
	status     int
	buf        bytes.Buffer
	written    bool
}

func newCaptureResponseWriter(underlying gin.ResponseWriter) *captureResponseWriter {
	return &captureResponseWriter{
		ResponseWriter: underlying,
		underlying:     underlying,
		header:         underlying.Header().Clone(),
		status:         underlying.Status(),
	}
}

func (w *captureResponseWriter) Header() http.Header { return w.header }

func (w *captureResponseWriter) WriteHeader(code int) {
	if w.written || code <= 0 {
		return
	}
	w.status = code
	w.written = true
}

func (w *captureResponseWriter) WriteHeaderNow() {
	if !w.written {
		w.written = true
		if w.status == 0 {
			w.status = http.StatusOK
		}
	}
}

func (w *captureResponseWriter) Write(p []byte) (int, error) {
	if !w.written {
		w.WriteHeader(http.StatusOK)
	}
	return w.buf.Write(p)
}

func (w *captureResponseWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *captureResponseWriter) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *captureResponseWriter) Size() int {
	if w.written {
		return w.buf.Len()
	}
	return -1
}

func (w *captureResponseWriter) Written() bool { return w.written }

func (w *captureResponseWriter) Flush() {}

func (w *captureResponseWriter) flushTo() {
	if !w.written && w.buf.Len() == 0 {
		return
	}
	dst := w.underlying.Header()
	for k := range dst {
		delete(dst, k)
	}
	for k, values := range w.header {
		dst[k] = append([]string(nil), values...)
	}
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	w.underlying.WriteHeader(status)
	if w.buf.Len() > 0 {
		_, _ = w.underlying.Write(w.buf.Bytes())
	}
}

// runWithResponseCacheSingleflight executes fn as the cache-fill leader or
// joins an in-progress fill for the same cache key. Only successful 2xx
// responses are shared; failures leave followers to retry independently.
func runWithResponseCacheSingleflight(c *gin.Context, info *RelayInfo, fn func()) {
	if info == nil || info.responseCacheKey == "" {
		fn()
		return
	}
	key := info.responseCacheKey
	for {
		if isContextCanceled(c) {
			return
		}
		flight, leader := beginCacheFlight(key)
		if leader {
			orig := c.Writer
			cap := newCaptureResponseWriter(orig)
			c.Writer = cap
			panicked := true
			defer func() {
				if panicked {
					if c.Writer == cap {
						c.Writer = orig
					}
					flight.finish(nil, cacheFlightMeta{})
				}
			}()
			fn()
			if c.Writer == cap {
				c.Writer = orig
			}
			status := cap.Status()
			body := cap.buf.Bytes()
			if cap.written && status >= 200 && status < 300 && len(body) > 0 && !isErrorResponseBody(body) {
				contentType := cap.Header().Get("Content-Type")
				if contentType == "" {
					contentType = "application/json"
				}
				entry := &responsecache.Entry{
					StatusCode:     status,
					ContentType:    contentType,
					Body:           append([]byte(nil), body...),
					ChannelName:    info.ChannelName,
					UpstreamFormat: info.UpstreamFormat,
					OriginModel:    info.OriginModel,
					UpstreamModel:  info.UpstreamModel,
				}
				meta := cacheFlightMeta{
					ChannelName:    info.ChannelName,
					UpstreamFormat: info.UpstreamFormat,
					OriginModel:    info.OriginModel,
					UpstreamModel:  info.UpstreamModel,
				}
				flight.finish(entry, meta)
			} else {
				flight.finish(nil, cacheFlightMeta{})
			}
			panicked = false
			cap.flushTo()
			return
		}
		select {
		case <-flight.done:
			entry, meta, ok := flight.result()
			if ok {
				serveSharedCacheEntry(c, info, entry, meta)
				return
			}
			continue
		case <-c.Request.Context().Done():
			return
		}
	}
}

func serveSharedCacheEntry(c *gin.Context, info *RelayInfo, entry *responsecache.Entry, meta cacheFlightMeta) {
	if entry == nil {
		return
	}
	if meta.ChannelName != "" {
		info.ChannelName = meta.ChannelName
	}
	if meta.UpstreamFormat != "" {
		info.UpstreamFormat = meta.UpstreamFormat
	}
	if meta.OriginModel != "" && info.OriginModel == "" {
		info.OriginModel = meta.OriginModel
	}
	if meta.UpstreamModel != "" {
		info.UpstreamModel = meta.UpstreamModel
	}
	info.ResponseCache = "hit"
	c.Header("X-Response-Cache", "HIT")
	contentType := entry.ContentType
	if contentType == "" {
		contentType = "application/json"
	}
	c.Data(entry.StatusCode, contentType, entry.Body)
	recordChannelStats(info, info.OriginModel)
	logRelayResponse(info, nil, entry.StatusCode, time.Since(info.StartTime), nil)
}
