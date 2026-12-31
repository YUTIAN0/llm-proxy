package relay

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/llm-proxy/dto"
)

// ResponsesRequestToChatRequest converts an OpenAI Responses API request to Chat Completions format.
// This is used when a client sends a Responses-format request but the upstream only supports Chat Completions.
// If thinkingLevel is non-empty (e.g. "high", "none"), it is used as a fallback reasoning_effort
// when the request does not already specify one.
func ResponsesRequestToChatRequest(req *dto.OpenAIResponsesRequest, thinkingLevel string) (*dto.OpenAIChatRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("request is nil")
	}
	if req.Model == "" {
		return nil, fmt.Errorf("model is required")
	}

	chatReq := &dto.OpenAIChatRequest{
		Model:       req.Model,
		Stream:      req.Stream,
		Temperature: req.Temperature,
		TopP:        req.TopP,
	}
	if len(req.Text) > 0 {
		chatReq.ResponseFormat = responsesTextToResponseFormat(req.Text)
	}
	if len(req.ParallelToolCalls) > 0 {
		var parallel bool
		if json.Unmarshal(req.ParallelToolCalls, &parallel) == nil {
			chatReq.ParallelToolCalls = &parallel
		}
	}
	if len(req.User) > 0 {
		var user string
		if json.Unmarshal(req.User, &user) == nil && user != "" {
			chatReq.User = user
		}
	}
	if req.Stream != nil && *req.Stream {
		// Request usage on the final Chat Completions chunk so the converted
		// response.completed event carries accurate token counts.
		chatReq.StreamOptions = &dto.StreamOptions{IncludeUsage: true}
	}

	// Parse input: can be a string or an array of items
	var inputItems []map[string]any
	if len(req.Input) > 0 {
		// Try as string first
		var inputStr string
		if err := json.Unmarshal(req.Input, &inputStr); err == nil {
			chatReq.Messages = []dto.OpenAIMessage{
				{Role: "user", Content: inputStr},
			}
		} else if err := json.Unmarshal(req.Input, &inputItems); err != nil {
			return nil, fmt.Errorf("failed to parse input: %w", err)
		}
	}

	// Parse instructions as system message
	var instructions string
	if len(req.Instructions) > 0 {
		_ = json.Unmarshal(req.Instructions, &instructions)
	}
	if instructions != "" {
		chatReq.Messages = append([]dto.OpenAIMessage{
			{Role: "system", Content: instructions},
		}, chatReq.Messages...)
	}

	// Convert input items to messages
	for _, item := range inputItems {
		itemType, _ := item["type"].(string)

		// function_call_output → tool message
		if itemType == "function_call_output" {
			callID, _ := item["call_id"].(string)
			output := ""
			if s, ok := item["output"].(string); ok {
				output = s
			} else if item["output"] != nil {
				if b, err := json.Marshal(item["output"]); err == nil {
					output = string(b)
				}
			}
			chatReq.Messages = append(chatReq.Messages, dto.OpenAIMessage{
				Role:       "tool",
				ToolCallID: callID,
				Content:    output,
			})
			continue
		}

		// function_call → will be added as tool_calls on the assistant message
		if itemType == "function_call" {
			callID, _ := item["call_id"].(string)
			name, _ := item["name"].(string)
			var args string
			if a, ok := item["arguments"].(string); ok {
				args = a
			} else if item["arguments"] != nil {
				b, _ := json.Marshal(item["arguments"])
				args = string(b)
			}
			if args == "" {
				args = "{}"
			}
			// Attach to last assistant message or create one
			lastIdx := len(chatReq.Messages) - 1
			if lastIdx >= 0 && chatReq.Messages[lastIdx].Role == "assistant" {
				chatReq.Messages[lastIdx].ToolCalls = append(chatReq.Messages[lastIdx].ToolCalls, dto.ToolCall{
					ID:   callID,
					Type: "function",
					Function: dto.FunctionResponse{
						Name:      name,
						Arguments: args,
					},
				})
			} else {
				chatReq.Messages = append(chatReq.Messages, dto.OpenAIMessage{
					Role: "assistant",
					ToolCalls: []dto.ToolCall{
						{
							ID:   callID,
							Type: "function",
							Function: dto.FunctionResponse{
								Name:      name,
								Arguments: args,
							},
						},
					},
				})
			}
			continue
		}

		// Regular message with role; skip non-message response items such as
		// "reasoning" or "item_reference" rather than turning them into empty turns.
		if itemType != "" && itemType != "message" {
			continue
		}
		role, _ := item["role"].(string)
		if role == "" {
			role = "user"
		}
		// Map Responses API roles to Chat Completions roles
		if role == "developer" {
			role = "system"
		}

		// Handle content: string or array of content parts
		var content any
		if contentRaw, ok := item["content"]; ok {
			switch c := contentRaw.(type) {
			case string:
				content = c
			case []any:
				// Check if it's simple text content parts
				var texts []string
				var imageParts []map[string]any
				for _, part := range c {
					if m, ok := part.(map[string]any); ok {
						textType, _ := m["type"].(string)
						if textType == "input_text" || textType == "output_text" || textType == "text" {
							if t, ok := m["text"].(string); ok && t != "" {
								texts = append(texts, t)
							}
						} else if textType == "input_image" {
							// Convert to OpenAI image_url format
							if imageURL, ok := m["image_url"].(string); ok && imageURL != "" {
								imageParts = append(imageParts, map[string]any{
									"type": "image_url",
									"image_url": map[string]any{
										"url": imageURL,
									},
								})
							}
						}
					}
				}
				if len(texts) > 0 && len(imageParts) > 0 {
					// Mixed: build array with both text and images
					var parts []map[string]any
					parts = append(parts, map[string]any{"type": "text", "text": strings.Join(texts, "\n")})
					parts = append(parts, imageParts...)
					content = parts
				} else if len(texts) > 0 {
					content = strings.Join(texts, "\n")
				} else if len(imageParts) > 0 {
					content = imageParts
				} else {
					content = fmt.Sprintf("%v", c)
				}
			default:
				content = fmt.Sprintf("%v", contentRaw)
			}
		} else {
			content = ""
		}

		chatReq.Messages = append(chatReq.Messages, dto.OpenAIMessage{
			Role:    role,
			Content: content,
		})
	}

	// Move all system/developer messages to the front and merge into a single
	// system message. Some upstreams (e.g. new-api/vllm) only allow one system
	// message at the beginning.
	var systemParts []string
	var otherMsgs []dto.OpenAIMessage
	for _, m := range chatReq.Messages {
		if m.Role == "system" {
			if content, ok := m.Content.(string); ok && content != "" {
				systemParts = append(systemParts, content)
			}
		} else {
			otherMsgs = append(otherMsgs, m)
		}
	}
	if len(systemParts) > 0 {
		merged := dto.OpenAIMessage{Role: "system", Content: strings.Join(systemParts, "\n\n")}
		chatReq.Messages = append([]dto.OpenAIMessage{merged}, otherMsgs...)
	} else {
		chatReq.Messages = otherMsgs
	}

	// If no messages were created, add a default empty user message
	if len(chatReq.Messages) == 0 {
		chatReq.Messages = []dto.OpenAIMessage{
			{Role: "user", Content: ""},
		}
	}

	// Convert tools
	if len(req.Tools) > 0 {
		var tools []map[string]any
		if err := json.Unmarshal(req.Tools, &tools); err == nil {
			for _, tool := range tools {
				toolType, _ := tool["type"].(string)
				if toolType == "" {
					toolType = "function"
				}
				if toolType == "function" {
					name, _ := tool["name"].(string)
					desc, _ := tool["description"].(string)
					params := tool["parameters"]
					if fn, ok := tool["function"].(map[string]any); ok {
						if name == "" {
							name, _ = fn["name"].(string)
						}
						if desc == "" {
							desc, _ = fn["description"].(string)
						}
						if params == nil {
							params = fn["parameters"]
						}
					}
					if params == nil {
						params = map[string]any{"type": "object", "properties": map[string]any{}}
					}
					ot := dto.OpenAITool{
						Type: "function",
						Function: &dto.FunctionRequest{
							Name:        name,
							Description: desc,
							Parameters:  params,
						},
					}
					chatReq.Tools = append(chatReq.Tools, ot)
				}
			}
		}
	}

	// Convert tool_choice
	if len(req.ToolChoice) > 0 {
		var tc any
		if err := json.Unmarshal(req.ToolChoice, &tc); err == nil {
			switch v := tc.(type) {
			case string:
				chatReq.ToolChoice = v
			case map[string]any:
				// Responses: {"type":"function","name":"..."} → Chat: {"type":"function","function":{"name":"..."}}
				t, _ := v["type"].(string)
				if t == "function" {
					if name, ok := v["name"].(string); ok && name != "" {
						chatReq.ToolChoice = map[string]any{
							"type": "function",
							"function": map[string]any{
								"name": name,
							},
						}
					} else {
						chatReq.ToolChoice = v
					}
				} else {
					chatReq.ToolChoice = v
				}
			default:
				chatReq.ToolChoice = v
			}
		}
	}

	// max_output_tokens → max_tokens
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens > 0 {
		chatReq.MaxTokens = req.MaxOutputTokens
	}

	// reasoning
	if req.Reasoning != nil && req.Reasoning.Effort != "" {
		chatReq.ReasoningEffort = req.Reasoning.Effort
	} else if thinkingLevel != "" {
		chatReq.ReasoningEffort = thinkingLevel
	}

	return chatReq, nil
}

// responsesTextToResponseFormat extracts Responses text.format and maps it to
// OpenAI Chat response_format.
func responsesTextToResponseFormat(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var textCfg struct {
		Format map[string]any `json:"format"`
	}
	if err := json.Unmarshal(raw, &textCfg); err != nil || textCfg.Format == nil {
		return nil
	}
	format := textCfg.Format
	t, _ := format["type"].(string)
	switch t {
	case "text":
		return map[string]any{"type": "text"}
	case "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		js := map[string]any{}
		for _, k := range []string{"name", "schema", "strict", "description"} {
			if v, ok := format[k]; ok {
				js[k] = v
			}
		}
		if js["name"] == nil {
			js["name"] = "response"
		}
		if js["schema"] == nil {
			js["schema"] = map[string]any{"type": "object"}
		}
		return map[string]any{"type": "json_schema", "json_schema": js}
	}
	return nil
}

// chatResponseFormatToResponsesText maps OpenAI Chat response_format to the
// Responses API text.format object.
func chatResponseFormatToResponsesText(rf any) json.RawMessage {
	if rf == nil {
		return nil
	}
	m, ok := rf.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	t, _ := m["type"].(string)
	var format map[string]any
	switch t {
	case "json_object":
		format = map[string]any{"type": "json_object"}
	case "json_schema":
		format = map[string]any{"type": "json_schema"}
		if js, ok := m["json_schema"].(map[string]any); ok {
			for _, k := range []string{"name", "schema", "strict", "description"} {
				if v, ok := js[k]; ok {
					format[k] = v
				}
			}
		} else {
			for _, k := range []string{"name", "schema", "strict", "description"} {
				if v, ok := m[k]; ok {
					format[k] = v
				}
			}
		}
		if format["name"] == nil {
			format["name"] = "response"
		}
		if format["schema"] == nil {
			format["schema"] = map[string]any{"type": "object"}
		}
	case "text":
		format = map[string]any{"type": "text"}
	default:
		return nil
	}
	b, err := json.Marshal(map[string]any{"format": format})
	if err != nil {
		return nil
	}
	return b
}

// ChatResponseToResponsesResponse converts an OpenAI Chat Completions response to Responses API format.
func ChatResponseToResponsesResponse(chatResp map[string]any, model string) (*dto.OpenAIResponsesResponse, error) {
	resp := &dto.OpenAIResponsesResponse{
		ID:        fmt.Sprintf("resp_%d", time.Now().UnixNano()),
		Object:    "response",
		CreatedAt: int(time.Now().Unix()),
		Status:    "completed",
		Model:     model,
	}

	// Extract from chat response
	if id, ok := chatResp["id"].(string); ok {
		resp.ID = id
	}
	if m, ok := chatResp["model"].(string); ok && m != "" {
		resp.Model = m
	}
	if created, ok := chatResp["created"].(float64); ok {
		resp.CreatedAt = int(created)
	}

	// Extract choices
	if choices, ok := chatResp["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			msg, _ := choice["message"].(map[string]any)
			role, _ := msg["role"].(string)
			if role == "" {
				role = "assistant"
			}

			content, _ := msg["content"].(string)
			output := dto.ResponsesOutput{
				Type:   "message",
				ID:     fmt.Sprintf("msg_%d", time.Now().UnixNano()),
				Role:   role,
				Status: "completed",
			}

			// Preserve assistant text alongside tool calls.
			hasMessage := false
			if content != "" {
				output.Content = []dto.ResponsesOutputContent{
					{Type: "output_text", Text: content},
				}
				resp.Output = append(resp.Output, output)
				hasMessage = true
			}

			// Check for tool_calls
			if toolCallsRaw, ok := msg["tool_calls"].([]any); ok && len(toolCallsRaw) > 0 {
				for _, tc := range toolCallsRaw {
					if tcMap, ok := tc.(map[string]any); ok {
						callID, _ := tcMap["id"].(string)
						if callID == "" {
							callID = fmt.Sprintf("call_%d", time.Now().UnixNano())
						}
						fn, _ := tcMap["function"].(map[string]any)
						name, _ := fn["name"].(string)
						args, _ := fn["arguments"].(string)
						if args == "" {
							args = "{}"
						}

						// Responses API expects arguments to be a JSON-encoded string.
						argsRaw, _ := json.Marshal(args)
						resp.Output = append(resp.Output, dto.ResponsesOutput{
							Type:      "function_call",
							ID:        fmt.Sprintf("fc_%d", time.Now().UnixNano()),
							CallID:    callID,
							Name:      name,
							Arguments: argsRaw,
						})
					}
				}
			} else if !hasMessage {
				resp.Output = append(resp.Output, output)
			}
		}
	}

	// Usage
	if usageRaw, ok := chatResp["usage"].(map[string]any); ok {
		promptTokens, _ := usageRaw["prompt_tokens"].(float64)
		completionTokens, _ := usageRaw["completion_tokens"].(float64)
		totalTokens, _ := usageRaw["total_tokens"].(float64)
		resp.Usage = &dto.ResponsesUsage{
			InputTokens:  int(promptTokens),
			OutputTokens: int(completionTokens),
			TotalTokens:  int(totalTokens),
		}
		if resp.Usage.TotalTokens == 0 {
			resp.Usage.TotalTokens = resp.Usage.InputTokens + resp.Usage.OutputTokens
		}
	}

	return resp, nil
}

// ChatRequestToResponsesRequest converts an OpenAI Chat Completions request to Responses API format.
func ChatRequestToResponsesRequest(req *dto.OpenAIChatRequest) (*dto.OpenAIResponsesRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("request is nil")
	}
	if req.Model == "" {
		return nil, fmt.Errorf("model is required")
	}

	var instructionsParts []string
	inputItems := make([]map[string]any, 0, len(req.Messages))

	for _, msg := range req.Messages {
		role := msg.Role

		// system/developer → instructions
		if role == "system" || role == "developer" {
			text := extractMsgText(msg.Content)
			if text != "" {
				instructionsParts = append(instructionsParts, text)
			}
			continue
		}

		// tool result → function_call_output
		if role == "tool" {
			output := extractMsgText(msg.Content)
			callID := msg.ToolCallID
			if callID == "" {
				inputItems = append(inputItems, map[string]any{
					"role":    "user",
					"content": output,
				})
				continue
			}
			inputItems = append(inputItems, map[string]any{
				"type":    "function_call_output",
				"call_id": callID,
				"output":  output,
			})
			continue
		}

		// Build content
		text := extractMsgText(msg.Content)
		item := map[string]any{"role": role}
		if text != "" {
			item["content"] = text
		}
		inputItems = append(inputItems, item)

		// assistant tool_calls → function_call items
		if role == "assistant" {
			for _, tc := range msg.ToolCalls {
				name := tc.Function.Name
				if name == "" {
					continue
				}
				args := tc.Function.Arguments
				if args == "" {
					args = "{}"
				}
				inputItems = append(inputItems, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      name,
					"arguments": args,
				})
			}
		}
	}

	// Build input JSON
	inputRaw, err := json.Marshal(inputItems)
	if err != nil {
		return nil, err
	}

	// Build instructions JSON
	var instructionsRaw json.RawMessage
	if len(instructionsParts) > 0 {
		instructions := strings.Join(instructionsParts, "\n\n")
		instructionsRaw, _ = json.Marshal(instructions)
	}

	// Build tools JSON
	var toolsRaw json.RawMessage
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, tool := range req.Tools {
			if tool.Function == nil {
				continue
			}
			params := tool.Function.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			t := map[string]any{
				"type":        "function",
				"name":        tool.Function.Name,
				"description": tool.Function.Description,
				"parameters":  params,
			}
			tools = append(tools, t)
		}
		toolsRaw, _ = json.Marshal(tools)
	}

	// Build tool_choice JSON
	var toolChoiceRaw json.RawMessage
	if req.ToolChoice != nil {
		switch v := req.ToolChoice.(type) {
		case string:
			toolChoiceRaw, _ = json.Marshal(v)
		default:
			b, _ := json.Marshal(v)
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				if t, _ := m["type"].(string); t == "function" {
					if fn, ok := m["function"].(map[string]any); ok {
						if name, _ := fn["name"].(string); name != "" {
							toolChoiceRaw, _ = json.Marshal(map[string]any{
								"type": "function",
								"name": name,
							})
						} else {
							toolChoiceRaw = b
						}
					} else {
						toolChoiceRaw = b
					}
				} else {
					toolChoiceRaw = b
				}
			} else {
				toolChoiceRaw = b
			}
		}
	}

	// max_output_tokens
	maxOutputTokens := 0
	if req.MaxTokens != nil && *req.MaxTokens > maxOutputTokens {
		maxOutputTokens = *req.MaxTokens
	}
	if req.MaxCompletionTokens != nil && *req.MaxCompletionTokens > maxOutputTokens {
		maxOutputTokens = *req.MaxCompletionTokens
	}

	out := &dto.OpenAIResponsesRequest{
		Model:        req.Model,
		Input:        inputRaw,
		Instructions: instructionsRaw,
		Stream:       req.Stream,
		Temperature:  req.Temperature,
		ToolChoice:   toolChoiceRaw,
		Tools:        toolsRaw,
		TopP:         req.TopP,
	}
	if maxOutputTokens > 0 {
		out.MaxOutputTokens = &maxOutputTokens
	}
	if req.ReasoningEffort != "" {
		out.Reasoning = &dto.ResponsesReasoning{
			Effort:  req.ReasoningEffort,
			Summary: "detailed",
		}
	}
	if req.ResponseFormat != nil {
		if textRaw := chatResponseFormatToResponsesText(req.ResponseFormat); len(textRaw) > 0 {
			out.Text = textRaw
		}
	}
	if req.ParallelToolCalls != nil {
		if b, err := json.Marshal(*req.ParallelToolCalls); err == nil {
			out.ParallelToolCalls = b
		}
	}
	if req.User != "" {
		if b, err := json.Marshal(req.User); err == nil {
			out.User = b
		}
	}

	return out, nil
}

// ResponsesResponseToChatResponse converts an OpenAI Responses API response to Chat Completions format.
func ResponsesResponseToChatResponse(resp *dto.OpenAIResponsesResponse, model string) map[string]any {
	text := extractOutputText(resp)

	// Extract tool calls
	var toolCalls []map[string]any
	for _, out := range resp.Output {
		if out.Type != "function_call" {
			continue
		}
		name := strings.TrimSpace(out.Name)
		if name == "" {
			continue
		}
		callID := strings.TrimSpace(out.CallID)
		if callID == "" {
			callID = strings.TrimSpace(out.ID)
		}
		toolCalls = append(toolCalls, map[string]any{
			"id":   callID,
			"type": "function",
			"function": map[string]any{
				"name":      name,
				"arguments": out.ArgumentsString(),
			},
		})
	}

	finishReason := "stop"
	if resp.Status == "incomplete" {
		finishReason = "length"
	}
	if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}

	msg := map[string]any{
		"role":    "assistant",
		"content": text,
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
		if text == "" {
			msg["content"] = nil
		}
	}

	result := map[string]any{
		"id":      resp.ID,
		"object":  "chat.completion",
		"created": resp.CreatedAt,
		"model":   model,
		"choices": []map[string]any{
			{
				"index":         0,
				"message":       msg,
				"finish_reason": finishReason,
			},
		},
	}

	// Usage
	if resp.Usage != nil {
		usage := map[string]any{
			"prompt_tokens":     resp.Usage.InputTokens,
			"completion_tokens": resp.Usage.OutputTokens,
			"total_tokens":      resp.Usage.TotalTokens,
		}
		if resp.Usage.TotalTokens == 0 {
			usage["total_tokens"] = resp.Usage.InputTokens + resp.Usage.OutputTokens
		}
		result["usage"] = usage
	}

	return result
}

// extractOutputText extracts text from Responses API output items.
func extractOutputText(resp *dto.OpenAIResponsesResponse) string {
	if resp == nil || len(resp.Output) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, out := range resp.Output {
		if out.Type != "message" {
			continue
		}
		for _, c := range out.Content {
			if c.Type == "output_text" && c.Text != "" {
				sb.WriteString(c.Text)
			}
		}
	}
	if sb.Len() > 0 {
		return sb.String()
	}
	// Fallback: collect any text
	for _, out := range resp.Output {
		for _, c := range out.Content {
			if c.Text != "" {
				sb.WriteString(c.Text)
			}
		}
	}
	return sb.String()
}

// extractMsgText extracts text from message content (string or array).
func extractMsgText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var texts []string
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					texts = append(texts, t)
				}
			}
		}
		return strings.Join(texts, "\n")
	default:
		if content != nil {
			return fmt.Sprintf("%v", content)
		}
	}
	return ""
}
