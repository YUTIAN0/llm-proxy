package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
)

func sensitiveBool(v bool) *bool { return &v }

func sensitiveTestConfig(upstreamURL string, mutate func(*config.SensitiveFilterConfig)) *config.Config {
	sf := config.SensitiveFilterConfig{Enabled: true}
	if mutate != nil {
		mutate(&sf)
	}
	return &config.Config{
		DefaultChannel:  "a",
		Channels:        []config.ChannelConfig{{Name: "a", BaseURL: upstreamURL, Format: "openai", Models: []string{"m"}}},
		SensitiveFilter: sf,
	}
}

func TestSensitive_NonStreamFilterAndRestore(t *testing.T) {
	var upstreamBody atomic.Value
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upstreamBody.Store(string(b))
		var req map[string]any
		_ = json.Unmarshal(b, &req)
		content := ""
		if msgs, ok := req["messages"].([]any); ok && len(msgs) > 0 {
			if m, ok := msgs[0].(map[string]any); ok {
				content, _ = m["content"].(string)
			}
		}
		// Echo the tokenized prompt plus a new email address.
		resp := map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": content + " new@example.com"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer stub.Close()

	router := setupFeatureRouter(t, sensitiveTestConfig(stub.URL, nil))
	body := `{"model":"m","messages":[{"role":"user","content":"password=Sup3rSecret123 email alice@example.com"}]}`
	w := doFeatureRequest(router, "POST", "/v1/chat/completions", body, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	up, _ := upstreamBody.Load().(string)
	for _, leak := range []string{"Sup3rSecret123", "alice@example.com"} {
		if strings.Contains(up, leak) {
			t.Fatalf("upstream request leaked %q: %s", leak, up)
		}
	}
	if !strings.Contains(up, "[REDACTED_PASSWORD_") || !strings.Contains(up, "[REDACTED_EMAIL_") {
		t.Fatalf("upstream request missing tokens: %s", up)
	}
	clientBody := w.Body.String()
	if !strings.Contains(clientBody, "Sup3rSecret123") || !strings.Contains(clientBody, "alice@example.com") {
		t.Fatalf("client response did not restore request secrets: %s", clientBody)
	}
	if strings.Contains(clientBody, "new@example.com") || !strings.Contains(clientBody, "[REDACTED_EMAIL]") {
		t.Fatalf("response filter did not redact new PII: %s", clientBody)
	}
}

func TestSensitive_StreamingCrossChunkRestore(t *testing.T) {
	var requestFiltered atomic.Bool
	ready := make(chan string, 1)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodyStr := string(b)
		if strings.Contains(bodyStr, "Sup3rSecret123") || !strings.Contains(bodyStr, "[REDACTED_PASSWORD_") {
			http.Error(w, "request not filtered", http.StatusBadRequest)
			return
		}
		requestFiltered.Store(true)
		tok := regexp.MustCompile(`\[REDACTED_PASSWORD_\d+\]`).FindString(bodyStr)
		ready <- tok
		mid := len(tok) / 2
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		events := []string{
			`{"id":"1","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
			`{"id":"1","choices":[{"index":0,"delta":{"content":"got "}}]}`,
			`{"id":"1","choices":[{"index":0,"delta":{"content":"` + tok[:mid] + `"}}]}`,
			`{"id":"1","choices":[{"index":0,"delta":{"content":"` + tok[mid:] + `"}}]}`,
			`{"id":"1","choices":[{"index":0,"delta":{"content":" mail bob@exa"}}]}`,
			`{"id":"1","choices":[{"index":0,"delta":{"content":"mple.com"}}]}`,
			`{"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`[DONE]`,
		}
		for _, ev := range events {
			fmt.Fprintf(w, "data: %s\n\n", ev)
			flusher.Flush()
		}
	}))
	defer stub.Close()

	cfg := sensitiveTestConfig(stub.URL, func(sf *config.SensitiveFilterConfig) {
		sf.Limits.StreamWindowBytes = 16
	})
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"my secret password=Sup3rSecret123"}]}`
	w := doFeatureRequest(router, "POST", "/v1/chat/completions", body, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !requestFiltered.Load() {
		t.Fatalf("upstream did not see filtered request")
	}
	var content strings.Builder
	sawDone := false
	for _, block := range strings.Split(strings.TrimSpace(w.Body.String()), "\n\n") {
		idx := strings.Index(block, "data: ")
		if idx < 0 {
			continue
		}
		payload := strings.TrimSpace(block[idx+len("data: "):])
		if payload == "[DONE]" {
			sawDone = true
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			t.Fatalf("invalid SSE JSON %q: %v", payload, err)
		}
		choices, _ := obj["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		if delta, ok := choices[0].(map[string]any)["delta"].(map[string]any); ok {
			if c, ok := delta["content"].(string); ok {
				content.WriteString(c)
			}
		}
	}
	if !sawDone {
		t.Fatalf("missing [DONE]: %s", w.Body.String())
	}
	got := content.String()
	want := "got Sup3rSecret123 mail [REDACTED_EMAIL]"
	if got != want {
		t.Fatalf("stream content mismatch:\n got: %q\nwant: %q\nraw: %s", got, want, w.Body.String())
	}
}

func TestSensitive_NonStandardRequestCompatible(t *testing.T) {
	var upstreamBody atomic.Value
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upstreamBody.Store(string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer stub.Close()
	router := setupFeatureRouter(t, sensitiveTestConfig(stub.URL, nil))

	// Non-JSON passthrough body must be forwarded untouched.
	raw := `not-json password=literal-value`
	req := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(raw))
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusOK {
		t.Fatalf("unexpected status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Code == http.StatusOK {
		if got, _ := upstreamBody.Load().(string); got != raw {
			t.Fatalf("non-standard passthrough body changed: got %q want %q", got, raw)
		}
	}

	// Invalid JSON to the chat endpoint keeps the existing 400 behavior (no 413/500).
	w := doFeatureRequest(router, "POST", "/v1/chat/completions", `{"password":`, "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestSensitive_VaultLimitReturns413(t *testing.T) {
	var called atomic.Bool
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer stub.Close()
	cfg := sensitiveTestConfig(stub.URL, func(sf *config.SensitiveFilterConfig) {
		sf.Limits.MaxTokens = 1
	})
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"m","messages":[{"role":"user","content":"password=oneSecret api_key=twoSecret"}]}`
	w := doFeatureRequest(router, "POST", "/v1/chat/completions", body, "")
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "sensitive_filter_limit_exceeded") {
		t.Fatalf("missing error code: %s", w.Body.String())
	}
	if called.Load() {
		t.Fatal("upstream must not be called when vault limit is exceeded")
	}
}

func TestSensitive_PassthroughFilterAndBinaryUntouched(t *testing.T) {
	var upstreamBody atomic.Value
	binaryPayload := []byte{0x89, 'P', 'N', 'G', 0x00, 0xff, 0x10, 0x20, 'p', 'a', 's', 's'}
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upstreamBody.Store(string(b))
		if strings.Contains(r.URL.Path, "/audio/speech") {
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write(binaryPayload)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer stub.Close()
	router := setupFeatureRouter(t, sensitiveTestConfig(stub.URL, nil))

	w := doFeatureRequest(router, "POST", "/v1/embeddings", `{"model":"m","input":"email a@b.com","api_key":"topsecret"}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	up, _ := upstreamBody.Load().(string)
	if strings.Contains(up, "a@b.com") || strings.Contains(up, "topsecret") {
		t.Fatalf("passthrough request leaked secret: %s", up)
	}
	if !strings.Contains(up, "[REDACTED_EMAIL_") || !strings.Contains(up, "[REDACTED_SECRET_") {
		t.Fatalf("passthrough request missing tokens: %s", up)
	}

	// Binary response must pass through byte-for-byte.
	rec := doFeatureRequest(router, "POST", "/v1/audio/speech", `{"model":"m","input":"hello"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("audio status=%d body=%s", rec.Code, rec.Body.String())
	}
	if string(rec.Body.Bytes()) != string(binaryPayload) {
		t.Fatalf("binary response was modified: got %q want %q", rec.Body.Bytes(), binaryPayload)
	}
}

func TestSensitive_DisabledByDefault(t *testing.T) {
	var upstreamBody atomic.Value
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upstreamBody.Store(string(b))
		_, _ = w.Write([]byte(openAIChatResponse("email a@b.com")))
	}))
	defer stub.Close()
	cfg := &config.Config{
		DefaultChannel: "a",
		Channels:       []config.ChannelConfig{{Name: "a", BaseURL: stub.URL, Format: "openai", Models: []string{"m"}}},
	}
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"m","messages":[{"role":"user","content":"password=keepme secret"}]}`
	w := doFeatureRequest(router, "POST", "/v1/chat/completions", body, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if up, _ := upstreamBody.Load().(string); !strings.Contains(up, "password=keepme") {
		t.Fatalf("disabled filter altered request: %s", up)
	}
	if !strings.Contains(w.Body.String(), "email a@b.com") {
		t.Fatalf("disabled filter altered response: %s", w.Body.String())
	}
}

func TestSensitive_RequestDisabledResponseFilterStillApplies(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(openAIChatResponse("contact leak@example.com")))
	}))
	defer stub.Close()
	cfg := sensitiveTestConfig(stub.URL, func(sf *config.SensitiveFilterConfig) {
		sf.Request.Enabled = sensitiveBool(false)
	})
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	w := doFeatureRequest(router, "POST", "/v1/chat/completions", body, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "leak@example.com") {
		t.Fatalf("response filter did not apply when request filter disabled: %s", w.Body.String())
	}
}

func TestSensitive_ClaudeStreamDebugLogRedacted(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "debug.log")
	if err := logger.Init(logger.Config{Level: "debug", Format: "json", File: logPath}); err != nil {
		t.Fatalf("logger.Init: %v", err)
	}
	t.Cleanup(func() {
		_ = logger.Init(logger.Config{Level: "info"})
	})

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodyStr := string(b)
		if strings.Contains(bodyStr, "alice@example.com") || !strings.Contains(bodyStr, "[REDACTED_EMAIL_") {
			http.Error(w, "request not filtered: "+bodyStr, http.StatusBadRequest)
			return
		}
		var req map[string]any
		_ = json.Unmarshal(b, &req)
		content := ""
		if msgs, ok := req["messages"].([]any); ok && len(msgs) > 0 {
			if m, ok := msgs[0].(map[string]any); ok {
				content, _ = m["content"].(string)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunk, _ := json.Marshal(map[string]any{
			"id": "1", "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": content + " contact new@example.com"}}},
		})
		finish := `{"id":"1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
		fmt.Fprintf(w, "data: %s\n\n", chunk)
		flusher.Flush()
		fmt.Fprintf(w, "data: %s\n\n", finish)
		flusher.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer stub.Close()

	cfg := sensitiveTestConfig(stub.URL, nil)
	cfg.Channels[0].Models = []string{"m"}
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"my email alice@example.com"}]}`
	w := doFeatureRequest(router, "POST", "/v1/messages", body, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	clientBody := w.Body.String()
	if !strings.Contains(clientBody, "alice@example.com") {
		t.Fatalf("request email not restored in Claude stream: %s", clientBody)
	}
	if strings.Contains(clientBody, "new@example.com") || !strings.Contains(clientBody, "[REDACTED_EMAIL]") {
		t.Fatalf("new email not filtered in Claude stream: %s", clientBody)
	}
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read debug log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "client SSE event") {
		t.Fatalf("debug log did not capture client SSE events: %s", logText)
	}
	for _, leak := range []string{"alice@example.com", "new@example.com"} {
		if strings.Contains(logText, leak) {
			t.Fatalf("debug log leaked %q: %s", leak, logText)
		}
	}
	if !strings.Contains(logText, "[REDACTED_EMAIL]") {
		t.Fatalf("debug log missing redaction marker: %s", logText)
	}
}
