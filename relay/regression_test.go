package relay

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/service"
)

func parseSSEJSONEvents(t *testing.T, body string) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatalf("invalid SSE JSON %q: %v", data, err)
		}
		events = append(events, ev)
	}
	return events
}

func TestRegression_ResponsesStreamToolOnlyOutputIndex(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := strings.Join([]string{
		"event: content_block_start",
		`data:{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup"}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"go\"}"}}`,
		"",
		"event: message_stop",
		`data:{"type":"message_stop"}`,
		"",
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(sse)),
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	adaptor := &ResponsesToClaudeAdaptor{}
	info := &RelayInfo{OriginModel: "claude-4"}
	if err := adaptor.streamClaudeToResponses(c, resp, info); err != nil {
		t.Fatalf("streamClaudeToResponses error: %v", err)
	}

	events := parseSSEJSONEvents(t, w.Body.String())
	var completed map[string]any
	for _, ev := range events {
		evType, _ := ev["type"].(string)
		switch evType {
		case "response.output_item.added":
			item, _ := ev["item"].(map[string]any)
			if item["type"] == "message" {
				t.Errorf("tool-only stream must not emit a message output item: %v", ev)
			}
			if item["type"] == "function_call" && ev["output_index"] != float64(0) {
				t.Errorf("expected function_call output_index 0, got %v", ev["output_index"])
			}
		case "response.function_call_arguments.delta":
			if ev["output_index"] != float64(0) {
				t.Errorf("expected delta output_index 0, got %v", ev["output_index"])
			}
		case "response.completed":
			completed = ev
		}
	}
	if completed == nil {
		t.Fatal("missing response.completed event")
	}
	respObj, _ := completed["response"].(map[string]any)
	output, _ := respObj["output"].([]any)
	if len(output) != 1 {
		t.Fatalf("expected 1 completed output item, got %d: %v", len(output), output)
	}
	item, _ := output[0].(map[string]any)
	if item["type"] != "function_call" || item["call_id"] != "toolu_1" {
		t.Errorf("unexpected completed item: %v", item)
	}
	if item["arguments"] != `{"q":"go"}` {
		t.Errorf("expected arguments {\"q\":\"go\"}, got %v", item["arguments"])
	}
}

func TestRegression_ResponsesStreamTextAndToolOutputOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := strings.Join([]string{
		`data: {"model":"m","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		"",
		`data:{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"arguments":"{\"a\":"}}]}}]}`,
		"",
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"f","arguments":"1}"}}]}}]}`,
		"",
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(sse)),
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	adaptor := &ResponsesAdaptor{}
	info := &RelayInfo{OriginModel: "m"}
	if err := adaptor.streamChatToResponses(c, resp, info); err != nil {
		t.Fatalf("streamChatToResponses error: %v", err)
	}

	events := parseSSEJSONEvents(t, w.Body.String())
	var completed map[string]any
	var argDeltas strings.Builder
	messageAddedIndex := -1
	functionAddedIndex := -1
	for _, ev := range events {
		evType, _ := ev["type"].(string)
		switch evType {
		case "response.output_item.added":
			item, _ := ev["item"].(map[string]any)
			switch item["type"] {
			case "message":
				messageAddedIndex = int(ev["output_index"].(float64))
			case "function_call":
				functionAddedIndex = int(ev["output_index"].(float64))
			}
		case "response.function_call_arguments.delta":
			argDeltas.WriteString(ev["delta"].(string))
		case "response.completed":
			completed = ev
		}
	}
	if messageAddedIndex != 0 {
		t.Errorf("expected message output_index 0, got %d", messageAddedIndex)
	}
	if functionAddedIndex != 1 {
		t.Errorf("expected function_call output_index 1, got %d", functionAddedIndex)
	}
	if argDeltas.String() != `{"a":1}` {
		t.Errorf("expected streamed arguments {\"a\":1}, got %q", argDeltas.String())
	}
	if completed == nil {
		t.Fatal("missing response.completed event")
	}
	respObj, _ := completed["response"].(map[string]any)
	output, _ := respObj["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("expected message + function_call in completed output, got %v", output)
	}
	msg, _ := output[0].(map[string]any)
	if msg["type"] != "message" {
		t.Errorf("expected first completed item message, got %v", msg)
	}
	fc, _ := output[1].(map[string]any)
	if fc["type"] != "function_call" || fc["arguments"] != `{"a":1}` {
		t.Errorf("unexpected completed function_call: %v", fc)
	}
}

func TestRegression_OpenAIStreamPassthrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := "data: {\"id\":\"1\",\"model\":\"m\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"!\"}}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n" +
		"data: [DONE]\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	info := &RelayInfo{OriginModel: "m"}
	if err := (&OpenAIAdaptor{}).streamResponse(c, resp, info); err != nil {
		t.Fatalf("streamResponse error: %v", err)
	}
	if w.Body.String() != body {
		t.Errorf("expected passthrough body unchanged, got %q", w.Body.String())
	}
	if info.InputTokens != 3 || info.OutputTokens != 2 {
		t.Errorf("expected usage 3/2, got %d/%d", info.InputTokens, info.OutputTokens)
	}
	if !info.FirstTokenRecorded {
		t.Error("expected first token to be recorded")
	}
}

func TestRegression_OpenAIRawResponsePassthrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("plain-raw-body"))
	}))
	defer stub.Close()

	cfg, err := config.Load("test_config.yaml")
	if err != nil {
		t.Fatalf("failed to load test config: %v", err)
	}
	for i := range cfg.Channels {
		cfg.Channels[i].BaseURL = stub.URL
	}
	channel.Init(cfg)
	SetConfig(cfg)
	service.InitTokenEncoders()

	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	req, _ := http.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-test-full")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if w.Body.String() != "plain-raw-body" {
		t.Errorf("expected raw body passthrough, got %q", w.Body.String())
	}
}

func TestRegression_GeminiConsecutiveToolResultsMerged(t *testing.T) {
	req := &dto.OpenAIChatRequest{
		Model: "gemini-pro",
		Messages: []dto.OpenAIMessage{
			{Role: "user", Content: "go"},
			{
				Role: "assistant",
				ToolCalls: []dto.ToolCall{
					{ID: "c1", Type: "function", Function: dto.FunctionResponse{Name: "a", Arguments: "{}"}},
					{ID: "c2", Type: "function", Function: dto.FunctionResponse{Name: "b", Arguments: "{}"}},
				},
			},
			{Role: "tool", ToolCallID: "c1", Content: `{"x":1}`},
			{Role: "tool", ToolCallID: "c2", Content: `{"y":2}`},
		},
	}
	geminiReq, err := CovertOpenAI2Gemini(req)
	if err != nil {
		t.Fatalf("CovertOpenAI2Gemini error: %v", err)
	}
	contents := geminiReq["contents"].([]map[string]any)
	if len(contents) != 3 {
		t.Fatalf("expected 3 merged contents, got %d: %v", len(contents), contents)
	}
	parts := contents[2]["parts"].([]map[string]any)
	if len(parts) != 2 {
		t.Fatalf("expected 2 functionResponse parts in one user turn, got %d", len(parts))
	}
	if parts[0]["functionResponse"].(map[string]any)["name"] != "a" ||
		parts[1]["functionResponse"].(map[string]any)["name"] != "b" {
		t.Errorf("unexpected functionResponse names: %v", parts)
	}
}

func TestRegression_GeminiStreamMixedThoughtAndText(t *testing.T) {
	res, _ := StreamResponseGeminiChat2OpenAI(map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{
				"parts": []any{
					map[string]any{"thought": true, "text": "plan "},
					map[string]any{"text": "answer"},
				},
			},
		}},
	})
	choices := res["choices"].([]map[string]any)
	delta := choices[0]["delta"].(map[string]any)
	if delta["reasoning_content"] != "plan " {
		t.Errorf("expected reasoning_content 'plan ', got %v", delta["reasoning_content"])
	}
	if delta["content"] != "answer" {
		t.Errorf("expected content 'answer', got %v", delta["content"])
	}
}

func TestRegression_ResponsesToClaudeSystemMergeAndImage(t *testing.T) {
	req := &dto.OpenAIResponsesRequest{
		Model: "claude-4",
		Input: json.RawMessage(`[
			{"type":"message","role":"system","content":"first"},
			{"type":"message","role":"developer","content":[{"type":"input_text","text":"second"}]},
			{"type":"message","role":"user","content":[
				{"type":"input_text","text":"look"},
				{"type":"input_image","image_url":"data:image/png;base64,AAAA"}
			]}
		]`),
	}
	got, err := ResponsesToClaudeRequest(req, "")
	if err != nil {
		t.Fatalf("ResponsesToClaudeRequest error: %v", err)
	}
	if got["system"] != "first\n\nsecond" {
		t.Errorf("expected merged system prompt, got %v", got["system"])
	}
	msgs := got["messages"].([]map[string]any)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 user message, got %d", len(msgs))
	}
	parts, ok := msgs[0]["content"].([]map[string]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("expected 2 content parts (text+image), got %v", msgs[0]["content"])
	}
	if parts[1]["type"] != "image" {
		t.Fatalf("expected image block, got %v", parts[1])
	}
	src := parts[1]["source"].(map[string]any)
	if src["type"] != "base64" || src["media_type"] != "image/png" || src["data"] != "AAAA" {
		t.Errorf("unexpected image source: %v", src)
	}
}

func TestRegression_ClaudeStreamSplitThinkTags(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	a := &ClaudeToOpenAIAdaptor{}
	state := &ClaudeStreamState{ToolBlocks: map[int]*ToolBlockState{}}

	for _, chunk := range []string{"<think>", "secret", "</thi", "nk>answer"} {
		a.handleTextContent(c, chunk, state)
	}
	a.sendStreamEnd(c, state)

	out := w.Body.String()
	if strings.Contains(out, "\"type\":\"text_delta\",\"text\":\"secret\"") {
		t.Errorf("thinking content leaked as text: %s", out)
	}
	if !strings.Contains(out, "\"type\":\"thinking_delta\",\"thinking\":\"secret\"") {
		t.Errorf("missing thinking_delta for secret: %s", out)
	}
	if !strings.Contains(out, "\"type\":\"text_delta\",\"text\":\"answer\"") {
		t.Errorf("missing text_delta for answer: %s", out)
	}
	if !strings.Contains(out, "event: message_stop") {
		t.Errorf("missing message_stop: %s", out)
	}
}

func TestRegression_ClaudeStreamFlushPendingAtEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	a := &ClaudeToOpenAIAdaptor{}
	state := &ClaudeStreamState{ToolBlocks: map[int]*ToolBlockState{}}

	a.handleTextContent(c, "hello <thi", state)
	a.sendStreamEnd(c, state)

	out := w.Body.String()
	if !strings.Contains(out, "\"type\":\"text_delta\"") ||
		!strings.Contains(out, `"text":"hello \u003cthi"`) {
		t.Errorf("pending partial text was not flushed: %s", out)
	}
}

func TestRegression_RelayHandlerNoDoubleWriteAfterError(t *testing.T) {
	cfg := loadStubConfig(t)
	channel.Init(cfg)
	SetConfig(cfg)
	service.InitTokenEncoders()

	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	req, _ := http.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{bad`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-test-full")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("response body should be a single valid JSON object, got %q: %v", w.Body.String(), err)
	}
}

func TestRegression_ConfigValidate(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			DefaultChannel: "a",
			Channels:       []config.ChannelConfig{{Name: "a", Format: "openai"}},
		}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"duplicate channel", func(c *config.Config) { c.Channels = append(c.Channels, config.ChannelConfig{Name: "a"}) }},
		{"missing default", func(c *config.Config) { c.DefaultChannel = "missing" }},
		{"empty default", func(c *config.Config) { c.DefaultChannel = "" }},
		{"invalid format", func(c *config.Config) { c.Channels[0].Format = "bogus" }},
		{"invalid passthrough", func(c *config.Config) { c.Channels[0].Passthrough = "sometimes" }},
		{"invalid timeout", func(c *config.Config) { c.Server.Timeout = "soon" }},
		{"invalid stats interval", func(c *config.Config) { c.Stats.Interval = "-5s" }},
		{"invalid proxy type", func(c *config.Config) {
			c.Proxy = config.ProxyConfig{Enabled: true, Type: "http", Addr: "127.0.0.1:8080"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			tt.mutate(cfg)
			if err := cfg.Validate(); err == nil {
				t.Errorf("expected validation error for %s", tt.name)
			}
		})
	}

	zeroTimeout := base()
	zeroTimeout.Server.Timeout = "0"
	if err := zeroTimeout.Validate(); err != nil {
		t.Errorf("timeout 0 should be accepted: %v", err)
	}
}
