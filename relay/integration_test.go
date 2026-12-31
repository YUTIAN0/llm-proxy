package relay

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/service"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// loadTestConfig loads the test config (pointing channels at a local stub)
// and initializes global state.
func loadTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := loadStubConfig(t)
	// Reset global circuit breakers for each test
	channelCircuitBreakers = sync.Map{}
	SetConfig(cfg)
	channel.Init(cfg)
	return cfg
}

// TestIntegration_CircuitBreakerFromConfig verifies that CircuitBreaker
// is properly configured from config.yaml settings.
func TestIntegration_CircuitBreakerFromConfig(t *testing.T) {
	cfg := loadTestConfig(t)

	// Verify config values parsed correctly
	if cfg.CircuitBreaker.FailThreshold != 3 {
		t.Errorf("expected fail_threshold 3, got %d", cfg.CircuitBreaker.FailThreshold)
	}
	if cfg.CircuitBreaker.Timeout != "10s" {
		t.Errorf("expected timeout '10s', got %s", cfg.CircuitBreaker.Timeout)
	}
	if cfg.CircuitBreaker.HalfOpenMax != 2 {
		t.Errorf("expected half_open_max 2, got %d", cfg.CircuitBreaker.HalfOpenMax)
	}

	// Create a circuit breaker using the config values
	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: cfg.CircuitBreaker.FailThreshold,
		timeout:       10 * time.Second,
		halfOpenMax:   cfg.CircuitBreaker.HalfOpenMax,
	}

	// Test that it opens after 3 failures (from config)
	for i := 0; i < cfg.CircuitBreaker.FailThreshold; i++ {
		cb.RecordFailure()
	}
	if cb.State() != "open" {
		t.Errorf("expected circuit breaker to open after %d failures, got %s", cfg.CircuitBreaker.FailThreshold, cb.State())
	}

	// Wait for timeout and verify half-open with correct max
	timeout, err := time.ParseDuration(cfg.CircuitBreaker.Timeout)
	if err != nil {
		t.Fatalf("failed to parse circuit breaker timeout: %v", err)
	}
	time.Sleep(timeout)
	if cb.State() != "half-open" {
		t.Fatalf("expected circuit breaker half-open after timeout, got %s", cb.State())
	}

	// Should allow 2 requests in half-open (from config)
	if !cb.Allow() {
		t.Error("expected first half-open Allow to succeed")
	}
	if !cb.Allow() {
		t.Error("expected second half-open Allow to succeed")
	}
	if cb.Allow() {
		t.Error("expected third half-open Allow to fail")
	}
}

// TestIntegration_PassthroughControlFromConfig verifies passthrough
// configuration from config.yaml.
func TestIntegration_PassthroughControlFromConfig(t *testing.T) {
	cfg := loadTestConfig(t)

	// Find channels by name and verify passthrough settings
	var claudeCh, openaiCh, responsesCh *config.ChannelConfig
	for i, ch := range cfg.Channels {
		switch ch.Name {
		case "test-claude":
			claudeCh = &cfg.Channels[i]
		case "test-openai":
			openaiCh = &cfg.Channels[i]
		case "test-responses":
			responsesCh = &cfg.Channels[i]
		}
	}

	if claudeCh == nil {
		t.Fatal("test-claude channel not found in config")
	}
	if openaiCh == nil {
		t.Fatal("test-openai channel not found in config")
	}
	if responsesCh == nil {
		t.Fatal("test-responses channel not found in config")
	}

	// Verify passthrough settings
	if claudeCh.Passthrough != "auto" {
		t.Errorf("expected test-claude passthrough 'auto', got '%s'", claudeCh.Passthrough)
	}
	if openaiCh.Passthrough != "always" {
		t.Errorf("expected test-openai passthrough 'always', got '%s'", openaiCh.Passthrough)
	}
	if responsesCh.Passthrough != "never" {
		t.Errorf("expected test-responses passthrough 'never', got '%s'", responsesCh.Passthrough)
	}
}

// TestIntegration_ThinkingSuffixParsingFromConfig verifies that
// model name suffixes are parsed correctly.
func TestIntegration_ThinkingSuffixParsingFromConfig(t *testing.T) {
	cfg := loadTestConfig(t)
	if cfg == nil {
		t.Fatal("config not loaded")
	}

	tests := []struct {
		model         string
		expectedBase  string
		expectedLevel string
	}{
		{"Qwen3-32B-thinking", "Qwen3-32B", "high"},
		{"Qwen3-32B-nothinking", "Qwen3-32B", "none"},
		{"gpt-4o", "gpt-4o", ""},
		{"claude-3-5-sonnet-20241022", "claude-3-5-sonnet-20241022", ""},
		{"Qwen3-32B", "Qwen3-32B", ""},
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

// TestIntegration_RetryConfigFromConfig verifies retry settings from config.
func TestIntegration_RetryConfigFromConfig(t *testing.T) {
	cfg := loadTestConfig(t)

	if !cfg.Retry.Enabled {
		t.Error("expected retry to be enabled")
	}
	if cfg.Retry.MaxAttempts != 3 {
		t.Errorf("expected retry max_attempts 3, got %d", cfg.Retry.MaxAttempts)
	}
	if len(cfg.Retry.StatusCodes) != 5 {
		t.Errorf("expected 5 retry status codes, got %d", len(cfg.Retry.StatusCodes))
	}
	expectedCodes := map[int]bool{429: true, 500: true, 502: true, 503: true, 504: true}
	for _, code := range cfg.Retry.StatusCodes {
		if !expectedCodes[code] {
			t.Errorf("unexpected retry status code: %d", code)
		}
	}
}

// TestIntegration_ModelAliasesFromConfig verifies model alias conversions.
func TestIntegration_ModelAliasesFromConfig(t *testing.T) {
	cfg := loadTestConfig(t)

	tests := []struct {
		input    string
		expected string
	}{
		{"claude-haiku-4-5-20251001", "gpt-4o"},
		{"claude-sonnet-4-6", "gpt-4o"},
		{"claude-3-5-sonnet-20241022", "gpt-4"},
		{"gpt-3.5-turbo", "gpt-4o"},
		{"gpt-4o", "gpt-4o"},
		{"unknown-model", "unknown-model"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result, ok := cfg.ModelAliases[tt.input]
			if !ok {
				// Model not in aliases, should remain unchanged
				result = tt.input
			}
			if result != tt.expected {
				t.Errorf("model %s: expected %s, got %s", tt.input, tt.expected, result)
			}
		})
	}
}

// TestIntegration_ChannelRoutingFromConfig verifies channel routing from config.
func TestIntegration_ChannelRoutingFromConfig(t *testing.T) {
	cfg := loadTestConfig(t)
	channel.Init(cfg)

	// Test default channel
	defaultCh := channel.GetDefault()
	if defaultCh == nil {
		t.Fatal("default channel not found")
	}
	if defaultCh.Name != "test-openai" {
		t.Errorf("expected default channel 'test-openai', got '%s'", defaultCh.Name)
	}

	// Test channel by API key
	ch := channel.GetByAPIKey("test-key-1")
	if ch == nil {
		t.Fatal("channel not found for API key 'test-key-1'")
	}
	if ch.Name != "test-claude" {
		t.Errorf("expected channel 'test-claude', got '%s'", ch.Name)
	}

	ch = channel.GetByAPIKey("test-key-2")
	if ch == nil {
		t.Fatal("channel not found for API key 'test-key-2'")
	}
	if ch.Name != "test-openai" {
		t.Errorf("expected channel 'test-openai', got '%s'", ch.Name)
	}
}

// TestIntegration_APIKeyValidationFromConfig verifies API key validation.
func TestIntegration_APIKeyValidationFromConfig(t *testing.T) {
	cfg := loadTestConfig(t)
	channel.Init(cfg)

	// Valid API key
	ak, ok := channel.ValidateAPIKey("sk-test-full")
	if !ok {
		t.Fatal("expected sk-test-full to be valid")
	}
	if ak.Name != "test-full" {
		t.Errorf("expected name 'test-full', got '%s'", ak.Name)
	}

	// Invalid API key
	_, ok = channel.ValidateAPIKey("invalid-key")
	if ok {
		t.Error("expected invalid-key to be invalid")
	}
}

// TestIntegration_CircuitBreakerReset implements a comprehensive
// circuit breaker state machine test with config values.
func TestIntegration_CircuitBreakerReset(t *testing.T) {
	_ = loadTestConfig(t)

	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 3,
		timeout:       50 * time.Millisecond,
		halfOpenMax:   1,
	}

	// Trip the circuit breaker
	cb.RecordFailure()
	cb.RecordFailure()
	cb.RecordFailure()
	if cb.State() != "open" {
		t.Fatalf("expected open, got %s", cb.State())
	}

	// Wait for timeout
	time.Sleep(60 * time.Millisecond)
	if cb.State() != "half-open" {
		t.Fatalf("expected half-open, got %s", cb.State())
	}

	// Allow one request and succeed
	cb.Allow()
	cb.RecordSuccess()
	if cb.State() != "closed" {
		t.Fatalf("expected closed after success, got %s", cb.State())
	}

	// Fail again
	cb.RecordFailure()
	cb.RecordFailure()
	if cb.State() != "closed" {
		t.Errorf("expected still closed after 2 failures, got %s", cb.State())
	}

	cb.RecordFailure()
	if cb.State() != "open" {
		t.Errorf("expected open after 3 failures, got %s", cb.State())
	}
}

// TestIntegration_CircuitBreakerConcurrent implements concurrent
// circuit breaker access test.
func TestIntegration_CircuitBreakerConcurrent(t *testing.T) {
	_ = loadTestConfig(t)

	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: 100,
		timeout:       30 * time.Second,
		halfOpenMax:   1,
	}

	done := make(chan bool)
	for i := 0; i < 100; i++ {
		go func() {
			cb.Allow()
			cb.RecordSuccess()
			done <- true
		}()
	}

	for i := 0; i < 100; i++ {
		<-done
	}

	if cb.State() != "closed" {
		t.Errorf("expected closed, got %s", cb.State())
	}
}

// TestIntegration_PassthroughAlways forces all passes through without conversion.
func TestIntegration_PassthroughAlways(t *testing.T) {
	_ = loadTestConfig(t)

	// Get a channel configured with passthrough "always"
	ch := channel.GetByAPIKey("test-key-2")
	if ch == nil {
		t.Fatal("channel not found for API key 'test-key-2'")
	}
	if ch.Passthrough != "always" {
		t.Fatalf("expected passthrough 'always', got '%s'", ch.Passthrough)
	}
}

// TestIntegration_PassthroughNever forces all conversions.
func TestIntegration_PassthroughNever(t *testing.T) {
	_ = loadTestConfig(t)

	// Get a channel configured with passthrough "never"
	ch := channel.GetByAPIKey("test-key-3")
	if ch == nil {
		t.Fatal("channel not found for API key 'test-key-3'")
	}
	if ch.Passthrough != "never" {
		t.Fatalf("expected passthrough 'never', got '%s'", ch.Passthrough)
	}
}

// TestIntegration_RelayHandlerRoutesTests tests that the relay handler
// correctly routes requests based on config.
func TestIntegration_RelayHandlerRoutesTests(t *testing.T) {
	_ = loadTestConfig(t)

	router := gin.New()
	router.POST("/v1/*path", RelayHandler)

	// Test unsupported API key
	w := httptest.NewRecorder()
	body := map[string]any{
		"model": "gpt-4o",
		"messages": []map[string]any{
			{"role": "user", "content": "Hello"},
		},
	}
	bodyBytes, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", "/v1/chat/completions", bytes.NewBuffer(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-invalid-key")

	router.ServeHTTP(w, req)

	// Should get 401 for invalid API key
	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected status 401 for invalid API key, got %d", w.Code)
	}
}

// TestIntegration_ConversionFlowResponseToChat tests the Responses → Chat
// conversion flow with model aliasing.
func TestIntegration_ConversionFlowResponseToChat(t *testing.T) {
	_ = loadTestConfig(t)

	input := json.RawMessage(`"Hello, world!"`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "gpt-4o",
		Input:  input,
		Stream: boolPtr(false),
	}

	chatReq, err := ResponsesRequestToChatRequest(req, "high")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify model is preserved
	if chatReq.Model != "gpt-4o" {
		t.Errorf("expected model 'gpt-4o', got '%s'", chatReq.Model)
	}

	// Verify thinking level is set
	if chatReq.ReasoningEffort != "high" {
		t.Errorf("expected reasoning_effort 'high', got '%s'", chatReq.ReasoningEffort)
	}

	// Verify message structure
	if len(chatReq.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(chatReq.Messages))
	}
	if chatReq.Messages[0].Role != "user" {
		t.Errorf("expected role 'user', got '%s'", chatReq.Messages[0].Role)
	}
}

// TestIntegration_FunctionCallConversion tests the tool call conversion
// from OpenAI Responses to Claude format.
func TestIntegration_FunctionCallConversion(t *testing.T) {
	_ = loadTestConfig(t)

	input := json.RawMessage(`[
		{"type":"function_call","call_id":"call_123","name":"get_weather","arguments":"{\"city\":\"NYC\"}"},
		{"type":"function_call_output","call_id":"call_123","output":"sunny"}
	]`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "gpt-4o",
		Input:  input,
		Stream: boolPtr(false),
	}

	// Test Responses → Chat conversion
	chatReq, err := ResponsesRequestToChatRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Should have assistant message with tool calls and tool response
	var hasToolCall bool
	var hasToolResponse bool
	for _, msg := range chatReq.Messages {
		if msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
			hasToolCall = true
			if msg.ToolCalls[0].ID != "call_123" {
				t.Errorf("expected tool call ID 'call_123', got '%s'", msg.ToolCalls[0].ID)
			}
			if msg.ToolCalls[0].Function.Name != "get_weather" {
				t.Errorf("expected tool name 'get_weather', got '%s'", msg.ToolCalls[0].Function.Name)
			}
		}
		if msg.Role == "tool" && msg.ToolCallID == "call_123" {
			hasToolResponse = true
			if msg.Content != "sunny" {
				t.Errorf("expected tool response 'sunny', got '%s'", msg.Content)
			}
		}
	}

	if !hasToolCall {
		t.Error("expected assistant message with tool calls")
	}
	if !hasToolResponse {
		t.Error("expected tool message with result")
	}
}

// TestIntegration_ThinkingLevelWithModelSuffix tests that thinking level is set
// from model name suffix in config. The suffix parsing happens in RelayHandler,
// not in ResponsesRequestToChatRequest, so we simulate the full flow.
func TestIntegration_ThinkingLevelWithModelSuffix(t *testing.T) {
	_ = loadTestConfig(t)

	input := json.RawMessage(`"Hello"`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "Qwen3-32B-thinking",
		Input:  input,
		Stream: boolPtr(false),
	}

	// Parse model suffix (simulating what RelayHandler does)
	base, thinkingLevel := parseModelThinkingSuffix(req.Model)
	if base != "Qwen3-32B" {
		t.Errorf("expected base 'Qwen3-32B', got '%s'", base)
	}
	if thinkingLevel != "high" {
		t.Errorf("expected thinking level 'high', got '%s'", thinkingLevel)
	}

	// Pass the thinking level to the conversion function
	chatReq, err := ResponsesRequestToChatRequest(req, thinkingLevel)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if chatReq.ReasoningEffort != "high" {
		t.Errorf("expected reasoning_effort 'high', got '%s'", chatReq.ReasoningEffort)
	}
}

// TestIntegration_MultiModalContent tests multi-modal content handling
// with image URLs.
func TestIntegration_MultiModalContent(t *testing.T) {
	_ = loadTestConfig(t)

	input := json.RawMessage(`[
		{"type":"message","role":"user","content":[
			{"type":"input_text","text":"Describe this image"},
			{"type":"input_image","image_url":"https://example.com/image.png"}
		]}
	]`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "gpt-4o",
		Input:  input,
		Stream: boolPtr(false),
	}

	chatReq, err := ResponsesRequestToChatRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(chatReq.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(chatReq.Messages))
	}

	msg := chatReq.Messages[0]
	contentParts, ok := msg.Content.([]map[string]any)
	if !ok {
		t.Fatalf("expected content to be []map[string]any, got %T", msg.Content)
	}

	if len(contentParts) != 2 {
		t.Fatalf("expected 2 content parts, got %d", len(contentParts))
	}

	if contentParts[0]["type"] != "text" {
		t.Errorf("expected first part type 'text', got %v", contentParts[0]["type"])
	}
	if contentParts[1]["type"] != "image_url" {
		t.Errorf("expected second part type 'image_url', got %v", contentParts[1]["type"])
	}

	// Verify image URL
	imageURLMap, ok := contentParts[1]["image_url"].(map[string]any)
	if !ok {
		t.Fatalf("expected image_url to be map, got %T", contentParts[1]["image_url"])
	}
	if imageURLMap["url"] != "https://example.com/image.png" {
		t.Errorf("expected image URL 'https://example.com/image.png', got '%s'", imageURLMap["url"])
	}
}

// TestIntegration_ChatToResponsesConversion tests the Chat → Responses
// conversion flow.
func TestIntegration_ChatToResponsesConversion(t *testing.T) {
	_ = loadTestConfig(t)

	chatResp := map[string]any{
		"id":      "chatcmpl-123",
		"model":   "gpt-4o",
		"created": 1234567890,
		"choices": []any{
			map[string]any{
				"index":         0,
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": "Hello!",
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     float64(10),
			"completion_tokens": float64(5),
			"total_tokens":      float64(15),
		},
	}

	responsesResp, err := ChatResponseToResponsesResponse(chatResp, "gpt-4o")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if responsesResp.ID != "chatcmpl-123" {
		t.Errorf("expected ID 'chatcmpl-123', got '%s'", responsesResp.ID)
	}
	if responsesResp.Model != "gpt-4o" {
		t.Errorf("expected model 'gpt-4o', got '%s'", responsesResp.Model)
	}

	// Verify usage
	if responsesResp.Usage == nil {
		t.Fatal("expected usage")
	}
	if responsesResp.Usage.InputTokens != 10 {
		t.Errorf("expected input_tokens 10, got %d", responsesResp.Usage.InputTokens)
	}
}

// TestIntegration_ClaudeToResponsesConversion tests the Claude → Responses
// conversion flow.
func TestIntegration_ClaudeToResponsesConversion(t *testing.T) {
	_ = loadTestConfig(t)

	claudeResp := map[string]any{
		"id":    "msg_123",
		"model": "claude-4",
		"content": []any{
			map[string]any{
				"type": "text",
				"text": "Hello from Claude!",
			},
		},
		"usage": map[string]any{
			"input_tokens":  float64(20),
			"output_tokens": float64(10),
		},
	}

	responsesResp, err := ClaudeToResponsesResponse(claudeResp, "claude-4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if responsesResp.ID != "msg_123" {
		t.Errorf("expected ID 'msg_123', got '%s'", responsesResp.ID)
	}
	if responsesResp.Model != "claude-4" {
		t.Errorf("expected model 'claude-4', got '%s'", responsesResp.Model)
	}

	// Verify usage
	if responsesResp.Usage == nil {
		t.Fatal("expected usage")
	}
	if responsesResp.Usage.InputTokens != 20 {
		t.Errorf("expected input_tokens 20, got %d", responsesResp.Usage.InputTokens)
	}
}

// TestIntegration_ResponsesToClaudeConversion tests the Responses → Claude
// conversion flow.
func TestIntegration_ResponsesToClaudeConversion(t *testing.T) {
	_ = loadTestConfig(t)

	input := json.RawMessage(`"Hello, Claude!"`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "claude-4",
		Input:  input,
		Stream: boolPtr(false),
	}

	claudeReq, err := ResponsesToClaudeRequest(req, "high")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	messages, ok := claudeReq["messages"].([]map[string]any)
	if !ok {
		t.Fatalf("expected messages to be []map[string]any, got %T", claudeReq["messages"])
	}

	if len(messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(messages))
	}

	if messages[0]["role"] != "user" {
		t.Errorf("expected role 'user', got '%s'", messages[0]["role"])
	}

	// Verify thinking is set
	thinking, ok := claudeReq["thinking"].(map[string]any)
	if !ok {
		t.Fatalf("expected thinking to be map, got %T", claudeReq["thinking"])
	}
	if thinking["type"] != "enabled" {
		t.Errorf("expected thinking type 'enabled', got '%s'", thinking["type"])
	}
}

// TestIntegration_ConfigReload tests that config can be reloaded
// without restarting the service.
func TestIntegration_ConfigReload(t *testing.T) {
	cfg1 := loadTestConfig(t)

	// Verify initial config
	if cfg1.Server.Port != 23099 {
		t.Fatalf("expected port 23099, got %d", cfg1.Server.Port)
	}

	// Reload config
	cfg2, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to reload config: %v", err)
	}

	// Verify reloaded config matches
	if cfg2.Server.Port != cfg1.Server.Port {
		t.Errorf("expected same port after reload")
	}
	if len(cfg2.Channels) != len(cfg1.Channels) {
		t.Errorf("expected same number of channels after reload")
	}
}

func TestRegression_OpenAIAdaptorPreservesUnknownFields(t *testing.T) {
	channel.Init(&config.Config{})
	adaptor := &OpenAIAdaptor{}

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_object"},"stream_options":{"include_usage":true},"seed":7,"service_tier":"flex"}`
	converted, err := adaptor.ConvertRequest(nil, &RelayInfo{}, []byte(body))
	if err != nil {
		t.Fatalf("ConvertRequest error: %v", err)
	}
	req, ok := converted.(map[string]any)
	if !ok {
		t.Fatalf("expected map request, got %T", converted)
	}
	if rf, ok := req["response_format"].(map[string]any); !ok || rf["type"] != "json_object" {
		t.Errorf("response_format was dropped or altered: %v", req["response_format"])
	}
	if so, ok := req["stream_options"].(map[string]any); !ok || so["include_usage"] != true {
		t.Errorf("stream_options was dropped or altered: %v", req["stream_options"])
	}
	if req["seed"] != float64(7) || req["service_tier"] != "flex" {
		t.Errorf("unknown fields not preserved: seed=%v service_tier=%v", req["seed"], req["service_tier"])
	}

	service.InitTokenEncoders()
	if service.CountRequestMapTokens(req) <= 0 {
		t.Errorf("expected positive token count for map request")
	}

	converted, err = adaptor.ConvertRequest(nil, &RelayInfo{ThinkingLevel: "high"}, []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low"}`))
	if err != nil {
		t.Fatalf("ConvertRequest error: %v", err)
	}
	if eff := converted.(map[string]any)["reasoning_effort"]; eff != "low" {
		t.Errorf("expected explicit reasoning_effort low to be preserved, got %v", eff)
	}

	converted, err = adaptor.ConvertRequest(nil, &RelayInfo{ThinkingLevel: "high"}, []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("ConvertRequest error: %v", err)
	}
	if eff := converted.(map[string]any)["reasoning_effort"]; eff != "high" {
		t.Errorf("expected thinking level to populate reasoning_effort, got %v", eff)
	}
}

func TestRegression_OpenAIToGeminiImagesAndToolChoice(t *testing.T) {
	req := &dto.OpenAIChatRequest{
		Model: "gemini-pro",
		Messages: []dto.OpenAIMessage{
			{
				Role: "user",
				Content: []dto.MediaContent{
					{Type: "text", Text: "look"},
					{Type: "image_url", ImageURL: &dto.ImageURL{URL: "data:image/png;base64,AAAA"}},
					{Type: "image_url", ImageURL: &dto.ImageURL{URL: "https://example.com/a.webp?x=1"}},
				},
			},
			{
				Role: "user",
				Content: []any{
					map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": "https://example.com/b.png"},
					},
				},
			},
		},
		Tools: []dto.OpenAITool{{
			Type:     "function",
			Function: &dto.FunctionRequest{Name: "lookup", Parameters: map[string]any{"type": "object"}},
		}},
		ToolChoice: map[string]any{"type": "function", "name": "lookup"},
	}

	geminiReq, err := CovertOpenAI2Gemini(req)
	if err != nil {
		t.Fatalf("CovertOpenAI2Gemini error: %v", err)
	}
	contents := geminiReq["contents"].([]map[string]any)
	if len(contents) != 1 {
		t.Fatalf("expected consecutive user turns to merge into 1 content, got %d", len(contents))
	}
	parts := contents[0]["parts"].([]map[string]any)
	if len(parts) != 4 {
		t.Fatalf("expected 4 parts (text + 3 images), got %d: %v", len(parts), parts)
	}
	if parts[0]["text"] != "look" {
		t.Errorf("expected text part, got %v", parts[0])
	}
	inline, ok := parts[1]["inlineData"].(map[string]any)
	if !ok || inline["mimeType"] != "image/png" || inline["data"] != "AAAA" {
		t.Errorf("unexpected inlineData part: %v", parts[1])
	}
	fileData, ok := parts[2]["fileData"].(map[string]any)
	if !ok || fileData["mimeType"] != "image/webp" || fileData["fileUri"] != "https://example.com/a.webp?x=1" {
		t.Errorf("unexpected fileData part: %v", parts[2])
	}
	fileData2, ok := parts[3]["fileData"].(map[string]any)
	if !ok || fileData2["mimeType"] != "image/png" || fileData2["fileUri"] != "https://example.com/b.png" {
		t.Errorf("unexpected raw image_url fileData part: %v", parts[3])
	}

	toolConfig := geminiReq["toolConfig"].(map[string]any)
	fcc := toolConfig["functionCallingConfig"].(map[string]any)
	if fcc["mode"] != "ANY" {
		t.Errorf("expected mode ANY, got %v", fcc["mode"])
	}
	names, ok := fcc["allowedFunctionNames"].([]string)
	if !ok || len(names) != 1 || names[0] != "lookup" {
		t.Errorf("expected allowedFunctionNames [lookup], got %v", fcc["allowedFunctionNames"])
	}
}

func TestRegression_GeminiToOpenAIReverseMultimodalAndSchema(t *testing.T) {
	channel.Init(&config.Config{})
	adaptor := &GeminiToOpenAIAdaptor{}
	body := `{
		"contents": [{"role":"user","parts":[
			{"text":"look"},
			{"inlineData":{"mimeType":"image/png","data":"AAAA"}},
			{"fileData":{"mimeType":"image/jpeg","fileUri":"https://example.com/x.jpg"}}
		]}],
		"generationConfig":{"candidateCount":2,"maxOutputTokens":100},
		"tools":[{"functionDeclarations":[{"name":"lookup","description":"d","parameters":{
			"type":"OBJECT",
			"properties":{
				"q":{"type":"STRING"},
				"tags":{"type":"ARRAY","items":{"type":"STRING"}},
				"count":{"type":"INTEGER"},
				"maybe":{"type":["STRING","NULL"]}
			},
			"required":["q"]
		}}]}],
		"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["lookup"]}}
	}`
	converted, err := adaptor.ConvertRequest(nil, &RelayInfo{OriginModel: "gemini-pro"}, []byte(body))
	if err != nil {
		t.Fatalf("ConvertRequest error: %v", err)
	}
	chatReq := converted.(*dto.OpenAIChatRequest)
	if chatReq.N == nil || *chatReq.N != 2 {
		t.Errorf("expected candidateCount to map to N=2, got %v", chatReq.N)
	}

	tc, ok := chatReq.ToolChoice.(map[string]any)
	if !ok || tc["type"] != "function" {
		t.Fatalf("expected function tool_choice, got %v", chatReq.ToolChoice)
	}
	fn := tc["function"].(map[string]any)
	if fn["name"] != "lookup" {
		t.Errorf("expected tool_choice function lookup, got %v", fn)
	}

	if len(chatReq.Tools) != 1 || chatReq.Tools[0].Function == nil {
		t.Fatalf("expected one converted tool, got %v", chatReq.Tools)
	}
	params := chatReq.Tools[0].Function.Parameters.(map[string]any)
	if params["type"] != "object" {
		t.Errorf("expected normalized root type object, got %v", params["type"])
	}
	props := params["properties"].(map[string]any)
	if props["q"].(map[string]any)["type"] != "string" ||
		props["tags"].(map[string]any)["type"] != "array" ||
		props["tags"].(map[string]any)["items"].(map[string]any)["type"] != "string" ||
		props["count"].(map[string]any)["type"] != "integer" {
		t.Errorf("nested schema types not normalized: %v", props)
	}
	nullable, ok := props["maybe"].(map[string]any)["type"].([]any)
	if !ok || len(nullable) != 2 || nullable[0] != "string" || nullable[1] != "null" {
		t.Errorf("expected nullable type array normalized, got %v", props["maybe"])
	}

	if len(chatReq.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(chatReq.Messages))
	}
	media, ok := chatReq.Messages[0].Content.([]dto.MediaContent)
	if !ok || len(media) != 3 {
		t.Fatalf("expected 3 media content parts, got %T %v", chatReq.Messages[0].Content, chatReq.Messages[0].Content)
	}
	if media[1].Type != "image_url" || media[1].ImageURL.URL != "data:image/png;base64,AAAA" {
		t.Errorf("unexpected inline image content: %v", media[1])
	}
	if media[2].Type != "image_url" || media[2].ImageURL.URL != "https://example.com/x.jpg" {
		t.Errorf("unexpected file image content: %v", media[2])
	}
}

func TestRegression_OpenAIContentFilterMapsToGeminiSafety(t *testing.T) {
	adaptor := &GeminiToOpenAIAdaptor{}
	nonStream := adaptor.convertOpenAIToGemini(map[string]any{
		"choices": []any{map[string]any{
			"message":       map[string]any{"content": "x"},
			"finish_reason": "content_filter",
		}},
	}, "m")
	cands := nonStream["candidates"].([]map[string]any)
	if cands[0]["finishReason"] != "SAFETY" {
		t.Errorf("expected non-stream finishReason SAFETY, got %v", cands[0]["finishReason"])
	}

	stream := adaptor.convertOpenAIStreamChunkToGemini(map[string]any{
		"choices": []any{map[string]any{
			"delta":         map[string]any{"content": "x"},
			"finish_reason": "content_filter",
		}},
	}, &geminiStreamState{tools: map[int]*geminiStreamToolCall{}})
	streamCands := stream["candidates"].([]map[string]any)
	if streamCands[0]["finishReason"] != "SAFETY" {
		t.Errorf("expected stream finishReason SAFETY, got %v", streamCands[0]["finishReason"])
	}
}
