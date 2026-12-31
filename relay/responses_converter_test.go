package relay

import (
	"encoding/json"
	"testing"

	"github.com/llm-proxy/dto"
)

func TestResponsesRequestToChatRequest_SimpleString(t *testing.T) {
	input := json.RawMessage(`"Hello, world!"`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "gpt-4",
		Input:  input,
		Stream: boolPtr(false),
	}

	chatReq, err := ResponsesRequestToChatRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if chatReq.Model != "gpt-4" {
		t.Errorf("expected model gpt-4, got %s", chatReq.Model)
	}
	if len(chatReq.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(chatReq.Messages))
	}
	if chatReq.Messages[0].Role != "user" {
		t.Errorf("expected role user, got %s", chatReq.Messages[0].Role)
	}
	if chatReq.Messages[0].Content != "Hello, world!" {
		t.Errorf("expected content 'Hello, world!', got %v", chatReq.Messages[0].Content)
	}
}

func TestResponsesRequestToChatRequest_WithInstructions(t *testing.T) {
	input := json.RawMessage(`"What is 2+2?"`)
	instructions := json.RawMessage(`"You are a math tutor"`)
	req := &dto.OpenAIResponsesRequest{
		Model:        "gpt-4",
		Input:        input,
		Instructions: instructions,
		Stream:       boolPtr(false),
	}

	chatReq, err := ResponsesRequestToChatRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(chatReq.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(chatReq.Messages))
	}
	if chatReq.Messages[0].Role != "system" {
		t.Errorf("expected first msg role system, got %s", chatReq.Messages[0].Role)
	}
	if chatReq.Messages[0].Content != "You are a math tutor" {
		t.Errorf("expected system message content, got %v", chatReq.Messages[0].Content)
	}
	if chatReq.Messages[1].Role != "user" {
		t.Errorf("expected second msg role user, got %s", chatReq.Messages[1].Role)
	}
}

func TestResponsesRequestToChatRequest_ToolCallOutput(t *testing.T) {
	input := json.RawMessage(`[
		{"type":"function_call","call_id":"call_123","name":"get_weather","arguments":"{\"city\":\"NYC\"}"},
		{"type":"function_call_output","call_id":"call_123","output":"sunny"}
	]`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "gpt-4",
		Input:  input,
		Stream: boolPtr(false),
	}

	chatReq, err := ResponsesRequestToChatRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Should have assistant (with tool_calls) and tool message
	if len(chatReq.Messages) < 2 {
		t.Fatalf("expected at least 2 messages, got %d", len(chatReq.Messages))
	}
	// Find assistant message with tool calls
	var hasToolCall bool
	for _, m := range chatReq.Messages {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			hasToolCall = true
			if m.ToolCalls[0].ID != "call_123" {
				t.Errorf("expected tool call ID call_123, got %s", m.ToolCalls[0].ID)
			}
			if m.ToolCalls[0].Function.Name != "get_weather" {
				t.Errorf("expected tool call name get_weather, got %s", m.ToolCalls[0].Function.Name)
			}
		}
	}
	if !hasToolCall {
		t.Error("expected assistant message with tool calls")
	}

	// Find tool message
	var hasToolMsg bool
	for _, m := range chatReq.Messages {
		if m.Role == "tool" && m.ToolCallID == "call_123" {
			hasToolMsg = true
			if m.Content != "sunny" {
				t.Errorf("expected tool response 'sunny', got %s", m.Content)
			}
		}
	}
	if !hasToolMsg {
		t.Error("expected tool message with result")
	}
}

func TestResponsesRequestToChatRequest_ToolChoice(t *testing.T) {
	input := json.RawMessage(`"Hello"`)
	toolChoice := json.RawMessage(`{"type":"function","name":"get_weather"}`)
	req := &dto.OpenAIResponsesRequest{
		Model:      "gpt-4",
		Input:      input,
		ToolChoice: toolChoice,
		Stream:     boolPtr(false),
	}

	chatReq, err := ResponsesRequestToChatRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Should convert to OpenAI format: {"type":"function","function":{"name":"..."}}
	tcMap, ok := chatReq.ToolChoice.(map[string]any)
	if !ok {
		t.Fatalf("expected tool_choice to be map, got %T", chatReq.ToolChoice)
	}
	if tcMap["type"] != "function" {
		t.Errorf("expected type 'function', got %v", tcMap["type"])
	}
	fnMap, ok := tcMap["function"].(map[string]any)
	if !ok {
		t.Fatalf("expected function to be map, got %T", tcMap["function"])
	}
	if fnMap["name"] != "get_weather" {
		t.Errorf("expected function name 'get_weather', got %v", fnMap["name"])
	}
}

func TestResponsesRequestToChatRequest_ThinkingLevel(t *testing.T) {
	input := json.RawMessage(`"Hello"`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "gpt-4",
		Input:  input,
		Stream: boolPtr(false),
	}

	// Without thinkingLevel, no reasoning_effort
	chatReq, err := ResponsesRequestToChatRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if chatReq.ReasoningEffort != "" {
		t.Errorf("expected empty reasoning_effort, got %s", chatReq.ReasoningEffort)
	}

	// With thinkingLevel
	chatReq, err = ResponsesRequestToChatRequest(req, "high")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if chatReq.ReasoningEffort != "high" {
		t.Errorf("expected reasoning_effort 'high', got %s", chatReq.ReasoningEffort)
	}

	// With explicit reasoning, thinkingLevel should be ignored
	req.Reasoning = &dto.ResponsesReasoning{Effort: "low", Summary: "detailed"}
	chatReq, err = ResponsesRequestToChatRequest(req, "high")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if chatReq.ReasoningEffort != "low" {
		t.Errorf("expected reasoning_effort 'low' (from req), got %s", chatReq.ReasoningEffort)
	}
}

func TestChatResponseToResponsesResponse_SimpleText(t *testing.T) {
	chatResp := map[string]any{
		"id":      "chatcmpl-123",
		"model":   "gpt-4",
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

	responsesResp, err := ChatResponseToResponsesResponse(chatResp, "gpt-4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if responsesResp.ID != "chatcmpl-123" {
		t.Errorf("expected ID chatcmpl-123, got %s", responsesResp.ID)
	}
	if responsesResp.Model != "gpt-4" {
		t.Errorf("expected model gpt-4, got %s", responsesResp.Model)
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
	if responsesResp.Output[0].Content[0].Text != "Hello!" {
		t.Errorf("expected text 'Hello!', got %s", responsesResp.Output[0].Content[0].Text)
	}
	if responsesResp.Usage == nil {
		t.Fatal("expected usage")
	}
	if responsesResp.Usage.InputTokens != 10 {
		t.Errorf("expected input_tokens 10, got %d", responsesResp.Usage.InputTokens)
	}
	if responsesResp.Usage.OutputTokens != 5 {
		t.Errorf("expected output_tokens 5, got %d", responsesResp.Usage.OutputTokens)
	}
}

func TestChatResponseToResponsesResponse_ToolCalls(t *testing.T) {
	chatResp := map[string]any{
		"id":    "chatcmpl-456",
		"model": "gpt-4",
		"choices": []any{
			map[string]any{
				"index":         0,
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role":    "assistant",
					"content": nil,
					"tool_calls": []any{
						map[string]any{
							"id":   "call_abc",
							"type": "function",
							"function": map[string]any{
								"name":      "get_weather",
								"arguments": `{"city":"NYC"}`,
							},
						},
					},
				},
			},
		},
	}

	responsesResp, err := ChatResponseToResponsesResponse(chatResp, "gpt-4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Should have function_call output
	var hasFuncCall bool
	for _, out := range responsesResp.Output {
		if out.Type == "function_call" {
			hasFuncCall = true
			if out.CallID != "call_abc" {
				t.Errorf("expected call_id 'call_abc', got %s", out.CallID)
			}
			if out.Name != "get_weather" {
				t.Errorf("expected name 'get_weather', got %s", out.Name)
			}
		}
	}
	if !hasFuncCall {
		t.Error("expected function_call output")
	}
}

func TestResponsesRequestToChatRequest_MultiModalImage(t *testing.T) {
	input := json.RawMessage(`[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"Describe this image"},{"type":"input_image","image_url":"https://example.com/image.png"}]}
	]`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "gpt-4",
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
	// Content should be an array with text and image
	contentParts := msg.Content.([]map[string]any)
	if len(contentParts) != 2 {
		t.Fatalf("expected 2 content parts, got %d", len(contentParts))
	}
	// First should be text
	if contentParts[0]["type"] != "text" {
		t.Errorf("expected first part type 'text', got %v", contentParts[0]["type"])
	}
	// Second should be image_url
	if contentParts[1]["type"] != "image_url" {
		t.Errorf("expected second part type 'image_url', got %v", contentParts[1]["type"])
	}
}

func TestResponsesRequestToChatRequest_RoleMapping(t *testing.T) {
	input := json.RawMessage(`[
		{"type":"message","role":"user","content":"Hello"},
		{"type":"message","role":"developer","content":"You are helpful"}
	]`)
	req := &dto.OpenAIResponsesRequest{
		Model:  "gpt-4",
		Input:  input,
		Stream: boolPtr(false),
	}

	chatReq, err := ResponsesRequestToChatRequest(req, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Developer role should be mapped to system and moved to front
	if chatReq.Messages[0].Role != "system" {
		t.Errorf("expected first msg role 'system', got %s", chatReq.Messages[0].Role)
	}
	if chatReq.Messages[1].Role != "user" {
		t.Errorf("expected second msg role 'user', got %s", chatReq.Messages[1].Role)
	}
}

func boolPtr(b bool) *bool {
	return &b
}
func TestResponsesRequestToChatRequest_SkipsUnknownItemsAndNestedTools(t *testing.T) {
	req := &dto.OpenAIResponsesRequest{
		Model:        "gpt-4",
		Instructions: json.RawMessage(`"sys"`),
		Input: json.RawMessage(`[
			{"type":"reasoning","id":"rs_1","summary":[]},
			{"type":"message","role":"user","content":"hi"},
			{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{\"q\":\"x\"}"},
			{"type":"function_call_output","call_id":"c1","output":"done"}
		]`),
		Tools: json.RawMessage(`[{"type":"function","function":{"name":"lookup","description":"d"}}]`),
	}
	chatReq, err := ResponsesRequestToChatRequest(req, "")
	if err != nil {
		t.Fatalf("ResponsesRequestToChatRequest error: %v", err)
	}
	if len(chatReq.Messages) != 4 {
		t.Fatalf("expected 4 messages (system,user,assistant tool call,tool), got %d: %v", len(chatReq.Messages), chatReq.Messages)
	}
	if chatReq.Messages[0].Role != "system" || chatReq.Messages[1].Role != "user" ||
		chatReq.Messages[2].Role != "assistant" || len(chatReq.Messages[2].ToolCalls) != 1 ||
		chatReq.Messages[3].Role != "tool" || chatReq.Messages[3].ToolCallID != "c1" {
		t.Errorf("unexpected converted messages: %+v", chatReq.Messages)
	}
	if len(chatReq.Tools) != 1 || chatReq.Tools[0].Function == nil || chatReq.Tools[0].Function.Name != "lookup" {
		t.Fatalf("expected nested function tool lookup, got %+v", chatReq.Tools)
	}
	params, ok := chatReq.Tools[0].Function.Parameters.(map[string]any)
	if !ok || params["type"] != "object" {
		t.Errorf("expected default object parameters, got %v", chatReq.Tools[0].Function.Parameters)
	}
}

func TestChatRequestToResponsesRequest_DefaultToolParameters(t *testing.T) {
	req := &dto.OpenAIChatRequest{
		Model:    "gpt-4",
		Messages: []dto.OpenAIMessage{{Role: "user", Content: "hi"}},
		Tools: []dto.OpenAITool{{
			Type:     "function",
			Function: &dto.FunctionRequest{Name: "lookup", Description: "d"},
		}},
	}
	respReq, err := ChatRequestToResponsesRequest(req)
	if err != nil {
		t.Fatalf("ChatRequestToResponsesRequest error: %v", err)
	}
	var tools []map[string]any
	if err := json.Unmarshal(respReq.Tools, &tools); err != nil {
		t.Fatalf("failed to unmarshal tools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(tools))
	}
	params, ok := tools[0]["parameters"].(map[string]any)
	if !ok || params["type"] != "object" {
		t.Errorf("expected default object parameters, got %v", tools[0]["parameters"])
	}
}
