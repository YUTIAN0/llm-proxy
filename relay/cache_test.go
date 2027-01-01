package relay

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/sensitive"
	"github.com/llm-proxy/service"
)

func setupCacheRelay(t testing.TB, upstreamURL string, mutate func(*config.Config)) *config.Config {
	t.Helper()
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("load test config: %v", err)
	}
	for i := range cfg.Channels {
		cfg.Channels[i].BaseURL = upstreamURL
	}
	cfg.RequireValidKey = false
	cfg.Retry.Enabled = false
	if mutate != nil {
		mutate(cfg)
	}
	CloseResponseCache()
	channel.Init(cfg)
	SetConfig(cfg)
	service.InitTokenEncoders()
	t.Cleanup(func() {
		CloseResponseCache()
		SetConfig(nil)
	})
	return cfg
}

func postRelay(router *gin.Engine, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req, _ := http.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-test-full")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestResponseCacheHitMissIsolationAndAudit(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-cache","object":"chat.completion","created":1,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"cached"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	}))
	defer upstream.Close()

	auditFile := filepath.Join(t.TempDir(), "audit.jsonl")
	setupCacheRelay(t, upstream.URL, func(cfg *config.Config) {
		cfg.ResponseCache = config.ResponseCacheConfig{
			Enabled:       true,
			TTL:           "1m",
			MaxEntries:    10,
			MaxEntryBytes: 1 << 20,
			MaxTotalBytes: 1 << 20,
			Backend:       "memory",
		}
		cfg.Log.AuditFile = auditFile
		cfg.APIKeys = append(cfg.APIKeys, config.APIKeyConfig{Key: "sk-test-other", Name: "other"})
	})

	router := gin.New()
	router.POST("/v1/*path", RelayHandler)

	body1 := `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`
	w1 := postRelay(router, "/v1/chat/completions", body1, nil)
	if w1.Code != http.StatusOK {
		t.Fatalf("first request: status=%d body=%s", w1.Code, w1.Body.String())
	}
	if got := w1.Header().Get("X-Response-Cache"); got != "MISS" {
		t.Fatalf("first request header = %q, want MISS", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls after first request = %d, want 1", calls.Load())
	}

	// Same JSON with different whitespace/key order must hit the cache.
	body2 := `{"messages":[{ "content":"hello", "role":"user" }], "model":"gpt-4o"}`
	w2 := postRelay(router, "/v1/chat/completions", body2, nil)
	if w2.Code != http.StatusOK {
		t.Fatalf("second request: status=%d body=%s", w2.Code, w2.Body.String())
	}
	if got := w2.Header().Get("X-Response-Cache"); got != "HIT" {
		t.Fatalf("second request header = %q, want HIT", got)
	}
	if w2.Body.String() != w1.Body.String() {
		t.Fatalf("cached body mismatch:\ngot:  %s\nwant: %s", w2.Body.String(), w1.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("cache hit must not call upstream, calls=%d", calls.Load())
	}

	// Different request body must miss.
	body3 := `{"model":"gpt-4o","messages":[{"role":"user","content":"different"}]}`
	w3 := postRelay(router, "/v1/chat/completions", body3, nil)
	if w3.Code != http.StatusOK || w3.Header().Get("X-Response-Cache") != "MISS" {
		t.Fatalf("third request: status=%d header=%q body=%s", w3.Code, w3.Header().Get("X-Response-Cache"), w3.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls after third request = %d, want 2", calls.Load())
	}

	// The same body with a different API key must be isolated.
	w4 := postRelay(router, "/v1/chat/completions", body1, map[string]string{"Authorization": "Bearer sk-test-other"})
	if w4.Code != http.StatusOK || w4.Header().Get("X-Response-Cache") != "MISS" {
		t.Fatalf("other key request: status=%d header=%q body=%s", w4.Code, w4.Header().Get("X-Response-Cache"), w4.Body.String())
	}
	if calls.Load() != 3 {
		t.Fatalf("upstream calls after other key request = %d, want 3", calls.Load())
	}

	entries, err := logger.ReadAuditFile(auditFile)
	if err != nil {
		t.Fatalf("read audit file: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("audit entries = %d, want 4", len(entries))
	}
	wantStates := []string{"miss", "hit", "miss", "miss"}
	for i, want := range wantStates {
		if entries[i].ResponseCache != want {
			t.Errorf("audit[%d].response_cache = %q, want %q", i, entries[i].ResponseCache, want)
		}
	}
	if entries[1].StatusCode != http.StatusOK || entries[1].ChannelName == "" {
		t.Errorf("cache hit audit missing metadata: %+v", entries[1])
	}
	stats := ResponseCacheSnapshot(nil)
	if !stats.Enabled || stats.Hits != 1 || stats.Misses != 3 || stats.Stores != 3 || stats.Entries != 3 ||
		stats.MaxTotalBytes != 1<<20 || stats.TotalBytes <= 0 {
		t.Fatalf("unexpected response cache stats: %+v", stats)
	}
}

func TestResponseCacheTTLAndBypass(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req map[string]any
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"stub\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/messages") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg_test","type":"message","role":"assistant","model":"stub","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-t","object":"chat.completion","created":1,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	}))
	defer upstream.Close()

	cfg := setupCacheRelay(t, upstream.URL, func(cfg *config.Config) {
		cfg.ResponseCache = config.ResponseCacheConfig{
			Enabled:       true,
			TTL:           "25ms",
			MaxEntries:    10,
			MaxEntryBytes: 1 << 20,
		}
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"ttl"}]}`
	w1 := postRelay(router, "/v1/chat/completions", body, nil)
	if w1.Code != http.StatusOK || w1.Header().Get("X-Response-Cache") != "MISS" {
		t.Fatalf("ttl first: status=%d header=%q", w1.Code, w1.Header().Get("X-Response-Cache"))
	}
	w2 := postRelay(router, "/v1/chat/completions", body, nil)
	if w2.Header().Get("X-Response-Cache") != "HIT" || calls.Load() != 1 {
		t.Fatalf("ttl second: header=%q calls=%d", w2.Header().Get("X-Response-Cache"), calls.Load())
	}
	time.Sleep(45 * time.Millisecond)
	w3 := postRelay(router, "/v1/chat/completions", body, nil)
	if w3.Header().Get("X-Response-Cache") != "MISS" || calls.Load() != 2 {
		t.Fatalf("ttl expired: header=%q calls=%d", w3.Header().Get("X-Response-Cache"), calls.Load())
	}

	// Streaming requests are bypassed and never cached.
	streamBody := `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"stream"}]}`
	before := calls.Load()
	for i := 0; i < 2; i++ {
		w := postRelay(router, "/v1/chat/completions", streamBody, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("stream request %d: status=%d body=%s", i, w.Code, w.Body.String())
		}
		if got := w.Header().Get("X-Response-Cache"); got != "" {
			t.Fatalf("stream request %d should not set cache header, got %q", i, got)
		}
	}
	if calls.Load() != before+2 {
		t.Fatalf("stream requests = %d upstream calls, want 2", calls.Load()-before)
	}

	// Sensitive requests are bypassed even when the cache is active.
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	info := &RelayInfo{IsStream: false, Sensitive: &sensitive.Session{RequestEnabled: true}}
	prepareResponseCache(c, info, cfg, []byte(`{"model":"gpt-4o"}`), "gpt-4o")
	if info.ResponseCache != "bypass" || info.responseCacheKey != "" {
		t.Fatalf("sensitive request should bypass cache: state=%q key=%q", info.ResponseCache, info.responseCacheKey)
	}
}

func TestResponseCacheSkipsErrorResponses(t *testing.T) {
	if !isErrorResponseBody([]byte(`{"error":{"message":"bad"}}`)) {
		t.Fatal("expected error object body to be rejected")
	}
	if !isErrorResponseBody([]byte(`{"error":"bad"}`)) {
		t.Fatal("expected error string body to be rejected")
	}
	if isErrorResponseBody([]byte(`{"error":""}`)) {
		t.Fatal("empty string error should not be treated as error body")
	}
	if isErrorResponseBody([]byte(`{"id":"ok"}`)) {
		t.Fatal("normal body should not be treated as error")
	}

	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad request","type":"invalid_request_error"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-e","object":"chat.completion","created":1,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	}))
	defer upstream.Close()
	setupCacheRelay(t, upstream.URL, func(cfg *config.Config) {
		cfg.ResponseCache = config.ResponseCacheConfig{Enabled: true, TTL: "1m", MaxEntries: 10, MaxEntryBytes: 1 << 20}
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"err"}]}`
	w1 := postRelay(router, "/v1/chat/completions", body, nil)
	if w1.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w1.Code, w1.Body.String())
	}
	w2 := postRelay(router, "/v1/chat/completions", body, nil)
	if w2.Code != http.StatusOK || w2.Header().Get("X-Response-Cache") != "MISS" {
		t.Fatalf("failed response must not be cached: status=%d header=%q", w2.Code, w2.Header().Get("X-Response-Cache"))
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
}

func TestPromptCacheInjectionIntegration(t *testing.T) {
	var mu sync.Mutex
	var lastBody map[string]any
	var lastBeta string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/messages") {
			var parsed map[string]any
			if json.Unmarshal(body, &parsed) == nil {
				mu.Lock()
				lastBody = parsed
				lastBeta = r.Header.Get("Anthropic-Beta")
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg_test","type":"message","role":"assistant","model":"stub","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-p","object":"chat.completion","created":1,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	}))
	defer upstream.Close()

	setupCacheRelay(t, upstream.URL, func(cfg *config.Config) {
		cfg.PromptCache = config.PromptCacheConfig{
			Enabled:        true,
			TTL:            "1h",
			MaxBreakpoints: 4,
		}
		for i := range cfg.Channels {
			if cfg.Channels[i].Name == "test-claude" {
				cfg.Channels[i].Passthrough = "never"
			}
		}
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)

	body := `{
		"model":"gpt-4o",
		"instructions":"you are helpful",
		"input":"hello",
		"tools":[{"type":"function","name":"lookup","description":"lookup data","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]
	}`
	w := postRelay(router, "/v1/responses", body, map[string]string{"X-Channel": "test-claude"})
	if w.Code != http.StatusOK {
		t.Fatalf("request failed: status=%d body=%s", w.Code, w.Body.String())
	}

	mu.Lock()
	req := lastBody
	beta := lastBeta
	mu.Unlock()
	if req == nil {
		t.Fatal("upstream Claude /messages request body was not captured")
	}
	if !strings.Contains(beta, anthropicExtendedCacheTTLBeta) {
		t.Fatalf("Anthropic-Beta header = %q, want it to contain %q", beta, anthropicExtendedCacheTTLBeta)
	}
	checkCC := func(label string, v any) {
		t.Helper()
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("%s: cache_control is %#v, want object", label, v)
		}
		if m["type"] != "ephemeral" || m["ttl"] != "1h" {
			t.Fatalf("%s: unexpected cache_control %#v", label, m)
		}
	}
	tools, _ := req["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %#v", req["tools"])
	}
	tool, _ := tools[0].(map[string]any)
	checkCC("tools[0]", tool["cache_control"])

	sysBlocks, ok := req["system"].([]any)
	if !ok || len(sysBlocks) != 1 {
		t.Fatalf("system = %#v, want one text block with cache_control", req["system"])
	}
	sysBlock, _ := sysBlocks[0].(map[string]any)
	checkCC("system[0]", sysBlock["cache_control"])

	msgs, _ := req["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatalf("messages missing: %#v", req["messages"])
	}
	lastMsg, _ := msgs[len(msgs)-1].(map[string]any)
	content, ok := lastMsg["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("last message content = %#v", lastMsg["content"])
	}
	lastBlock, _ := content[len(content)-1].(map[string]any)
	checkCC("messages[last]", lastBlock["cache_control"])
}

func TestApplyPromptCacheToJSON(t *testing.T) {
	raw := []byte(`{
		"model":"claude",
		"system":[{"type":"text","text":"sys"}],
		"tools":[
			{"name":"a","description":"first"},
			{"name":"b","description":"last"}
		],
		"messages":[
			{"role":"user","content":[{"type":"text","text":"old"}]},
			{"role":"assistant","content":[{"type":"thinking","thinking":"x"}]}
		]
	}`)

	// Disabled leaves input untouched.
	out, injected, err := applyPromptCacheToJSON(raw, (config.PromptCacheConfig{}).Resolved())
	if err != nil || injected != 0 || string(out) != string(raw) {
		t.Fatalf("disabled injection mutated input: injected=%d err=%v", injected, err)
	}

	// Invalid JSON is returned untouched.
	bad := []byte(`not-json`)
	if out, injected, err := applyPromptCacheToJSON(bad, config.PromptCacheConfig{Enabled: true}.Resolved()); err != nil || injected != 0 || string(out) != string(bad) {
		t.Fatalf("invalid JSON should pass through: injected=%d err=%v out=%s", injected, err, out)
	}

	pc := config.PromptCacheConfig{Enabled: true, TTL: "5m", MaxBreakpoints: 4}.Resolved()
	out, injected, err = applyPromptCacheToJSON(raw, pc)
	if err != nil {
		t.Fatalf("inject: %v", err)
	}
	if injected != 3 {
		t.Fatalf("injected = %d, want 3", injected)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal injected JSON: %v", err)
	}
	tools := got["tools"].([]any)
	lastTool := tools[len(tools)-1].(map[string]any)
	cc, _ := lastTool["cache_control"].(map[string]any)
	if cc == nil || cc["type"] != "ephemeral" {
		t.Fatalf("last tool cache_control = %#v", lastTool["cache_control"])
	}
	if _, hasTTL := cc["ttl"]; hasTTL {
		t.Fatalf("5m cache_control must omit ttl: %#v", cc)
	}
	sys := got["system"].([]any)[0].(map[string]any)
	if sys["cache_control"] == nil {
		t.Fatalf("system cache_control missing: %#v", sys)
	}
	// Last message holds only an uncacheable thinking block, so the earlier
	// message's cacheable block receives the breakpoint.
	msgs := got["messages"].([]any)
	firstContent := msgs[0].(map[string]any)["content"].([]any)
	if firstContent[0].(map[string]any)["cache_control"] == nil {
		t.Fatalf("earlier message block did not receive cache_control: %#v", msgs)
	}
	if msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)["cache_control"] != nil {
		t.Fatalf("thinking block must not receive cache_control: %#v", msgs[1])
	}

	// Explicit breakpoints are preserved and count toward the budget.
	explicit := []byte(`{
		"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],
		"tools":[{"name":"a","cache_control":{"type":"ephemeral","ttl":"1h"}}],
		"messages":[{"role":"user","content":"hello"}]
	}`)
	out, injected, err = applyPromptCacheToJSON(explicit, config.PromptCacheConfig{Enabled: true, MaxBreakpoints: 2}.Resolved())
	if err != nil || injected != 0 || string(out) != string(explicit) {
		t.Fatalf("budget exhausted should not inject: injected=%d err=%v out=%s", injected, err, out)
	}
	out, injected, err = applyPromptCacheToJSON(explicit, config.PromptCacheConfig{Enabled: true, TTL: "1h", MaxBreakpoints: 3}.Resolved())
	if err != nil || injected != 1 {
		t.Fatalf("unexpected injection with remaining budget: injected=%d err=%v", injected, err)
	}
	got = nil
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal explicit JSON: %v", err)
	}
	tools = got["tools"].([]any)
	if tools[0].(map[string]any)["cache_control"].(map[string]any)["ttl"] != "1h" {
		t.Fatalf("explicit tool cache_control was overwritten: %#v", tools[0])
	}
	content := got["messages"].([]any)[0].(map[string]any)["content"].([]any)
	cc = content[0].(map[string]any)["cache_control"].(map[string]any)
	if cc["type"] != "ephemeral" || cc["ttl"] != "1h" {
		t.Fatalf("injected message cache_control = %#v", cc)
	}

	// Sub-switch disabling messages prevents message injection.
	off := false
	pc = config.PromptCacheConfig{Enabled: true, InjectMessages: &off}.Resolved()
	out, injected, err = applyPromptCacheToJSON(explicit, pc)
	if err != nil || injected != 0 {
		// system/tools already explicit, messages disabled -> nothing to inject
		t.Fatalf("messages-disabled injection: injected=%d err=%v out=%s", injected, err, out)
	}

	// max_breakpoints=1 limits injection to tools only.
	pc = config.PromptCacheConfig{Enabled: true, MaxBreakpoints: 1}.Resolved()
	out, injected, err = applyPromptCacheToJSON(raw, pc)
	if err != nil || injected != 1 {
		t.Fatalf("max_breakpoints=1: injected=%d err=%v", injected, err)
	}

	// An explicit cache_control on the selected anchor suppresses injection
	// rather than creating an additional breakpoint at an earlier block.
	anchored := []byte(`{
		"system":[
			{"type":"text","text":"earlier"},
			{"type":"text","text":"last","cache_control":{"type":"ephemeral"}}
		],
		"messages":[
			{"role":"user","content":[
				{"type":"text","text":"earlier"},
				{"type":"text","text":"last","cache_control":{"type":"ephemeral"}}
			]}
		]
	}`)
	out, injected, err = applyPromptCacheToJSON(anchored, config.PromptCacheConfig{Enabled: true, MaxBreakpoints: 4}.Resolved())
	if err != nil || injected != 0 || string(out) != string(anchored) {
		t.Fatalf("explicit anchors should suppress injection: injected=%d err=%v out=%s", injected, err, out)
	}

	// JSON Schema properties that happen to be named cache_control must not
	// consume the breakpoint budget.
	schemaNoise := map[string]any{
		"tools": []any{map[string]any{
			"name": "t",
			"input_schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"cache_control": map[string]any{"type": "string"},
				},
			},
		}},
	}
	if got := countCacheControlPoints(schemaNoise); got != 0 {
		t.Fatalf("schema cache_control property counted as breakpoint: %d", got)
	}

	// The 1h TTL beta header is added and merged without duplicates.
	h := http.Header{}
	applyPromptCacheBetaHeader(&h, &RelayInfo{})
	if h.Get("Anthropic-Beta") != "" {
		t.Fatalf("beta header unexpectedly set: %q", h.Get("Anthropic-Beta"))
	}
	applyPromptCacheBetaHeader(&h, &RelayInfo{PromptCacheExtendedTTL: true})
	if h.Get("Anthropic-Beta") != anthropicExtendedCacheTTLBeta {
		t.Fatalf("beta header = %q", h.Get("Anthropic-Beta"))
	}
	h = http.Header{}
	h.Set("Anthropic-Beta", "some-other-beta")
	applyPromptCacheBetaHeader(&h, &RelayInfo{PromptCacheExtendedTTL: true})
	applyPromptCacheBetaHeader(&h, &RelayInfo{PromptCacheExtendedTTL: true})
	if got := h.Get("Anthropic-Beta"); got != "some-other-beta,"+anthropicExtendedCacheTTLBeta {
		t.Fatalf("merged beta header = %q", got)
	}
}

func TestCanonicalCacheBodyMatchesJSONRoundTrip(t *testing.T) {
	legacy := func(body []byte) []byte {
		t.Helper()
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("legacy decode %s: %v", body, err)
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			t.Fatalf("legacy trailing data in %s: %v", body, err)
		}
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("legacy marshal %s: %v", body, err)
		}
		return out
	}
	cases := []string{
		`{"b":1,"a":2,"nested":{"z":[1,2,{"y":true,"x":null}],"a":"v"}}`,
		` { "html" : "<a href=\"x\">&</a>", "ws" : " tab\tline\n" } `,
		`{"esc":"\u2028\u2029\u003c\u003e\u0026\/\b\f\r\u0001","uni":"中文😀","sur":"\ud83d\ude00"}`,
		`{"nums":[0,-0,1.50,1e10,1E+10,1e-7,123456789012345678901234567890,-0.0,1.7976931348623157e308]}`,
		`{"dup":1,"dup":2,"a":3}`,
		`[{},[],{"k":"v"},[true,false,null]]`,
		`{"empty":"","slash":"a/b","quote":"a\"b","back":"a\\b"}`,
	}
	for _, tc := range cases {
		body := []byte(tc)
		got := canonicalCacheBody(body)
		want := legacy(body)
		if !bytes.Equal(got, want) {
			t.Fatalf("canonical mismatch for %s:\ngot:  %s\nwant: %s", tc, got, want)
		}
	}
	literalLS := []byte("{\"lit\":\"\u2028\u2029\"}")
	if got, want := canonicalCacheBody(literalLS), legacy(literalLS); !bytes.Equal(got, want) {
		t.Fatalf("canonical mismatch for literal U+2028/U+2029:\ngot:  %s\nwant: %s", got, want)
	}
	for _, invalid := range []string{`{"a":`, `{} {}`, `{"a":1,}`, `{"a":01}`, ` 123`, `"str"`} {
		body := []byte(invalid)
		if got := canonicalCacheBody(body); !bytes.Equal(got, body) {
			t.Fatalf("invalid input %s altered: %s", invalid, got)
		}
	}
}

func TestExtractAndRewriteModelTolerantProbe(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantModel  string
		wantStream bool
	}{
		{"non-string model and stream", `{"model":123,"stream":"yes","input":"hi"}`, "", false},
		{"null model and bool stream", `{"model":null,"stream":true}`, "", true},
		{"normal model", `{"model":"__probe_model_no_alias__","stream":true}`, "__probe_model_no_alias__", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			model, stream, outBody, outContentType, err := extractAndRewriteModel(body, "application/json")
			if err != nil {
				t.Fatalf("extractAndRewriteModel error: %v", err)
			}
			if model != tc.wantModel || stream != tc.wantStream {
				t.Fatalf("model=%q stream=%v, want %q %v", model, stream, tc.wantModel, tc.wantStream)
			}
			if !bytes.Equal(outBody, body) || outContentType != "application/json" {
				t.Fatalf("unexpected body/content-type rewrite: %s %q", outBody, outContentType)
			}
		})
	}
	if _, _, _, _, err := extractAndRewriteModel([]byte(`{"model":`), "application/json"); err == nil {
		t.Fatal("expected error for malformed JSON body")
	}
}

func TestResponseCachePassthroughEndpoints(t *testing.T) {
	var mu sync.Mutex
	counts := make(map[string]int)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","embedding":[0.1,0.2],"index":0}],"model":"stub","usage":{"prompt_tokens":2,"total_tokens":2}}`))
		case strings.HasSuffix(r.URL.Path, "/responses/compact"):
			_, _ = w.Write([]byte(`{"id":"cmp_test","object":"response.compaction","output":[],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`))
		case strings.HasSuffix(r.URL.Path, "/responses"):
			_, _ = w.Write([]byte(`{"id":"resp_test","object":"response","created_at":1,"status":"completed","model":"stub","output":[{"type":"message","id":"msg_test","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer upstream.Close()

	setupCacheRelay(t, upstream.URL, func(cfg *config.Config) {
		cfg.ResponseCache = config.ResponseCacheConfig{Enabled: true, TTL: "1m", MaxEntries: 10, MaxEntryBytes: 1 << 20}
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)

	cases := []struct {
		path string
		body string
		key  string
	}{
		{"/v1/embeddings", `{"model":"gpt-4o","input":"hello"}`, "/v1/embeddings"},
		{"/v1/responses", `{"model":"gpt-4o","input":"hi"}`, "/v1/responses"},
		{"/v1/responses/compact", `{"model":"gpt-4o","input":"hi"}`, "/v1/responses/compact"},
	}
	for _, tc := range cases {
		mu.Lock()
		before := counts[tc.key]
		mu.Unlock()
		w1 := postRelay(router, tc.path, tc.body, nil)
		if w1.Code != http.StatusOK || w1.Header().Get("X-Response-Cache") != "MISS" {
			t.Fatalf("%s first: status=%d header=%q body=%s", tc.path, w1.Code, w1.Header().Get("X-Response-Cache"), w1.Body.String())
		}
		w2 := postRelay(router, tc.path, tc.body, nil)
		if w2.Code != http.StatusOK || w2.Header().Get("X-Response-Cache") != "HIT" {
			t.Fatalf("%s second: status=%d header=%q body=%s", tc.path, w2.Code, w2.Header().Get("X-Response-Cache"), w2.Body.String())
		}
		if w2.Body.String() != w1.Body.String() {
			t.Fatalf("%s cached body mismatch:\ngot:  %s\nwant: %s", tc.path, w2.Body.String(), w1.Body.String())
		}
		mu.Lock()
		after := counts[tc.key]
		mu.Unlock()
		if after-before != 1 {
			t.Fatalf("%s upstream calls = %d, want 1", tc.path, after-before)
		}
	}
}

func benchmarkChatBody() string {
	prompt := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 40)
	return `{"model":"gpt-4o","messages":[{"role":"user","content":"` + prompt + `"}]}`
}

func BenchmarkRelayHTTPNoCache(b *testing.B) {
	_ = logger.Init(logger.Config{Level: "error"})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-bench","object":"chat.completion","created":1,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"benchmark response"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}`))
	}))
	defer upstream.Close()
	setupCacheRelay(b, upstream.URL, func(cfg *config.Config) {
		cfg.ResponseCache.Enabled = false
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	body := benchmarkChatBody()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := postRelay(router, "/v1/chat/completions", body, nil)
		if w.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkResponseCacheHTTPHit(b *testing.B) {
	_ = logger.Init(logger.Config{Level: "error"})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-bench","object":"chat.completion","created":1,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"benchmark response"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}`))
	}))
	defer upstream.Close()
	setupCacheRelay(b, upstream.URL, func(cfg *config.Config) {
		cfg.ResponseCache = config.ResponseCacheConfig{
			Enabled:       true,
			TTL:           "5m",
			MaxEntries:    1000,
			MaxEntryBytes: 1 << 20,
			MaxTotalBytes: 64 << 20,
			Backend:       "memory",
		}
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	body := benchmarkChatBody()
	if w := postRelay(router, "/v1/chat/completions", body, nil); w.Code != http.StatusOK || w.Header().Get("X-Response-Cache") != "MISS" {
		b.Fatalf("warmup miss failed: status=%d header=%q body=%s", w.Code, w.Header().Get("X-Response-Cache"), w.Body.String())
	}
	if w := postRelay(router, "/v1/chat/completions", body, nil); w.Code != http.StatusOK || w.Header().Get("X-Response-Cache") != "HIT" {
		b.Fatalf("warmup hit failed: status=%d header=%q", w.Code, w.Header().Get("X-Response-Cache"))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := postRelay(router, "/v1/chat/completions", body, nil)
		if w.Code != http.StatusOK || w.Header().Get("X-Response-Cache") != "HIT" {
			b.Fatalf("status=%d header=%q body=%s", w.Code, w.Header().Get("X-Response-Cache"), w.Body.String())
		}
	}
}

func BenchmarkResponseCacheHTTPMissUniqueBody(b *testing.B) {
	_ = logger.Init(logger.Config{Level: "error"})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-bench","object":"chat.completion","created":1,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"benchmark response"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}`))
	}))
	defer upstream.Close()
	setupCacheRelay(b, upstream.URL, func(cfg *config.Config) {
		cfg.ResponseCache = config.ResponseCacheConfig{
			Enabled:       true,
			TTL:           "5m",
			MaxEntries:    1000,
			MaxEntryBytes: 1 << 20,
			MaxTotalBytes: 64 << 20,
			Backend:       "memory",
		}
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	prefix := `{"model":"gpt-4o","messages":[{"role":"user","content":"bench-`
	suffix := `"}]}`

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		body := prefix + strconv.Itoa(i) + suffix
		w := postRelay(router, "/v1/chat/completions", body, nil)
		if w.Code != http.StatusOK || w.Header().Get("X-Response-Cache") != "MISS" {
			b.Fatalf("status=%d header=%q body=%s", w.Code, w.Header().Get("X-Response-Cache"), w.Body.String())
		}
	}
}

func TestResponseCacheIsolatesAgentAndHeaderPolicy(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatResponse("ua=" + r.Header.Get("User-Agent"))))
	}))
	defer upstream.Close()

	setupCacheRelay(t, upstream.URL, func(cfg *config.Config) {
		cfg.ResponseCache = config.ResponseCacheConfig{
			Enabled:       true,
			TTL:           "1m",
			MaxEntries:    10,
			MaxEntryBytes: 1 << 20,
			MaxTotalBytes: 1 << 20,
			Backend:       "memory",
		}
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"agent cache"}]}`

	w1 := postRelay(router, "/v1/chat/completions", body, map[string]string{"User-Agent": "agent-a/1.0"})
	if w1.Code != http.StatusOK || w1.Header().Get("X-Response-Cache") != "MISS" {
		t.Fatalf("agent-a first: status=%d header=%q body=%s", w1.Code, w1.Header().Get("X-Response-Cache"), w1.Body.String())
	}
	w2 := postRelay(router, "/v1/chat/completions", body, map[string]string{"User-Agent": "agent-b/1.0"})
	if w2.Code != http.StatusOK || w2.Header().Get("X-Response-Cache") != "MISS" {
		t.Fatalf("agent-b first: status=%d header=%q body=%s", w2.Code, w2.Header().Get("X-Response-Cache"), w2.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls=%d, want 2 isolated agent entries", calls.Load())
	}
	if w1.Body.String() == w2.Body.String() {
		t.Fatalf("different agents shared cached response: %q", w1.Body.String())
	}
	w3 := postRelay(router, "/v1/chat/completions", body, map[string]string{"User-Agent": "agent-a/1.0"})
	if w3.Code != http.StatusOK || w3.Header().Get("X-Response-Cache") != "HIT" {
		t.Fatalf("agent-a repeat: status=%d header=%q", w3.Code, w3.Header().Get("X-Response-Cache"))
	}
	if calls.Load() != 2 || w3.Body.String() != w1.Body.String() {
		t.Fatalf("agent-a repeat calls=%d body=%q want %q", calls.Load(), w3.Body.String(), w1.Body.String())
	}

	// Header policy operations also participate in the cache key.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "agent-a/1.0")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req
	infoA := &RelayInfo{
		AgentType:    "agent-a",
		AgentVersion: "1.0",
		headerOps:    compileHeaderOps(nil, map[string]string{"X-Policy": "a"}, nil),
	}
	infoB := &RelayInfo{
		AgentType:    "agent-a",
		AgentVersion: "1.0",
		headerOps:    compileHeaderOps(nil, map[string]string{"X-Policy": "b"}, nil),
	}
	if buildResponseCacheKey(c, infoA, []byte(body), "gpt-4o") == buildResponseCacheKey(c, infoB, []byte(body), "gpt-4o") {
		t.Fatal("header policy differences did not change response cache key")
	}
}

func BenchmarkApplyPromptCacheToJSON(b *testing.B) {
	raw := []byte(`{
		"model":"claude-3-5-sonnet-20241022",
		"max_tokens":4096,
		"system":[{"type":"text","text":"` + strings.Repeat("system prompt ", 100) + `"}],
		"tools":[{"name":"lookup","description":"lookup data","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}],
		"messages":[
			{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("user context ", 100) + `"}]},
			{"role":"assistant","content":[{"type":"text","text":"ok"}]},
			{"role":"user","content":"` + strings.Repeat("last question ", 20) + `"}
		]
	}`)
	pc := config.PromptCacheConfig{Enabled: true, TTL: "1h", MaxBreakpoints: 4}.Resolved()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, injected, err := applyPromptCacheToJSON(raw, pc)
		if err != nil || injected != 3 || len(out) == 0 {
			b.Fatalf("injected=%d err=%v", injected, err)
		}
	}
}
