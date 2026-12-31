package relay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/service"
)

// loadStubConfig loads test_config.yaml and points every channel's base_url at
// a local httptest stub so integration tests never touch the network.
func loadStubConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}
	stubURL := newStubUpstream(t)
	for i := range cfg.Channels {
		cfg.Channels[i].BaseURL = stubURL
	}
	return cfg
}

// newStubUpstream starts a local stub that speaks the OpenAI Chat/Responses,
// Claude Messages, and Gemini formats well enough for relay integration tests.
func newStubUpstream(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		stream, _ := req["stream"].(bool)
		p := r.URL.Path

		switch {
		case strings.HasSuffix(p, "/chat/completions"):
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"id\":\"chatcmpl-test\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"stub\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\n")
				fmt.Fprint(w, "data: {\"id\":\"chatcmpl-test\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"stub\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-test","object":"chat.completion","created":1,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))

		case strings.HasSuffix(p, "/messages"):
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_test\",\"model\":\"stub\",\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n")
				fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
				fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n")
				fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
				fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n")
				fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg_test","type":"message","role":"assistant","model":"stub","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`))

		case strings.Contains(p, ":streamGenerateContent"), strings.HasSuffix(p, ":generateContent"):
			if strings.Contains(p, ":streamGenerateContent") {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hi\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":1,\"totalTokenCount\":4}}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}`))

		case strings.HasSuffix(p, "/responses/compact"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"cmp_test","object":"response.compaction","output":[],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`))

		case strings.HasSuffix(p, "/responses"):
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_test\",\"object\":\"response\",\"status\":\"in_progress\",\"output\":[]}}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_test\",\"status\":\"in_progress\",\"role\":\"assistant\",\"content\":[]}}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"item_id\":\"msg_test\",\"delta\":\"hi\"}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_test\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_test\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}],\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_test","object":"response","created_at":1,"status":"completed","model":"stub","output":[{"type":"message","id":"msg_test","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`))

		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestIntegration_ProxyWithConfig tests the proxy with the actual config.yaml
// to verify Claude, Codex, etc. tools work correctly.
func TestIntegration_ProxyWithConfig(t *testing.T) {
	// Use test config file
	cfg := loadStubConfig(t)

	// Initialize channel and relay
	channel.Init(cfg)
	SetConfig(cfg)
	service.InitTokenEncoders()

	// Set up a Gin router for testing
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)

	// Test cases for different API tools
	testCases := []struct {
		name       string
		path       string
		apiKey     string
		model      string
		body       map[string]any
		expectCode int
	}{
		{
			name:   "Claude with model alias",
			path:   "/v1/chat/completions",
			apiKey: "test-key-1",
			model:  "claude-3-5-sonnet-20241022",
			body: map[string]any{
				"model": "claude-3-5-sonnet-20241022",
				"messages": []map[string]any{
					{"role": "user", "content": "Hello, Claude!"},
				},
			},
			expectCode: 200,
		},
		{
			name:   "OpenAI with model alias",
			path:   "/v1/chat/completions",
			apiKey: "test-key-2",
			model:  "gpt-4o",
			body: map[string]any{
				"model": "gpt-4o",
				"messages": []map[string]any{
					{"role": "user", "content": "Hello, GPT!"},
				},
			},
			expectCode: 200,
		},
		{
			name:   "Full access key",
			path:   "/v1/chat/completions",
			apiKey: "sk-test-full",
			model:  "gpt-4o",
			body: map[string]any{
				"model": "gpt-4o",
				"messages": []map[string]any{
					{"role": "user", "content": "Hello!"},
				},
			},
			expectCode: 200,
		},
		{
			name:       "Invalid API key",
			path:       "/v1/chat/completions",
			apiKey:     "sk-invalid-key",
			model:      "gpt-4o",
			body:       map[string]any{"model": "gpt-4o", "messages": []map[string]any{{"role": "user", "content": "Hello!"}}},
			expectCode: 401,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			bodyBytes, _ := json.Marshal(tc.body)
			req, _ := http.NewRequest("POST", tc.path, bytes.NewBuffer(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tc.apiKey)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != tc.expectCode {
				t.Errorf("expected status %d, got %d", tc.expectCode, w.Code)
			}

			// Log response for debugging
			var resp map[string]any
			if json.Unmarshal(w.Body.Bytes(), &resp) == nil {
				if errMsg, ok := resp["error"].(string); ok {
					t.Logf("Response error: %s", errMsg)
				}
			}
		})
	}
}

// TestIntegration_ModelAliasResolution tests model alias resolution
func TestIntegration_ModelAliasResolution(t *testing.T) {
	cfg := loadStubConfig(t)

	channel.Init(cfg)

	// Test model alias resolution
	tests := []struct {
		input    string
		expected string
	}{
		{"claude-haiku-4-5-20251001", "gpt-4o"},
		{"claude-sonnet-4-6", "gpt-4o"},
		{"claude-3-5-sonnet-20241022", "gpt-4"},
		{"gpt-3.5-turbo", "gpt-4o"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := channel.ResolveModelAlias(tt.input)
			if result != tt.expected {
				t.Errorf("model %s: expected %s, got %s", tt.input, tt.expected, result)
			}
		})
	}
}

// TestIntegration_ChannelRouting tests channel routing based on API keys
func TestIntegration_ChannelRouting(t *testing.T) {
	cfg := loadStubConfig(t)

	channel.Init(cfg)

	// Test default channel
	defaultCh := channel.GetDefault()
	if defaultCh == nil {
		t.Fatal("default channel not found")
	}
	if defaultCh.Name != "test-openai" {
		t.Errorf("expected default channel 'test-openai', got '%s'", defaultCh.Name)
	}

	// Test channel by name
	claudeCh := channel.GetByName("test-claude")
	if claudeCh == nil {
		t.Fatal("claude channel not found")
	}
	if claudeCh.Format != "claude" {
		t.Errorf("expected format 'claude', got '%s'", claudeCh.Format)
	}

	openaiCh := channel.GetByName("test-openai")
	if openaiCh == nil {
		t.Fatal("openai channel not found")
	}
	if openaiCh.Format != "openai" {
		t.Errorf("expected format 'openai', got '%s'", openaiCh.Format)
	}
}

// TestIntegration_RelayHandlerRoutes tests routing of different API types
func TestIntegration_RelayHandlerRoutes(t *testing.T) {
	cfg := loadStubConfig(t)

	channel.Init(cfg)
	SetConfig(cfg)

	// Test different endpoints
	testCases := []struct {
		name   string
		path   string
		method string
		apiKey string
		body   map[string]any
	}{
		{
			name:   "Chat completions endpoint",
			path:   "/v1/chat/completions",
			method: "POST",
			apiKey: "sk-test-full",
			body:   map[string]any{"model": "gpt-4o", "messages": []map[string]any{{"role": "user", "content": "Hello!"}}},
		},
		{
			name:   "Responses endpoint",
			path:   "/v1/responses",
			method: "POST",
			apiKey: "sk-test-full",
			body:   map[string]any{"model": "gpt-4o", "input": "Hello!"},
		},
		{
			name:   "Models endpoint",
			path:   "/v1/models",
			method: "GET",
			apiKey: "sk-test-full",
			body:   nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var req *http.Request
			if tc.body != nil {
				bodyBytes, _ := json.Marshal(tc.body)
				req, _ = http.NewRequest(tc.method, tc.path, bytes.NewBuffer(bodyBytes))
			} else {
				req, _ = http.NewRequest(tc.method, tc.path, nil)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tc.apiKey)

			w := httptest.NewRecorder()
			router := gin.New()
			router.POST("/v1/*path", RelayHandler)
			router.GET("/v1/*path", func(c *gin.Context) {
				// Simulate GET /v1/models
				if c.Param("path") == "/models" || c.Param("path") == "/models/" {
					c.JSON(http.StatusOK, gin.H{"object": "list", "data": []map[string]any{}})
					return
				}
				c.JSON(http.StatusOK, gin.H{"status": "ok"})
			})

			router.ServeHTTP(w, req)

			// Should not return 401 for valid API key
			if w.Code == 401 {
				t.Errorf("unexpected 401 for valid API key")
			}

			t.Logf("Test %s: status %d", tc.name, w.Code)
		})
	}
}

// TestIntegration_ThinkingSuffixWithConfig tests thinking suffix parsing
// with the config.yaml model aliases.
func TestIntegration_ThinkingSuffixWithConfig(t *testing.T) {
	cfg := loadStubConfig(t)

	if cfg == nil {
		t.Fatal("config not loaded")
	}

	// Test that thinking suffix is parsed correctly
	tests := []struct {
		model         string
		expectedBase  string
		expectedLevel string
	}{
		{"Qwen3-32B-thinking", "Qwen3-32B", "high"},
		{"Qwen3-32B-nothinking", "Qwen3-32B", "none"},
		{"Qwen3-32B", "Qwen3-32B", ""},
		{"gpt-4o-thinking", "gpt-4o", "high"},
		{"claude-3-5-sonnet-20241022", "claude-3-5-sonnet-20241022", ""},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			base, level := parseModelThinkingSuffix(tt.model)
			if base != tt.expectedBase {
				t.Errorf("model %s: expected base %s, got %s", tt.model, tt.expectedBase, base)
			}
			if level != tt.expectedLevel {
				t.Errorf("model %s: expected level %s, got %s", tt.model, tt.expectedLevel, level)
			}
		})
	}
}

// TestIntegration_CircuitBreakerWithConfig tests circuit breaker with config
func TestIntegration_CircuitBreakerWithConfig(t *testing.T) {
	cfg := loadStubConfig(t)

	// Test circuit breaker config values
	if cfg.CircuitBreaker.Enabled {
		t.Log("Circuit breaker is enabled")
	}

	// Test creating a circuit breaker with config values
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: cfg.CircuitBreaker.FailThreshold,
		timeout:       10 * time.Second,
		halfOpenMax:   cfg.CircuitBreaker.HalfOpenMax,
	}

	// Test that circuit breaker works with config values
	for i := 0; i < cfg.CircuitBreaker.FailThreshold; i++ {
		cb.RecordFailure()
	}

	if cb.State() != "open" {
		t.Errorf("expected circuit breaker to open after %d failures, got %s", cfg.CircuitBreaker.FailThreshold, cb.State())
	}
}

// TestIntegration_ClaudeAPIEndpoint tests the Claude API endpoint
func TestIntegration_ClaudeAPIEndpoint(t *testing.T) {
	cfg := loadStubConfig(t)

	channel.Init(cfg)
	SetConfig(cfg)

	// Test Claude API endpoint with model alias
	body := map[string]any{
		"model": "claude-3-5-sonnet-20241022",
		"messages": []map[string]any{
			{"role": "user", "content": "Hello, Claude!"},
		},
	}
	bodyBytes, _ := json.Marshal(body)

	req, _ := http.NewRequest("POST", "/v1/chat/completions", bytes.NewBuffer(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-key-1")

	w := httptest.NewRecorder()
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	router.ServeHTTP(w, req)

	t.Logf("Claude API endpoint: status %d", w.Code)

	// Log response body
	var resp map[string]any
	if json.Unmarshal(w.Body.Bytes(), &resp) == nil {
		// Check for error
		if errMsg, ok := resp["error"]; ok {
			t.Logf("Error: %v", errMsg)
		}
	}
}

// TestIntegration_OpenAIEndpoint tests the OpenAI endpoint
func TestIntegration_OpenAIEndpoint(t *testing.T) {
	cfg := loadStubConfig(t)

	channel.Init(cfg)
	SetConfig(cfg)

	// Test OpenAI endpoint with model alias
	body := map[string]any{
		"model": "gpt-4o",
		"messages": []map[string]any{
			{"role": "user", "content": "Hello, GPT!"},
		},
	}
	bodyBytes, _ := json.Marshal(body)

	req, _ := http.NewRequest("POST", "/v1/chat/completions", bytes.NewBuffer(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-key-2")

	w := httptest.NewRecorder()
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	router.ServeHTTP(w, req)

	t.Logf("OpenAI endpoint: status %d", w.Code)

	// Log response body
	var resp map[string]any
	if json.Unmarshal(w.Body.Bytes(), &resp) == nil {
		// Check for error
		if errMsg, ok := resp["error"]; ok {
			t.Logf("Error: %v", errMsg)
		}
	}
}

// TestIntegration_CodexEndpoint tests the Codex endpoint
func TestIntegration_CodexEndpoint(t *testing.T) {
	cfg := loadStubConfig(t)

	channel.Init(cfg)
	SetConfig(cfg)

	// Test Codex endpoint with model alias
	body := map[string]any{
		"model": "gpt-4o",
		"messages": []map[string]any{
			{"role": "user", "content": "Hello, Codex!"},
		},
	}
	bodyBytes, _ := json.Marshal(body)

	req, _ := http.NewRequest("POST", "/v1/chat/completions", bytes.NewBuffer(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-test-full")

	w := httptest.NewRecorder()
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	router.ServeHTTP(w, req)

	t.Logf("Codex endpoint: status %d", w.Code)

	// Log response body
	var resp map[string]any
	if json.Unmarshal(w.Body.Bytes(), &resp) == nil {
		// Check for error
		if errMsg, ok := resp["error"]; ok {
			t.Logf("Error: %v", errMsg)
		}
	}
}

func TestRegression_XChannelRoutingAndThinkingSuffix(t *testing.T) {
	var lastAuth, lastModel, lastPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		lastPath = r.URL.Path
		lastAuth = r.Header.Get("Authorization")
		lastModel, _ = req["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/messages") {
			_, _ = w.Write([]byte(`{"id":"msg_x","type":"message","role":"assistant","model":"stub","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-x","object":"chat.completion","created":1,"model":"stub","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()

	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}
	for i := range cfg.Channels {
		cfg.Channels[i].BaseURL = upstream.URL
	}
	channel.Init(cfg)
	SetConfig(cfg)
	service.InitTokenEncoders()

	router := gin.New()
	router.POST("/v1/*path", RelayHandler)

	send := func(body string, headers map[string]string) *httptest.ResponseRecorder {
		req, _ := http.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-test-full")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// Default routing goes to test-openai (api_key test-key-2).
	w := send(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("default route: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if lastAuth != "Bearer test-key-2" {
		t.Errorf("default route: expected test-openai key, got %q", lastAuth)
	}

	// X-Channel overrides routing to test-claude (api_key test-key-1).
	w = send(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Channel": "test-claude"})
	if w.Code != http.StatusOK {
		t.Fatalf("X-Channel route: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if lastAuth != "Bearer test-key-1" {
		t.Errorf("X-Channel route: expected test-claude key, got %q (path=%s)", lastAuth, lastPath)
	}

	// Thinking suffix must be stripped before reaching upstream.
	w = send(`{"model":"gpt-4o-thinking","messages":[{"role":"user","content":"hi"}]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("thinking suffix: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if lastModel != "gpt-4o" {
		t.Errorf("thinking suffix: expected upstream model gpt-4o, got %q", lastModel)
	}
}

func TestRegression_ResponsesStreamToClaude(t *testing.T) {
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}
	stubURL := newStubUpstream(t)
	for i := range cfg.Channels {
		cfg.Channels[i].BaseURL = stubURL
		if cfg.Channels[i].Name == "test-claude" {
			cfg.Channels[i].Passthrough = "never"
		}
	}
	channel.Init(cfg)
	SetConfig(cfg)
	service.InitTokenEncoders()

	router := gin.New()
	router.POST("/v1/*path", RelayHandler)

	body := `{"model":"claude-3-5-sonnet-20241022","input":"hi","stream":true}`
	req, _ := http.NewRequest("POST", "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-test-full")
	req.Header.Set("X-Channel", "test-claude")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	out := w.Body.String()
	for _, want := range []string{"response.output_text.delta", `"delta":"hi"`, "response.completed"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected stream output to contain %q, got: %s", want, out)
		}
	}
}

func TestRegression_ParamOverrideNestedPaths(t *testing.T) {
	body := map[string]any{
		"generationConfig": map[string]any{
			"temperature":     float64(1.0),
			"maxOutputTokens": float64(100),
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "hello"},
		},
	}
	rules := []config.ParamOverrideRule{
		{Path: "generationConfig.temperature", Mode: "set", Value: 0.2},
		{Path: "generationConfig.topP", Mode: "set", Value: 0.9},
		{Path: "generationConfig.maxOutputTokens", Mode: "delete"},
		{Path: "messages.0.content", Mode: "prepend", Value: "prefix:"},
		{Path: "messages.0.content", Mode: "append", Value: ":suffix"},
	}
	got := ApplyParamOverride(body, rules)

	gen := got["generationConfig"].(map[string]any)
	if gen["temperature"] != 0.2 {
		t.Errorf("expected temperature 0.2, got %v", gen["temperature"])
	}
	if gen["topP"] != 0.9 {
		t.Errorf("expected topP 0.9, got %v", gen["topP"])
	}
	if _, exists := gen["maxOutputTokens"]; exists {
		t.Error("expected maxOutputTokens to be deleted")
	}
	msgs := got["messages"].([]any)
	content := msgs[0].(map[string]any)["content"]
	if content != "prefix:hello:suffix" {
		t.Errorf("expected transformed content, got %v", content)
	}
}

func TestRegression_ClaudeStreamFinishAndToolBlocks(t *testing.T) {
	adaptor := &ClaudeToOpenAIAdaptor{}
	state := &ClaudeStreamState{ToolBlocks: map[int]*ToolBlockState{}}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	toolChunk := func(args string) map[string]any {
		return map[string]any{
			"id": "cmpl-1", "model": "m",
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{
					"tool_calls": []any{map[string]any{
						"index": 0, "id": "call_1",
						"function": map[string]any{"name": "f", "arguments": args},
					}},
				},
			}},
		}
	}
	adaptor.openaiSseToClaudeWithState(c, toolChunk(`{"a":`), state)
	// Repeated id/name must not emit a second content_block_start.
	adaptor.openaiSseToClaudeWithState(c, toolChunk(`1}`), state)
	if got := strings.Count(w.Body.String(), "event: content_block_start"); got != 1 {
		t.Fatalf("expected 1 content_block_start for tool call, got %d: %s", got, w.Body.String())
	}

	// content + finish_reason in the same chunk must both be processed.
	adaptor.openaiSseToClaudeWithState(c, map[string]any{
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{"content": "hi"},
			"finish_reason": "tool_calls",
		}},
	}, state)
	// finish_reason defers message_delta/message_stop until the stream ends so
	// the trailing usage-only chunk can be included.
	adaptor.sendStreamEnd(c, state)

	out := w.Body.String()
	if !strings.Contains(out, `"stop_reason":"tool_use"`) {
		t.Errorf("expected stop_reason tool_use, got: %s", out)
	}
	if !strings.Contains(out, "event: message_stop") {
		t.Errorf("expected message_stop event, got: %s", out)
	}
	// Switching from tool block to text block must close the tool block and use a new index.
	if !strings.Contains(out, `"type":"text_delta","text":"hi"`) {
		t.Errorf("expected text delta, got: %s", out)
	}
	if !strings.Contains(out, `{"type":"content_block_stop","index":0}`) {
		t.Errorf("expected tool block index 0 to be stopped, got: %s", out)
	}
}

func TestRegression_GeminiStreamDeltasAndToolAccumulation(t *testing.T) {
	adaptor := &GeminiToOpenAIAdaptor{}
	state := &geminiStreamState{tools: map[int]*geminiStreamToolCall{}}

	chunk := func(delta map[string]any, finish string) map[string]any {
		choice := map[string]any{"index": 0, "delta": delta}
		if finish != "" {
			choice["finish_reason"] = finish
		}
		return map[string]any{"choices": []any{choice}}
	}
	textOf := func(res map[string]any) string {
		if res == nil {
			return ""
		}
		cands := res["candidates"].([]map[string]any)
		parts := cands[0]["content"].(map[string]any)["parts"].([]map[string]any)
		for _, p := range parts {
			if t, ok := p["text"].(string); ok {
				return t
			}
		}
		return ""
	}

	c1 := adaptor.convertOpenAIStreamChunkToGemini(chunk(map[string]any{"content": "A"}, ""), state)
	c2 := adaptor.convertOpenAIStreamChunkToGemini(chunk(map[string]any{"content": "B"}, ""), state)
	if textOf(c1) != "A" || textOf(c2) != "B" {
		t.Fatalf("expected incremental text deltas A then B, got %q then %q", textOf(c1), textOf(c2))
	}

	adaptor.convertOpenAIStreamChunkToGemini(chunk(map[string]any{
		"tool_calls": []any{map[string]any{
			"index": 0, "id": "call_1",
			"function": map[string]any{"name": "f", "arguments": `{"x":`},
		}},
	}, ""), state)
	final := adaptor.convertOpenAIStreamChunkToGemini(chunk(map[string]any{
		"tool_calls": []any{map[string]any{
			"index":    0,
			"function": map[string]any{"arguments": `1}`},
		}},
	}, "tool_calls"), state)
	if final == nil {
		t.Fatal("expected finish chunk")
	}
	cands := final["candidates"].([]map[string]any)
	parts := cands[0]["content"].(map[string]any)["parts"].([]map[string]any)
	if len(parts) != 1 {
		t.Fatalf("expected 1 accumulated functionCall part, got %d: %v", len(parts), parts)
	}
	fc := parts[0]["functionCall"].(map[string]any)
	if fc["name"] != "f" {
		t.Errorf("expected function name f, got %v", fc["name"])
	}
	args := fc["args"].(map[string]any)
	if args["x"] != float64(1) {
		t.Errorf("expected accumulated args x=1, got %v", args)
	}
}

func TestRegression_GeminiMultipleFunctionResponses(t *testing.T) {
	channel.Init(&config.Config{})
	adaptor := &GeminiToOpenAIAdaptor{}
	body := `{
		"contents": [
			{"role":"model","parts":[
				{"functionCall":{"name":"a","args":{"x":1}}},
				{"functionCall":{"name":"a","args":{"x":2}}}
			]},
			{"role":"user","parts":[
				{"functionResponse":{"name":"a","response":{"r":1}}},
				{"functionResponse":{"name":"a","response":{"r":2}}}
			]}
		]
	}`
	info := &RelayInfo{OriginModel: "m"}
	converted, err := adaptor.ConvertRequest(nil, info, []byte(body))
	if err != nil {
		t.Fatalf("ConvertRequest error: %v", err)
	}
	chatReq := converted.(*dto.OpenAIChatRequest)
	var callIDs []string
	var toolMsgs []dto.OpenAIMessage
	for _, m := range chatReq.Messages {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				callIDs = append(callIDs, tc.ID)
			}
		}
		if m.Role == "tool" {
			toolMsgs = append(toolMsgs, m)
		}
	}
	if len(callIDs) != 2 || len(toolMsgs) != 2 {
		t.Fatalf("expected 2 tool calls and 2 tool results, got calls=%v msgs=%v", callIDs, toolMsgs)
	}
	for i := range callIDs {
		if toolMsgs[i].ToolCallID != callIDs[i] {
			t.Errorf("tool result %d: expected call id %q, got %q", i, callIDs[i], toolMsgs[i].ToolCallID)
		}
	}
}

func TestRegression_ResponsesToolChoiceFlatFormat(t *testing.T) {
	req := &dto.OpenAIResponsesRequest{
		Model:      "claude-4",
		Input:      json.RawMessage(`"hi"`),
		ToolChoice: json.RawMessage(`{"type":"function","name":"get_weather"}`),
	}
	got, err := ResponsesToClaudeRequest(req, "")
	if err != nil {
		t.Fatalf("ResponsesToClaudeRequest error: %v", err)
	}
	tc, ok := got["tool_choice"].(map[string]any)
	if !ok {
		t.Fatalf("expected tool_choice map, got %T", got["tool_choice"])
	}
	if tc["type"] != "tool" || tc["name"] != "get_weather" {
		t.Errorf("expected Claude tool_choice {type:tool,name:get_weather}, got %v", tc)
	}
}

func TestRegression_OpenAIAdaptorRawPassthrough(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("plain-text-body")),
	}
	adaptor := &OpenAIAdaptor{}
	out, err := adaptor.DoResponse(nil, resp, &RelayInfo{})
	if err != nil {
		t.Fatalf("DoResponse error: %v", err)
	}
	if raw, ok := out.(json.RawMessage); !ok || string(raw) != "plain-text-body" {
		t.Errorf("expected raw JSON passthrough, got %T %v", out, out)
	}
}

func TestRegression_GeminiToolResultFunctionName(t *testing.T) {
	req := &dto.OpenAIChatRequest{
		Model: "gemini-pro",
		Messages: []dto.OpenAIMessage{
			{Role: "user", Content: "weather?"},
			{
				Role: "assistant",
				ToolCalls: []dto.ToolCall{{
					ID:       "call_abc123",
					Type:     "function",
					Function: dto.FunctionResponse{Name: "get_weather", Arguments: `{"city":"NYC"}`},
				}},
			},
			{Role: "tool", ToolCallID: "call_abc123", Content: `{"temp":20}`},
		},
	}
	geminiReq, err := CovertOpenAI2Gemini(req)
	if err != nil {
		t.Fatalf("CovertOpenAI2Gemini error: %v", err)
	}
	contents := geminiReq["contents"].([]map[string]any)
	if len(contents) != 3 {
		t.Fatalf("expected 3 contents, got %d", len(contents))
	}
	parts := contents[2]["parts"].([]map[string]any)
	fr, ok := parts[0]["functionResponse"].(map[string]any)
	if !ok {
		t.Fatalf("expected functionResponse part, got %v", parts[0])
	}
	if fr["name"] != "get_weather" {
		t.Errorf("expected functionResponse name get_weather, got %v", fr["name"])
	}
}
