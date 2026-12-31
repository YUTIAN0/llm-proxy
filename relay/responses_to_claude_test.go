package relay

import (
	"encoding/json"
	"testing"

	"github.com/llm-proxy/dto"
)

func TestResponsesToClaudeRequest_SimpleString(t *testing.T) {
	input := json.RawMessage(`"Hello, Claude!"`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "claude-4",
		Input:  input,
		Stream: boolPtr(false),
	}

	claudeReq, err := ResponsesToClaudeRequest(req, "")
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
		t.Errorf("expected role user, got %s", messages[0]["role"])
	}
}

func TestResponsesToClaudeRequest_WithInstructions(t *testing.T) {
	input := json.RawMessage(`"What is the weather?"`)
	instructions := json.RawMessage(`"You are a helpful assistant"`)
	req := &dto.OpenAIResponsesRequest{
		Model:        "claude-4",
		Input:        input,
		Instructions: instructions,
		Stream:       boolPtr(false),
	}

	claudeReq, err := ResponsesToClaudeRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	system, ok := claudeReq["system"].(string)
	if !ok {
		t.Fatalf("expected system to be string, got %T", claudeReq["system"])
	}
	if system != "You are a helpful assistant" {
		t.Errorf("expected system prompt 'You are a helpful assistant', got %s", system)
	}
}

func TestResponsesToClaudeRequest_ToolCall(t *testing.T) {
	input := json.RawMessage(`[
		{"type":"function_call","call_id":"call_123","name":"get_weather","arguments":"{\"city\":\"NYC\"}"},
		{"type":"function_call_output","call_id":"call_123","output":"sunny"}
	]`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "claude-4",
		Input:  input,
		Stream: boolPtr(false),
	}

	claudeReq, err := ResponsesToClaudeRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	messages, _ := claudeReq["messages"].([]map[string]any)
	if len(messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(messages))
	}
	// First should be assistant with tool_use
	if messages[0]["role"] != "assistant" {
		t.Errorf("expected first msg role 'assistant', got %s", messages[0]["role"])
	}
	content, ok := messages[0]["content"].([]map[string]any)
	if !ok {
		t.Fatalf("expected content to be array, got %T", messages[0]["content"])
	}
	if len(content) != 1 {
		t.Fatalf("expected 1 content block, got %d", len(content))
	}
	if content[0]["type"] != "tool_use" {
		t.Errorf("expected content type 'tool_use', got %s", content[0]["type"])
	}
	if content[0]["id"] != "call_123" {
		t.Errorf("expected tool use id 'call_123', got %s", content[0]["id"])
	}
	if content[0]["name"] != "get_weather" {
		t.Errorf("expected tool name 'get_weather', got %s", content[0]["name"])
	}

	// Second should be user with tool_result
	if messages[1]["role"] != "user" {
		t.Errorf("expected second msg role 'user', got %s", messages[1]["role"])
	}
	resultContent, ok := messages[1]["content"].([]map[string]any)
	if !ok {
		t.Fatalf("expected content to be array, got %T", messages[1]["content"])
	}
	if resultContent[0]["type"] != "tool_result" {
		t.Errorf("expected content type 'tool_result', got %s", resultContent[0]["type"])
	}
	if resultContent[0]["tool_use_id"] != "call_123" {
		t.Errorf("expected tool_use_id 'call_123', got %s", resultContent[0]["tool_use_id"])
	}
}

func TestResponsesToClaudeRequest_ToolChoice(t *testing.T) {
	input := json.RawMessage(`"Hello"`)
	toolChoice := json.RawMessage(`{"type":"function","function":{"name":"get_weather"}}`)
	req := &dto.OpenAIResponsesRequest{
		Model:      "claude-4",
		Input:      input,
		ToolChoice: toolChoice,
		Stream:     boolPtr(false),
	}

	claudeReq, err := ResponsesToClaudeRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	tc, ok := claudeReq["tool_choice"].(map[string]any)
	if !ok {
		t.Fatalf("expected tool_choice to be map, got %T", claudeReq["tool_choice"])
	}
	// Claude format: {"type":"tool","name":"..."}
	if tc["type"] != "tool" {
		t.Errorf("expected type 'tool', got %s", tc["type"])
	}
	if tc["name"] != "get_weather" {
		t.Errorf("expected name 'get_weather', got %v", tc["name"])
	}
}

func TestResponsesToClaudeRequest_SelectToolChoice(t *testing.T) {
	input := json.RawMessage(`"Hello"`)
	toolChoice := json.RawMessage(`{"type":"function","function":{"name":"get_weather"}}`)
	req := &dto.OpenAIResponsesRequest{
		Model:      "claude-4",
		Input:      input,
		ToolChoice: toolChoice,
		Stream:     boolPtr(false),
	}

	claudeReq, err := ResponsesToClaudeRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	tc, ok := claudeReq["tool_choice"].(map[string]any)
	if !ok {
		t.Fatalf("expected tool_choice to be map, got %T", claudeReq["tool_choice"])
	}
	if tc["type"] != "tool" {
		t.Errorf("expected type 'tool', got %s", tc["type"])
	}
	if tc["name"] != "get_weather" {
		t.Errorf("expected name 'get_weather', got %v", tc["name"])
	}
}

func TestResponsesToClaudeRequest_ThinkingLevel(t *testing.T) {
	input := json.RawMessage(`"Hello"`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "claude-4",
		Input:  input,
		Stream: boolPtr(false),
	}

	// Without reasoning, with thinkingLevel
	claudeReq, err := ResponsesToClaudeRequest(req, "high")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	thinking, ok := claudeReq["thinking"].(map[string]any)
	if !ok {
		t.Fatalf("expected thinking to be map, got %T", claudeReq["thinking"])
	}
	if thinking["type"] != "enabled" {
		t.Errorf("expected thinking type 'enabled', got %s", thinking["type"])
	}
	budget := thinking["budget_tokens"].(int)
	if budget != 10240 {
		t.Errorf("expected budget_tokens 10240, got %d", budget)
	}
}

func TestResponsesToClaudeRequest_ThinkingNone(t *testing.T) {
	input := json.RawMessage(`"Hello"`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "claude-4",
		Input:  input,
		Stream: boolPtr(false),
	}

	claudeReq, err := ResponsesToClaudeRequest(req, "none")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	thinking, ok := claudeReq["thinking"].(map[string]any)
	if !ok {
		t.Fatalf("expected thinking to be map, got %T", claudeReq["thinking"])
	}
	if thinking["type"] != "disabled" {
		t.Errorf("expected thinking type 'disabled', got %s", thinking["type"])
	}
}

func TestReasoningToThinking(t *testing.T) {
	tests := []struct {
		effort string
		typ    string
		budget int
	}{
		{"low", "enabled", 1024},
		{"medium", "enabled", 5120},
		{"high", "enabled", 10240},
		{"none", "disabled", 0},
		{"unknown", "disabled", 0},
	}
	for _, tt := range tests {
		result := reasoningToThinking(tt.effort)
		if result["type"] != tt.typ {
			t.Errorf("effort %s: expected type %s, got %s", tt.effort, tt.typ, result["type"])
		}
		if tt.typ == "enabled" {
			if budget, ok := result["budget_tokens"].(int); !ok || budget != tt.budget {
				t.Errorf("effort %s: expected budget_tokens %d, got %v", tt.effort, tt.budget, result["budget_tokens"])
			}
		}
	}
}

func TestClaudeToResponsesResponse_SimpleText(t *testing.T) {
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
		t.Errorf("expected ID 'msg_123', got %s", responsesResp.ID)
	}
	if responsesResp.Model != "claude-4" {
		t.Errorf("expected model 'claude-4', got %s", responsesResp.Model)
	}
	if len(responsesResp.Output) != 1 {
		t.Fatalf("expected 1 output, got %d", len(responsesResp.Output))
	}
	if responsesResp.Output[0].Type != "message" {
		t.Errorf("expected output type 'message', got %s", responsesResp.Output[0].Type)
	}
	if len(responsesResp.Output[0].Content) != 1 {
		t.Fatalf("expected 1 content, got %d", len(responsesResp.Output[0].Content))
	}
	if responsesResp.Output[0].Content[0].Type != "output_text" {
		t.Errorf("expected content type 'output_text', got %s", responsesResp.Output[0].Content[0].Type)
	}
	if responsesResp.Output[0].Content[0].Text != "Hello from Claude!" {
		t.Errorf("expected text 'Hello from Claude!', got %s", responsesResp.Output[0].Content[0].Text)
	}
	if responsesResp.Usage == nil {
		t.Fatal("expected usage")
	}
	if responsesResp.Usage.InputTokens != 20 {
		t.Errorf("expected input_tokens 20, got %d", responsesResp.Usage.InputTokens)
	}
	if responsesResp.Usage.OutputTokens != 10 {
		t.Errorf("expected output_tokens 10, got %d", responsesResp.Usage.OutputTokens)
	}
}

func TestClaudeToResponsesResponse_MultiTextBlocks(t *testing.T) {
	claudeResp := map[string]any{
		"id":    "msg_456",
		"model": "claude-4",
		"content": []any{
			map[string]any{"type": "text", "text": "Hello!"},
			map[string]any{"type": "text", "text": "How can I help?"},
		},
		"usage": map[string]any{
			"input_tokens":  20,
			"output_tokens": 10,
		},
	}

	responsesResp, err := ClaudeToResponsesResponse(claudeResp, "claude-4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Should have 1 message output with 2 text content parts (merged)
	if len(responsesResp.Output) != 1 {
		t.Fatalf("expected 1 output (merged text), got %d", len(responsesResp.Output))
	}
	if responsesResp.Output[0].Type != "message" {
		t.Errorf("expected output type 'message', got %s", responsesResp.Output[0].Type)
	}
	if len(responsesResp.Output[0].Content) != 2 {
		t.Fatalf("expected 2 content parts, got %d", len(responsesResp.Output[0].Content))
	}
	if responsesResp.Output[0].Content[0].Text != "Hello!" {
		t.Errorf("expected first text 'Hello!', got %s", responsesResp.Output[0].Content[0].Text)
	}
	if responsesResp.Output[0].Content[1].Text != "How can I help?" {
		t.Errorf("expected second text 'How can I help?', got %s", responsesResp.Output[0].Content[1].Text)
	}
}

func TestClaudeToResponsesResponse_ToolUse(t *testing.T) {
	claudeResp := map[string]any{
		"id":    "msg_789",
		"model": "claude-4",
		"content": []any{
			map[string]any{"type": "text", "text": "I'll check the weather."},
			map[string]any{
				"type":  "tool_use",
				"id":    "toolu_abc",
				"name":  "get_weather",
				"input": map[string]any{"city": "NYC"},
			},
		},
		"usage": map[string]any{
			"input_tokens":  30,
			"output_tokens": 15,
		},
	}

	responsesResp, err := ClaudeToResponsesResponse(claudeResp, "claude-4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Should have text message and function_call
	var hasMsg, hasFunc bool
	for _, out := range responsesResp.Output {
		if out.Type == "message" {
			hasMsg = true
		}
		if out.Type == "function_call" {
			hasFunc = true
			if out.CallID != "toolu_abc" {
				t.Errorf("expected call_id 'toolu_abc', got %s", out.CallID)
			}
			if out.Name != "get_weather" {
				t.Errorf("expected name 'get_weather', got %s", out.Name)
			}
		}
	}
	if !hasMsg {
		t.Error("expected message output")
	}
	if !hasFunc {
		t.Error("expected function_call output")
	}
}

func TestClaudeToResponsesResponse_ThinkingSkipped(t *testing.T) {
	claudeResp := map[string]any{
		"id":    "msg_think",
		"model": "claude-4",
		"content": []any{
			map[string]any{"type": "thinking", "thinking": "Let me think..."},
			map[string]any{"type": "text", "text": "The answer is 42."},
		},
		"usage": map[string]any{
			"input_tokens":  20,
			"output_tokens": 10,
		},
	}

	responsesResp, err := ClaudeToResponsesResponse(claudeResp, "claude-4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Thinking should be skipped, only text should remain
	if len(responsesResp.Output) != 1 {
		t.Fatalf("expected 1 output (thinking skipped), got %d", len(responsesResp.Output))
	}
	if responsesResp.Output[0].Type != "message" {
		t.Errorf("expected output type 'message', got %s", responsesResp.Output[0].Type)
	}
	if responsesResp.Output[0].Content[0].Text != "The answer is 42." {
		t.Errorf("expected text 'The answer is 42.', got %s", responsesResp.Output[0].Content[0].Text)
	}
}

func TestReasoningToThinking_InvalidEffort(t *testing.T) {
	// Invalid effort should default to disabled
	result := reasoningToThinking("")
	if result["type"] != "disabled" {
		t.Errorf("expected disabled for empty effort, got %s", result["type"])
	}
	result = reasoningToThinking("super_high")
	if result["type"] != "disabled" {
		t.Errorf("expected disabled for invalid effort, got %s", result["type"])
	}
}

func TestExtractTextFromContent(t *testing.T) {
	// String
	if got := extractTextFromContent("hello"); got != "hello" {
		t.Errorf("expected 'hello', got '%s'", got)
	}

	// Array of text parts
	arr := []any{
		map[string]any{"type": "text", "text": "hello"},
		map[string]any{"type": "text", "text": "world"},
	}
	if got := extractTextFromContent(arr); got != "hello\nworld" {
		t.Errorf("expected 'hello\\nworld', got '%s'", got)
	}

	// Nil
	if got := extractTextFromContent(nil); got != "" {
		t.Errorf("expected empty string for nil, got '%s'", got)
	}
}
func TestResponsesToClaudeRequest_SkipsUnknownAndNestedTools(t *testing.T) {
	req := &dto.OpenAIResponsesRequest{
		Model: "claude-4",
		Input: json.RawMessage(`[
			{"type":"reasoning","id":"rs_1","summary":[]},
			{"type":"message","role":"user","content":"hi"}
		]`),
		Tools: json.RawMessage(`[{"type":"function","function":{"name":"lookup","description":"d"}}]`),
	}
	got, err := ResponsesToClaudeRequest(req, "")
	if err != nil {
		t.Fatalf("ResponsesToClaudeRequest error: %v", err)
	}
	msgs := got["messages"].([]map[string]any)
	if len(msgs) != 1 || msgs[0]["role"] != "user" || msgs[0]["content"] != "hi" {
		t.Fatalf("expected only the user message, got %v", msgs)
	}
	tools := got["tools"].([]map[string]any)
	if len(tools) != 1 || tools[0]["name"] != "lookup" || tools[0]["description"] != "d" {
		t.Fatalf("expected nested function tool lookup, got %v", tools)
	}
	schema, ok := tools[0]["input_schema"].(map[string]any)
	if !ok || schema["type"] != "object" {
		t.Errorf("expected default object input_schema, got %v", tools[0]["input_schema"])
	}
}
