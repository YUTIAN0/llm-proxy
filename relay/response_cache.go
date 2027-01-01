package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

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
	writePart("version", "v2")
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
		writePart("agent_type", info.AgentType)
		writePart("agent_version", info.AgentVersion)
		writePart("header_ops", info.headerOps.cacheFingerprint())
		writePart("forwarded_headers", responseCacheHeaderFingerprint(c, info))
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

// responseCacheHeaderFingerprint captures the forwarded client headers after
// header policy operations, so requests that reach upstream with different
// headers never share cached responses.
func responseCacheHeaderFingerprint(c *gin.Context, info *RelayInfo) string {
	headers := make(http.Header)
	if c != nil && c.Request != nil {
		for name, values := range c.Request.Header {
			if !isForwardedClientHeader(strings.ToLower(name)) {
				continue
			}
			for _, v := range values {
				headers.Add(name, v)
			}
		}
	}
	if info != nil && len(info.headerOps) > 0 {
		info.headerOps.apply(headers)
	}
	if len(headers) == 0 {
		return ""
	}
	grouped := make(map[string][]string, len(headers))
	for name, values := range headers {
		lower := strings.ToLower(name)
		grouped[lower] = append(grouped[lower], values...)
	}
	keys := make([]string, 0, len(grouped))
	for k := range grouped {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(':')
		for _, v := range grouped[k] {
			b.WriteString(strconvInt(len(v)))
			b.WriteByte(':')
			b.WriteString(v)
			b.WriteByte(';')
		}
		b.WriteByte('\n')
	}
	return b.String()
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
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return body
	}
	p := jsonCanonicalizer{src: body}
	p.skipWS()
	var buf bytes.Buffer
	buf.Grow(len(body))
	if !p.writeValue(&buf, 0) {
		return body
	}
	p.skipWS()
	if p.pos != len(body) {
		return body
	}
	return buf.Bytes()
}

// jsonCanonicalizer writes a deterministic, compact JSON representation with
// sorted object keys directly from the input bytes. It behaves like decoding
// with json.Decoder.UseNumber and re-encoding with json.Marshal, without
// building the intermediate map/slice tree.
type jsonCanonicalizer struct {
	src []byte
	pos int
}

const jsonCanonicalMaxDepth = 10000

func (p *jsonCanonicalizer) skipWS() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\n', '\r', '\t':
			p.pos++
		default:
			return
		}
	}
}

func (p *jsonCanonicalizer) writeValue(buf *bytes.Buffer, depth int) bool {
	if depth > jsonCanonicalMaxDepth {
		return false
	}
	p.skipWS()
	if p.pos >= len(p.src) {
		return false
	}
	switch c := p.src[p.pos]; {
	case c == '{':
		return p.writeObject(buf, depth)
	case c == '[':
		return p.writeArray(buf, depth)
	case c == '"':
		return p.writeString(buf)
	case c == 't':
		if bytes.HasPrefix(p.src[p.pos:], []byte("true")) {
			buf.WriteString("true")
			p.pos += 4
			return true
		}
		return false
	case c == 'f':
		if bytes.HasPrefix(p.src[p.pos:], []byte("false")) {
			buf.WriteString("false")
			p.pos += 5
			return true
		}
		return false
	case c == 'n':
		if bytes.HasPrefix(p.src[p.pos:], []byte("null")) {
			buf.WriteString("null")
			p.pos += 4
			return true
		}
		return false
	case c == '-' || (c >= '0' && c <= '9'):
		return p.writeNumber(buf)
	default:
		return false
	}
}

func (p *jsonCanonicalizer) writeObject(buf *bytes.Buffer, depth int) bool {
	p.pos++ // '{'
	p.skipWS()
	if p.pos < len(p.src) && p.src[p.pos] == '}' {
		p.pos++
		buf.WriteString("{}")
		return true
	}
	pairs := make(map[string][]byte, 8)
	for {
		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != '"' {
			return false
		}
		keyRaw, ok := p.scanString()
		if !ok {
			return false
		}
		var key string
		if err := json.Unmarshal(keyRaw, &key); err != nil {
			return false
		}
		p.skipWS()
		if p.pos >= len(p.src) || p.src[p.pos] != ':' {
			return false
		}
		p.pos++
		p.skipWS()
		var valBuf bytes.Buffer
		if !p.writeValue(&valBuf, depth+1) {
			return false
		}
		pairs[key] = append([]byte(nil), valBuf.Bytes()...)
		p.skipWS()
		if p.pos >= len(p.src) {
			return false
		}
		if p.src[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.src[p.pos] == '}' {
			p.pos++
			break
		}
		return false
	}
	keys := make([]string, 0, len(pairs))
	for k := range pairs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		keyJSON, err := json.Marshal(k)
		if err != nil {
			return false
		}
		buf.Write(keyJSON)
		buf.WriteByte(':')
		buf.Write(pairs[k])
	}
	buf.WriteByte('}')
	return true
}

func (p *jsonCanonicalizer) writeArray(buf *bytes.Buffer, depth int) bool {
	p.pos++ // '['
	p.skipWS()
	if p.pos < len(p.src) && p.src[p.pos] == ']' {
		p.pos++
		buf.WriteString("[]")
		return true
	}
	buf.WriteByte('[')
	first := true
	for {
		if !first {
			buf.WriteByte(',')
		}
		first = false
		if !p.writeValue(buf, depth+1) {
			return false
		}
		p.skipWS()
		if p.pos >= len(p.src) {
			return false
		}
		switch p.src[p.pos] {
		case ',':
			p.pos++
		case ']':
			p.pos++
			buf.WriteByte(']')
			return true
		default:
			return false
		}
	}
}

func (p *jsonCanonicalizer) scanString() ([]byte, bool) {
	start := p.pos
	if start >= len(p.src) || p.src[start] != '"' {
		return nil, false
	}
	i := start + 1
	for i < len(p.src) {
		c := p.src[i]
		if c == '"' {
			p.pos = i + 1
			return p.src[start:p.pos], true
		}
		if c == '\\' {
			i++
			if i >= len(p.src) {
				return nil, false
			}
			switch p.src[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+4 >= len(p.src) {
					return nil, false
				}
				for j := 1; j <= 4; j++ {
					if !isHexDigit(p.src[i+j]) {
						return nil, false
					}
				}
				i += 5
			default:
				return nil, false
			}
			continue
		}
		if c < 0x20 {
			return nil, false
		}
		i++
	}
	return nil, false
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func (p *jsonCanonicalizer) writeString(buf *bytes.Buffer) bool {
	raw, ok := p.scanString()
	if !ok {
		return false
	}
	content := raw[1 : len(raw)-1]
	needsEscape := false
	for _, c := range content {
		if c == '\\' || c < 0x20 || c == '<' || c == '>' || c == '&' {
			needsEscape = true
			break
		}
	}
	if !needsEscape && utf8.Valid(content) &&
		!bytes.Contains(content, []byte(" ")) && !bytes.Contains(content, []byte(" ")) {
		buf.Write(raw)
		return true
	}
	var decoded string
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return false
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return false
	}
	buf.Write(encoded)
	return true
}

func (p *jsonCanonicalizer) writeNumber(buf *bytes.Buffer) bool {
	start := p.pos
	if p.src[p.pos] == '-' {
		p.pos++
		if p.pos >= len(p.src) {
			return false
		}
	}
	if p.src[p.pos] == '0' {
		p.pos++
	} else if p.src[p.pos] >= '1' && p.src[p.pos] <= '9' {
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
	} else {
		return false
	}
	if p.pos < len(p.src) && p.src[p.pos] == '.' {
		p.pos++
		digits := p.pos
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
		if p.pos == digits {
			return false
		}
	}
	if p.pos < len(p.src) && (p.src[p.pos] == 'e' || p.src[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.src) && (p.src[p.pos] == '+' || p.src[p.pos] == '-') {
			p.pos++
		}
		digits := p.pos
		for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
			p.pos++
		}
		if p.pos == digits {
			return false
		}
	}
	buf.Write(p.src[start:p.pos])
	return true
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

// responseCacheWritable reports whether the current request can store a
// response. Callers use it to avoid serializing a response twice when caching
// is inactive.
func responseCacheWritable(info *RelayInfo) bool {
	return info != nil && info.responseCacheKey != "" && !info.IsStream && responseCachePtr.Load() != nil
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
