package relay

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/service"
)

// TestIntegration_ProxyWithConfig tests the proxy with the actual config.yaml
// to verify Claude, Codex, etc. tools work correctly.
func TestIntegration_ProxyWithConfig(t *testing.T) {
	// Use test config file
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}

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
				"model":  "claude-3-5-sonnet-20241022",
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
				"model":  "gpt-4o",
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
				"model":  "gpt-4o",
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
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}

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
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}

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
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}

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
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}

	if cfg == nil {
		t.Fatal("config not loaded")
	}

	// Test that thinking suffix is parsed correctly
	tests := []struct {
		model        string
		expectedBase string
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
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}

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
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}

	channel.Init(cfg)
	SetConfig(cfg)

	// Test Claude API endpoint with model alias
	body := map[string]any{
		"model":  "claude-3-5-sonnet-20241022",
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
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}

	channel.Init(cfg)
	SetConfig(cfg)

	// Test OpenAI endpoint with model alias
	body := map[string]any{
		"model":  "gpt-4o",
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
	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}

	channel.Init(cfg)
	SetConfig(cfg)

	// Test Codex endpoint with model alias
	body := map[string]any{
		"model":  "gpt-4o",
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