package relay

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/proxy"
)

// ResponsesToClaudeAdaptor handles Requests from clients speaking the OpenAI Responses API,
// converts them to Claude Messages format for upstream, and converts responses back.
type ResponsesToClaudeAdaptor struct{}

func (a *ResponsesToClaudeAdaptor) GetRequestURL(info *RelayInfo) (string, error) {
	baseURL := info.BaseURL
	if strings.HasSuffix(baseURL, "/v1") {
		return fmt.Sprintf("%s/messages", baseURL), nil
	}
	return fmt.Sprintf("%s/v1/messages", baseURL), nil
}

func (a *ResponsesToClaudeAdaptor) SetupRequestHeader(req *http.Header, info *RelayInfo) error {
	req.Set("Content-Type", "application/json")
	req.Set("x-api-key", info.APIKey)
	req.Set("anthropic-version", "2023-06-01")
	for k, v := range info.CustomHeaders {
		req.Set(k, v)
	}
	return nil
}

func (a *ResponsesToClaudeAdaptor) ConvertRequest(c *gin.Context, info *RelayInfo, requestBody []byte) (any, error) {
	var responsesReq dto.OpenAIResponsesRequest
	if err := json.Unmarshal(requestBody, &responsesReq); err != nil {
		return nil, fmt.Errorf("failed to parse responses request: %w", err)
	}

	info.OriginModel = responsesReq.Model
	info.UpstreamModel = channel.ResolveModelAlias(responsesReq.Model)

	claudeReq, err := ResponsesToClaudeRequest(&responsesReq, info.ThinkingLevel)
	if err != nil {
		return nil, fmt.Errorf("failed to convert responses to claude: %w", err)
	}
	claudeReq["model"] = info.UpstreamModel
	return claudeReq, nil
}

func (a *ResponsesToClaudeAdaptor) DoRequest(c *gin.Context, info *RelayInfo, requestBody io.Reader) (any, error) {
	url, _ := a.GetRequestURL(info)
	httpReq, err := http.NewRequest("POST", url, requestBody)
	if err != nil {
		return nil, err
	}
	_ = a.SetupRequestHeader(&httpReq.Header, info)

	client := proxy.GetClientWithTimeout(getRequestTimeout())
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (a *ResponsesToClaudeAdaptor) DoResponse(c *gin.Context, resp *http.Response, info *RelayInfo) (any, error) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if info.IsStream {
		return string(body), nil
	}

	var claudeResp map[string]any
	if err := json.Unmarshal(body, &claudeResp); err != nil {
		var raw any
		if json.Unmarshal(body, &raw) == nil {
			return raw, nil
		}
		return nil, fmt.Errorf("failed to parse upstream Claude response: %w", err)
	}

	if errObj, ok := claudeResp["error"]; ok {
		errMsg := fmt.Sprintf("%v", errObj)
		return map[string]any{"error": map[string]any{"message": errMsg, "type": "upstream_error"}}, nil
	}

	responsesResp, err := ClaudeToResponsesResponse(claudeResp, info.OriginModel)
	if err != nil {
		return nil, fmt.Errorf("failed to convert Claude to responses: %w", err)
	}

	if responsesResp.Usage != nil {
		info.InputTokens = responsesResp.Usage.InputTokens
		info.OutputTokens = responsesResp.Usage.OutputTokens
	}

	return responsesResp, nil
}

// streamClaudeToResponses reads upstream Claude SSE events and writes
// OpenAI Responses API SSE events back to the client.
func (a *ResponsesToClaudeAdaptor) streamClaudeToResponses(c *gin.Context, httpResp *http.Response, info *RelayInfo) error {
	defer httpResp.Body.Close()

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")

	responseID := fmt.Sprintf("resp_%d", time.Now().UnixNano())
	outputItemID := fmt.Sprintf("msg_%d", time.Now().UnixNano())
	scanner := bufio.NewScanner(httpResp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 256*1024)

	var outputText strings.Builder
	var usageText strings.Builder
	sentCreated := false
	sentOutputItemAdded := false
	sentStop := false
	sawToolCall := false
	var model string
	createdAt := int(time.Now().Unix())

	// Tool call tracking
	toolCallIndexByID := make(map[string]int)
	toolCallNameByID := make(map[string]string)
	toolCallArgsByID := make(map[string]string)
	toolCallItemIDByID := make(map[string]string)

	sendEvent := func(eventType string, data map[string]any) bool {
		if data == nil {
			data = map[string]any{}
		}
		data["type"] = eventType
		b, err := json.Marshal(data)
		if err != nil {
			return false
		}
		if !info.FirstTokenRecorded {
			info.FirstTokenTime = time.Now()
			info.FirstTokenRecorded = true
		}
		if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", b); err != nil {
			return false
		}
		c.Writer.Flush()
		return true
	}

	sendResponseCreated := func() bool {
		if sentCreated {
			return true
		}
		sentCreated = true
		return sendEvent("response.created", map[string]any{
			"response": map[string]any{
				"id":         responseID,
				"object":     "response",
				"created_at": createdAt,
				"status":     "in_progress",
				"model":      info.OriginModel,
				"output":     []any{},
			},
		})
	}

	sendOutputItemAdded := func() bool {
		if sentOutputItemAdded {
			return true
		}
		if !sendResponseCreated() {
			return false
		}
		sentOutputItemAdded = true
		return sendEvent("response.output_item.added", map[string]any{
			"output_index": 0,
			"item": map[string]any{
				"type":   "message",
				"id":     outputItemID,
				"status": "in_progress",
				"role":   "assistant",
				"content": []any{},
			},
		})
	}

	for scanner.Scan() {
		line := scanner.Text()

		if !strings.HasPrefix(line, "event: ") && !strings.HasPrefix(line, "data: ") {
			continue
		}

	 eventType := ""
		dataStr := ""

		if strings.HasPrefix(line, "event: ") {
			eventType = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			dataStr = strings.TrimPrefix(line, "data: ")
		}

		if dataStr == "" {
			continue
		}

		var event map[string]any
		if err := json.Unmarshal([]byte(dataStr), &event); err != nil {
			continue
		}

		// Extract model from message_start
		if eventType == "message_start" {
			if msgRaw, ok := event["message"].(map[string]any); ok {
				if m, ok := msgRaw["model"].(string); ok && m != "" {
					model = m
					info.UpstreamModel = m
				}
			}
			sendResponseCreated()
			continue
		}

		// content_block_start
		if eventType == "content_block_start" {
			if !sendResponseCreated() {
				return nil
			}

			blockIndex, _ := event["index"].(float64)
			contentBlock, _ := event["content_block"].(map[string]any)
			blockType, _ := contentBlock["type"].(string)

			if blockType == "text" {
				if !sendOutputItemAdded() {
					return nil
				}
			} else if blockType == "tool_use" {
				sawToolCall = true
				toolID, _ := contentBlock["id"].(string)
				toolName, _ := contentBlock["name"].(string)
				if toolID != "" {
					itemID := fmt.Sprintf("fc_%s_%d", toolID, time.Now().UnixNano())
					toolCallItemIDByID[toolID] = itemID
					toolCallIndexByID[toolID] = int(blockIndex)
					toolCallNameByID[toolID] = toolName

					if !sentOutputItemAdded {
						sendOutputItemAdded()
						sendEvent("response.output_item.done", map[string]any{
							"output_index": 0,
							"item": map[string]any{
								"type":   "message",
								"id":     outputItemID,
								"status": "completed",
								"role":   "assistant",
								"content": []any{
									map[string]any{
										"type": "output_text",
										"text": outputText.String(),
									},
								},
							},
						})
					}
					sendEvent("response.output_item.added", map[string]any{
						"output_index": len(toolCallIndexByID),
						"item": map[string]any{
							"type":      "function_call",
							"id":        itemID,
							"call_id":   toolID,
							"name":      toolName,
							"arguments": "",
							"status":    "in_progress",
						},
					})
				}
			}
			continue
		}

		// content_block_delta
		if eventType == "content_block_delta" {
			delta, _ := event["delta"].(map[string]any)
			if delta == nil {
				continue
			}
			deltaType, _ := delta["type"].(string)

			if deltaType == "text_delta" {
				text, _ := delta["text"].(string)
				if text != "" {
					if !sendOutputItemAdded() {
						return nil
					}
					outputText.WriteString(text)
					usageText.WriteString(text)
					sendEvent("response.output_text.delta", map[string]any{
						"output_index":  0,
						"content_index": 0,
						"item_id":       outputItemID,
						"delta":         text,
					})
				}
			} else if deltaType == "thinking_delta" {
				if !sendResponseCreated() {
					return nil
				}
				thinking, _ := delta["thinking"].(string)
				if thinking != "" {
					usageText.WriteString(thinking)
					sendEvent("response.reasoning_summary_text.delta", map[string]any{
						"delta": thinking,
					})
				}
			} else if deltaType == "input_json_delta" {
				// Find the tool call index
				blockIndex, _ := event["index"].(float64)
				for cid, storedIdx := range toolCallIndexByID {
					if storedIdx == int(blockIndex) {
						partialJSON, _ := delta["partial_json"].(string)
						if partialJSON != "" {
							toolCallArgsByID[cid] += partialJSON
						}
						itemID := toolCallItemIDByID[cid]
						sendEvent("response.function_call_arguments.delta", map[string]any{
							"output_index":  len(toolCallIndexByID),
							"content_index": 0,
							"item_id":       itemID,
							"delta":         partialJSON,
						})
						break
					}
				}
			}
			continue
		}

		// content_block_stop
		if eventType == "content_block_stop" {
			continue
		}

		// message_delta - contains stop_reason and usage
		if eventType == "message_delta" {
			delta, _ := event["delta"].(map[string]any)
			if delta != nil {
				if stopReason, ok := delta["stop_reason"].(string); ok {
					_ = stopReason
				}
			}
			if usageRaw, ok := event["usage"].(map[string]any); ok {
				if pt, ok := usageRaw["output_tokens"].(float64); ok {
					info.OutputTokens = int(pt)
				}
			}
			continue
		}

		// message_stop - end of stream
		if eventType == "message_stop" {
			break
		}

		// Extract usage from full message (if present)
		if msgRaw, ok := event["message"].(map[string]any); ok {
			if usageRaw, ok := msgRaw["usage"].(map[string]any); ok {
				if pt, ok := usageRaw["input_tokens"].(float64); ok {
					info.InputTokens = int(pt)
				}
				if ct, ok := usageRaw["output_tokens"].(float64); ok {
					info.OutputTokens = int(ct)
				}
			}
		}
	}

	// Send output_text.done for the text content
	if !sawToolCall && sentOutputItemAdded {
		sendEvent("response.output_text.done", map[string]any{
			"output_index":  0,
			"content_index": 0,
			"item_id":       outputItemID,
			"text":          outputText.String(),
		})
	}

	// Close tool call items
	for callID, itemID := range toolCallItemIDByID {
		name := toolCallNameByID[callID]
		args := toolCallArgsByID[callID]
		sendEvent("response.output_item.done", map[string]any{
			"output_index": toolCallIndexByID[callID] + 1,
			"item": map[string]any{
				"type":      "function_call",
				"id":        itemID,
				"call_id":   callID,
				"name":      name,
				"arguments": args,
				"status":    "completed",
			},
		})
	}

	// Send output_item.done for text message if not yet sent
	if !sawToolCall && !sentStop {
		if sentOutputItemAdded {
			sendEvent("response.output_item.done", map[string]any{
				"output_index": 0,
				"item": map[string]any{
					"type":   "message",
					"id":     outputItemID,
					"status": "completed",
					"role":   "assistant",
					"content": []any{
						map[string]any{
							"type": "output_text",
							"text": outputText.String(),
						},
					},
				},
			})
		}
	}

	// Fallback: send response.created if we never sent it
	if !sentCreated {
		sendResponseCreated()
	}

	// Estimate usage
	if info.InputTokens == 0 && info.PreCountTokens > 0 {
		info.InputTokens = info.PreCountTokens
	}
	if info.OutputTokens == 0 && usageText.Len() > 0 {
		info.OutputTokens = len(usageText.String()) / 4
	}

	// Send response.completed
	totalTokens := info.InputTokens + info.OutputTokens
	sendEvent("response.completed", map[string]any{
		"response": map[string]any{
			"id":         responseID,
			"object":     "response",
			"created_at": createdAt,
			"status":     "completed",
			"model": func() string {
				if model != "" {
					return model
				}
				return info.OriginModel
			}(),
			"output": func() []any {
				if sawToolCall {
					var items []any
					for callID, itemID := range toolCallItemIDByID {
						items = append(items, map[string]any{
							"type":      "function_call",
							"id":        itemID,
							"call_id":   callID,
							"name":      toolCallNameByID[callID],
							"arguments": toolCallArgsByID[callID],
						})
					}
					return items
				}
				return []any{
					map[string]any{
						"type":   "message",
						"id":     outputItemID,
						"status": "completed",
						"role":   "assistant",
						"content": []any{
							map[string]any{
								"type": "output_text",
								"text": outputText.String(),
							},
						},
					},
				}
			}(),
			"usage": map[string]any{
				"input_tokens":  info.InputTokens,
				"output_tokens": info.OutputTokens,
				"total_tokens":  totalTokens,
			},
		},
	})

	sentStop = true

	// Final [DONE]
	fmt.Fprintf(c.Writer, "data: [DONE]\n\n")
	c.Writer.Flush()

	return nil
}

func (a *ResponsesToClaudeAdaptor) GetModelList() []string {
	return []string{}
}

func (a *ResponsesToClaudeAdaptor) GetChannelName() string {
	return "openai-responses-to-claude"
}

// ResponsesToClaudeRequest converts an OpenAI Responses API request to Claude Messages format.
func ResponsesToClaudeRequest(req *dto.OpenAIResponsesRequest, thinkingLevel string) (map[string]any, error) {
	if req == nil {
		return nil, fmt.Errorf("request is nil")
	}
	if req.Model == "" {
		return nil, fmt.Errorf("model is required")
	}

	claudeReq := make(map[string]any)

	// Parse input: can be a string or an array of items
	var inputItems []map[string]any
	if len(req.Input) > 0 {
		var inputStr string
		if err := json.Unmarshal(req.Input, &inputStr); err == nil {
			// Single string input
			claudeReq["messages"] = []map[string]any{
				{"role": "user", "content": inputStr},
			}
		} else if err := json.Unmarshal(req.Input, &inputItems); err != nil {
			return nil, fmt.Errorf("failed to parse input: %w", err)
		}
	}

	// Parse instructions as system prompt
	var instructions string
	if len(req.Instructions) > 0 {
		_ = json.Unmarshal(req.Instructions, &instructions)
	}
	if instructions != "" {
		claudeReq["system"] = instructions
	}

	// Convert input items to Claude messages
	if len(inputItems) > 0 {
		var messages []map[string]any
		for _, item := range inputItems {
			itemType, _ := item["type"].(string)

			// function_call_output → tool_result
			if itemType == "function_call_output" {
				callID, _ := item["call_id"].(string)
				output, _ := item["output"].(string)
				messages = append(messages, map[string]any{
					"role": "user",
					"content": []map[string]any{
						{
							"type":      "tool_result",
							"tool_use_id": callID,
							"content":   output,
						},
					},
				})
				continue
			}

			// function_call → assistant message with tool_use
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
				// Ensure valid JSON
				if args == "" || args == "{}" {
					args = "{}"
				}
				messages = append(messages, map[string]any{
					"role": "assistant",
					"content": []map[string]any{
						{
							"type":  "tool_use",
							"id":    callID,
							"name":  name,
							"input": json.RawMessage(args),
						},
					},
				})
				continue
			}

			// Regular message with role
			role, _ := item["role"].(string)
			if role == "" {
				role = "user"
			}
			// Map Responses API roles to Claude roles
			if role == "system" || role == "developer" {
				claudeSystem, _ := claudeReq["system"].(string)
				if claudeSystem == "" {
					claudeReq["system"] = extractTextFromContent(item["content"])
				}
				continue
			}

			// Handle content: string or array of content parts
			var content any
			if contentRaw, ok := item["content"]; ok {
				switch c := contentRaw.(type) {
				case string:
					content = c
				case []any:
					var parts []map[string]any
					for _, part := range c {
						if m, ok := part.(map[string]any); ok {
							textType, _ := m["type"].(string)
							if textType == "input_text" || textType == "output_text" || textType == "text" {
								if t, ok := m["text"].(string); ok && t != "" {
									parts = append(parts, map[string]any{
										"type": "text",
										"text": t,
									})
								}
							}
						}
					}
					if len(parts) > 0 {
						if len(parts) == 1 {
							content = parts[0]["text"]
						} else {
							content = parts
						}
					} else {
						content = fmt.Sprintf("%v", c)
					}
				default:
					content = fmt.Sprintf("%v", c)
				}
			} else {
				content = ""
			}

			messages = append(messages, map[string]any{
				"role":    role,
				"content": content,
			})
		}
		if len(messages) > 0 {
			claudeReq["messages"] = messages
		}
	}

	// If no messages, add a default empty user message
	if _, ok := claudeReq["messages"]; !ok {
		claudeReq["messages"] = []map[string]any{
			{"role": "user", "content": ""},
		}
	}

	// Convert tools
	if len(req.Tools) > 0 {
		var tools []map[string]any
		if err := json.Unmarshal(req.Tools, &tools); err == nil {
			var claudeTools []map[string]any
			for _, tool := range tools {
				toolType, _ := tool["type"].(string)
				if toolType == "" {
					toolType = "function"
				}
				if toolType == "function" {
					name, _ := tool["name"].(string)
					desc, _ := tool["description"].(string)
					t := map[string]any{
						"type":        "function",
						"name":        name,
						"description": desc,
						"input_schema": tool["parameters"],
					}
					claudeTools = append(claudeTools, t)
				}
			}
			if len(claudeTools) > 0 {
				claudeReq["tools"] = claudeTools
			}
		}
	}

	// Convert tool_choice
	if len(req.ToolChoice) > 0 {
		var tc any
		if err := json.Unmarshal(req.ToolChoice, &tc); err == nil {
			switch v := tc.(type) {
			case string:
				mapped := v
				if v == "required" {
					mapped = "any"
				}
				claudeReq["tool_choice"] = map[string]any{"type": mapped}
			case map[string]any:
				t, _ := v["type"].(string)
				if t == "function" {
					// OpenAI: {"type": "function", "function": {"name": "..."}}
					// Claude: {"type": "tool", "name": "..."}
					functionObj, _ := v["function"].(map[string]any)
					if functionObj != nil {
						if name, ok := functionObj["name"].(string); ok && name != "" {
							claudeReq["tool_choice"] = map[string]any{
								"type": "tool",
								"name": name,
							}
						} else {
							claudeReq["tool_choice"] = v
						}
					} else {
						claudeReq["tool_choice"] = v
					}
				} else {
					claudeReq["tool_choice"] = v
				}
			default:
				claudeReq["tool_choice"] = v
			}
		}
	}

	// max_output_tokens → max_tokens
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens > 0 {
		claudeReq["max_tokens"] = *req.MaxOutputTokens
	} else {
		claudeReq["max_tokens"] = 4096
	}

	// temperature
	if req.Temperature != nil {
		claudeReq["temperature"] = *req.Temperature
	}

	// top_p
	if req.TopP != nil {
		claudeReq["top_p"] = *req.TopP
	}

	// stream
	if req.Stream != nil && *req.Stream {
		claudeReq["stream"] = true
	}

	// reasoning / thinking
	thinkingLevelUsed := ""
	if req.Reasoning != nil && req.Reasoning.Effort != "" {
		thinkingLevelUsed = req.Reasoning.Effort
	} else if thinkingLevel != "" {
		thinkingLevelUsed = thinkingLevel
	}
	if thinkingLevelUsed != "" {
		claudeReq["thinking"] = reasoningToThinking(thinkingLevelUsed)
	}

	return claudeReq, nil
}

// reasoningToThinking converts OpenAI reasoning_effort to Claude thinking settings.
// Claude thinking uses "adaptive", "enabled" (with budget_tokens), or "disabled".
func reasoningToThinking(effort string) map[string]any {
	switch effort {
	case "low":
		return map[string]any{
			"type":          "enabled",
			"budget_tokens": 1024,
		}
	case "medium":
		return map[string]any{
			"type":          "enabled",
			"budget_tokens": 5120,
		}
	case "high":
		return map[string]any{
			"type":          "enabled",
			"budget_tokens": 10240,
		}
	case "none":
		return map[string]any{"type": "disabled"}
	default:
		return map[string]any{"type": "disabled"}
	}
}

// ClaudeToResponsesResponse converts a Claude responses to OpenAI Responses format.
func ClaudeToResponsesResponse(claudeResp map[string]any, model string) (*dto.OpenAIResponsesResponse, error) {
	resp := &dto.OpenAIResponsesResponse{
		ID:        fmt.Sprintf("resp_%d", time.Now().UnixNano()),
		Object:    "response",
		CreatedAt: int(time.Now().Unix()),
		Status:    "completed",
		Model:     model,
	}

	if id, ok := claudeResp["id"].(string); ok {
		resp.ID = id
	}
	if m, ok := claudeResp["model"].(string); ok && m != "" {
		resp.Model = m
	}

	// Extract content
	if contentBlocks, ok := claudeResp["content"].([]any); ok && len(contentBlocks) > 0 {
		var outputItems []dto.ResponsesOutput
		hasToolUse := false
		var textParts []dto.ResponsesOutputContent

		for _, block := range contentBlocks {
			blockMap, ok := block.(map[string]any)
			if !ok {
				continue
			}
			blockType, _ := blockMap["type"].(string)

			switch blockType {
			case "text":
				text, _ := blockMap["text"].(string)
				if text != "" {
					textParts = append(textParts, dto.ResponsesOutputContent{
						Type: "output_text",
						Text: text,
					})
				}
			case "tool_use":
				hasToolUse = true
				callID, _ := blockMap["id"].(string)
				name, _ := blockMap["name"].(string)
				input, _ := blockMap["input"].(map[string]any)
				var argsRaw json.RawMessage
				if input != nil {
					b, err := json.Marshal(input)
					if err == nil {
						argsRaw = b
					}
				}
				outputItems = append(outputItems, dto.ResponsesOutput{
					Type:      "function_call",
					ID:        fmt.Sprintf("fc_%d", time.Now().UnixNano()),
					CallID:    callID,
					Name:      name,
					Arguments: argsRaw,
				})
			case "thinking":
				// Skip thinking blocks - not exposed in Responses API
				continue
			}

			// If we have tool_use blocks, we need to insert the text message before them
			if hasToolUse && len(textParts) > 0 {
				outputItems = append([]dto.ResponsesOutput{{
					Type:    "message",
					ID:      fmt.Sprintf("msg_%d", time.Now().UnixNano()),
					Status:  "completed",
					Role:    "assistant",
					Content: textParts,
				}}, outputItems...)
				textParts = nil
			}
		}
		// Append remaining text parts as a message output
		if len(textParts) > 0 {
			outputItems = append(outputItems, dto.ResponsesOutput{
				Type:    "message",
				ID:      fmt.Sprintf("msg_%d", time.Now().UnixNano()),
				Status:  "completed",
				Role:    "assistant",
				Content: textParts,
			})
		}

		resp.Output = outputItems
	}

	// Usage
	if usageRaw, ok := claudeResp["usage"].(map[string]any); ok {
		inputTokens, _ := usageRaw["input_tokens"].(float64)
		outputTokens, _ := usageRaw["output_tokens"].(float64)
		totalTokens := int(inputTokens) + int(outputTokens)
		resp.Usage = &dto.ResponsesUsage{
			InputTokens:  int(inputTokens),
			OutputTokens: int(outputTokens),
			TotalTokens:  totalTokens,
		}
	}

	return resp, nil
}

// extractTextFromContent extracts text from a response item content.
func extractTextFromContent(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var texts []string
		for _, p := range c {
			if m, ok := p.(map[string]any); ok {
				if t, ok := m["text"].(string); ok && t != "" {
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