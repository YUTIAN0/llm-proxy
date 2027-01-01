package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/responsecache"
)

var responseCachePtr atomic.Pointer[responsecache.Cache]

type responseCacheConfigKey struct {
	Enabled       bool
	TTL           time.Duration
	MaxEntries    int
	MaxEntryBytes int
	MaxTotalBytes int
	Backend       string
	DSN           string
}

var responseCacheState struct {
	mu          sync.Mutex
	initialized bool
	key         responseCacheConfigKey
}

func resolvedResponseCache(cfg *config.Config) config.ResponseCacheResolved {
	if cfg == nil {
		return (config.ResponseCacheConfig{}).Resolved()
	}
	return cfg.ResponseCache.Resolved()
}

// configureResponseCache opens or replaces the response cache when the
// corresponding configuration changes. Called from SetConfig.
func configureResponseCache(cfg *config.Config) {
	resolved := resolvedResponseCache(cfg)
	key := responseCacheConfigKey{
		Enabled:       resolved.Enabled,
		TTL:           resolved.TTL,
		MaxEntries:    resolved.MaxEntries,
		MaxEntryBytes: resolved.MaxEntryBytes,
		MaxTotalBytes: resolved.MaxTotalBytes,
		Backend:       resolved.Backend,
		DSN:           resolved.DSN,
	}
	responseCacheState.mu.Lock()
	defer responseCacheState.mu.Unlock()
	if responseCacheState.initialized && responseCacheState.key == key {
		return
	}
	old := responseCachePtr.Swap(nil)
	if old != nil {
		_ = old.Close()
	}
	responseCacheState.key = key
	responseCacheState.initialized = true
	if !resolved.Enabled {
		return
	}
	cache, err := responsecache.New(responsecache.Options{
		Backend:       resolved.Backend,
		DSN:           resolved.DSN,
		TTL:           resolved.TTL,
		MaxEntries:    resolved.MaxEntries,
		MaxEntryBytes: resolved.MaxEntryBytes,
		MaxTotalBytes: resolved.MaxTotalBytes,
	})
	if err != nil {
		logger.Error("failed to initialize response cache; feature disabled",
			logger.Fields{"error": err.Error(), "backend": resolved.Backend})
		return
	}
	responseCachePtr.Store(cache)
	logger.Info("response cache initialized", logger.Fields{
		"backend":         resolved.Backend,
		"ttl":             resolved.TTL.String(),
		"max_entries":     resolved.MaxEntries,
		"max_total_bytes": resolved.MaxTotalBytes,
	})
}

// CloseResponseCache releases the active response cache backend.
func CloseResponseCache() {
	responseCacheState.mu.Lock()
	defer responseCacheState.mu.Unlock()
	old := responseCachePtr.Swap(nil)
	if old != nil {
		_ = old.Close()
	}
	responseCacheState.initialized = false
	responseCacheState.key = responseCacheConfigKey{}
}

// ResponseCacheSnapshot returns live response cache counters for admin stats.
func ResponseCacheSnapshot(ctx context.Context) responsecache.Stats {
	cache := responseCachePtr.Load()
	if cache == nil {
		return responsecache.Stats{Enabled: false}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	queryCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return cache.Stats(queryCtx)
}

func prepareResponseCache(c *gin.Context, info *RelayInfo, cfg *config.Config, body []byte, model string) {
	if info == nil {
		return
	}
	info.ResponseCache = ""
	info.responseCacheKey = ""
	if cfg == nil || !cfg.ResponseCache.Enabled {
		return
	}
	if responseCachePtr.Load() == nil {
		info.ResponseCache = "bypass"
		return
	}
	if info.IsStream || (info.Sensitive != nil && info.Sensitive.RequestEnabled) {
		info.ResponseCache = "bypass"
		return
	}
	info.responseCacheKey = buildResponseCacheKey(c, info, body, model)
}

func buildResponseCacheKey(c *gin.Context, info *RelayInfo, body []byte, model string) string {
	h := sha256.New()
	writePart := func(label, value string) {
		_, _ = h.Write([]byte(label))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(value))
		_, _ = h.Write([]byte{0})
	}
	writePart("version", "v1")
	method, path, query := "", "", ""
	if c != nil && c.Request != nil {
		method = c.Request.Method
		path = c.Request.URL.Path
		query = c.Request.URL.RawQuery
	}
	writePart("method", method)
	writePart("path", path)
	writePart("query", query)
	writePart("model", model)
	writePart("upstream_model", channel.ResolveModelAlias(model))
	if info != nil {
		writePart("thinking", info.ThinkingLevel)
		if info.ClientAPIKey != "" {
			writePart("key", hashKey(info.ClientAPIKey))
		} else {
			writePart("anon", info.ClientIP)
		}
	}
	if c != nil {
		writePart("x-channel", c.GetHeader("X-Channel"))
		writePart("x-target-format", c.GetHeader("X-Target-Format"))
	}
	canonicalBody := canonicalCacheBody(body)
	writePart("body_len", strconvInt(len(canonicalBody)))
	_, _ = h.Write(canonicalBody)
	return hex.EncodeToString(h.Sum(nil))
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func strconvInt(n int) string {
	// Avoid importing strconv only for the key length marker.
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func canonicalCacheBody(body []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return body
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return body
	}
	switch v.(type) {
	case map[string]any, []any:
		b, err := json.Marshal(v)
		if err == nil {
			return b
		}
	}
	return body
}

func lookupResponseCache(c *gin.Context, info *RelayInfo) bool {
	cache := responseCachePtr.Load()
	if cache == nil || info == nil || info.responseCacheKey == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(requestContext(c), 2*time.Second)
	entry, ok, err := cache.Lookup(ctx, info.responseCacheKey)
	cancel()
	if err != nil {
		debugLog("[RESPONSE CACHE] lookup failed: %v", err)
		info.ResponseCache = "miss"
		c.Header("X-Response-Cache", "MISS")
		return false
	}
	if !ok || entry == nil {
		info.ResponseCache = "miss"
		c.Header("X-Response-Cache", "MISS")
		return false
	}
	if entry.ChannelName != "" {
		info.ChannelName = entry.ChannelName
	}
	if entry.UpstreamFormat != "" {
		info.UpstreamFormat = entry.UpstreamFormat
	}
	if entry.OriginModel != "" {
		info.OriginModel = entry.OriginModel
	}
	if entry.UpstreamModel != "" {
		info.UpstreamModel = entry.UpstreamModel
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
	return true
}

func storeResponseCache(c *gin.Context, info *RelayInfo, statusCode int, contentType string, body []byte) {
	cache := responseCachePtr.Load()
	if cache == nil || info == nil || info.responseCacheKey == "" || info.IsStream {
		return
	}
	if statusCode < 200 || statusCode >= 300 || len(body) == 0 {
		return
	}
	if isErrorResponseBody(body) {
		return
	}
	if contentType == "" {
		contentType = "application/json"
	}
	ctx, cancel := context.WithTimeout(requestContext(c), 2*time.Second)
	err := cache.Put(ctx, info.responseCacheKey, responsecache.Entry{
		StatusCode:     statusCode,
		ContentType:    contentType,
		Body:           body,
		ChannelName:    info.ChannelName,
		UpstreamFormat: info.UpstreamFormat,
		OriginModel:    info.OriginModel,
		UpstreamModel:  info.UpstreamModel,
	})
	cancel()
	if err != nil {
		debugLog("[RESPONSE CACHE] store failed: %v", err)
	}
}

func isErrorResponseBody(body []byte) bool {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return false
	}
	errVal, ok := obj["error"]
	if !ok || errVal == nil {
		return false
	}
	if s, isString := errVal.(string); isString && strings.TrimSpace(s) == "" {
		return false
	}
	return true
}
