package relay

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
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
	if responsesReq.Stream != nil && *responsesReq.Stream {
		info.IsStream = true
	}

	claudeReq, err := ResponsesToClaudeRequest(&responsesReq, info.ThinkingLevel)
	if err != nil {
		return nil, fmt.Errorf("failed to convert responses to claude: %w", err)
	}
	claudeReq["model"] = info.UpstreamModel
	return claudeReq, nil
}

func (a *ResponsesToClaudeAdaptor) DoRequest(c *gin.Context, info *RelayInfo, requestBody io.Reader) (any, error) {
	url, err := a.GetRequestURL(info)
	if err != nil {
		return nil, err
	}
	httpReq, err := newUpstreamRequest(c, "POST", url, requestBody)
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
	defer resp.Body.Close()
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
	messageOutputIndex := -1
	nextOutputIndex := 0
	var model string
	var lastStreamErr error
	createdAt := int(time.Now().Unix())

	// Tool call tracking (ordered for deterministic output)
	toolCallIndexByID := make(map[string]int)
	toolCallNameByID := make(map[string]string)
	toolCallArgsByID := make(map[string]string)
	toolCallItemIDByID := make(map[string]string)
	toolCallOutputIndexByID := make(map[string]int)
	toolCallBlockToID := make(map[int]string)
	toolCallOrder := make([]string, 0)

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
		messageOutputIndex = nextOutputIndex
		nextOutputIndex++
		return sendEvent("response.output_item.added", map[string]any{
			"output_index": messageOutputIndex,
			"item": map[string]any{
				"type":    "message",
				"id":      outputItemID,
				"status":  "in_progress",
				"role":    "assistant",
				"content": []any{},
			},
		})
	}

	var eventType string
	dataStr := ""
	processEvent := func() bool {
		if dataStr == "" {
			eventType = ""
			return false
		}
		rawData := dataStr
		evType := eventType
		eventType = ""
		dataStr = ""

		var event map[string]any
		if err := json.Unmarshal([]byte(rawData), &event); err != nil {
			return false
		}
		if evType == "" {
			evType, _ = event["type"].(string)
		}

		switch evType {
		case "message_start":
			if msgRaw, ok := event["message"].(map[string]any); ok {
				if m, ok := msgRaw["model"].(string); ok && m != "" {
					model = m
					info.UpstreamModel = m
				}
				if usageRaw, ok := msgRaw["usage"].(map[string]any); ok {
					if pt, ok := usageRaw["input_tokens"].(float64); ok {
						info.InputTokens = int(pt)
					}
					if ct, ok := usageRaw["output_tokens"].(float64); ok {
						info.OutputTokens = int(ct)
					}
				}
			}
			sendResponseCreated()

		case "content_block_start":
			if !sendResponseCreated() {
				return true
			}
			blockIndex, _ := event["index"].(float64)
			contentBlock, _ := event["content_block"].(map[string]any)
			blockType, _ := contentBlock["type"].(string)

			switch blockType {
			case "text":
				if !sendOutputItemAdded() {
					return true
				}
			case "tool_use":
				toolID, _ := contentBlock["id"].(string)
				toolName, _ := contentBlock["name"].(string)
				if toolID != "" {
					itemID := fmt.Sprintf("fc_%s_%d", toolID, time.Now().UnixNano())
					toolCallItemIDByID[toolID] = itemID
					toolCallIndexByID[toolID] = int(blockIndex)
					toolCallBlockToID[int(blockIndex)] = toolID
					toolCallNameByID[toolID] = toolName
					toolCallOrder = append(toolCallOrder, toolID)
					toolCallOutputIndexByID[toolID] = nextOutputIndex
					nextOutputIndex++

					sendEvent("response.output_item.added", map[string]any{
						"output_index": toolCallOutputIndexByID[toolID],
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

		case "content_block_delta":
			delta, _ := event["delta"].(map[string]any)
			if delta == nil {
				return false
			}
			deltaType, _ := delta["type"].(string)

			switch deltaType {
			case "text_delta":
				text, _ := delta["text"].(string)
				if text != "" {
					if !sendOutputItemAdded() {
						return true
					}
					outputText.WriteString(text)
					usageText.WriteString(text)
					sendEvent("response.output_text.delta", map[string]any{
						"output_index":  messageOutputIndex,
						"content_index": 0,
						"item_id":       outputItemID,
						"delta":         text,
					})
				}
			case "thinking_delta":
				if !sendResponseCreated() {
					return true
				}
				thinking, _ := delta["thinking"].(string)
				if thinking != "" {
					usageText.WriteString(thinking)
					sendEvent("response.reasoning_summary_text.delta", map[string]any{
						"delta": thinking,
					})
				}
			case "input_json_delta":
				blockIndex, _ := event["index"].(float64)
				cid := toolCallBlockToID[int(blockIndex)]
				if cid != "" {
					partialJSON, _ := delta["partial_json"].(string)
					if partialJSON != "" {
						toolCallArgsByID[cid] += partialJSON
						sendEvent("response.function_call_arguments.delta", map[string]any{
							"output_index":  toolCallOutputIndexByID[cid],
							"content_index": 0,
							"item_id":       toolCallItemIDByID[cid],
							"delta":         partialJSON,
						})
					}
				}
			}

		case "message_delta":
			if usageRaw, ok := event["usage"].(map[string]any); ok {
				if pt, ok := usageRaw["input_tokens"].(float64); ok {
					info.InputTokens = int(pt)
				}
				if ct, ok := usageRaw["output_tokens"].(float64); ok {
					info.OutputTokens = int(ct)
				}
			}

		case "message_stop":
			return true

		case "error":
			if errObj, ok := event["error"].(map[string]any); ok {
				msg, _ := errObj["message"].(string)
				if msg == "" {
					msg = fmt.Sprintf("%v", errObj)
				}
				lastStreamErr = fmt.Errorf("upstream claude stream error: %s", msg)
			}
			return true
		}
		return false
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if processEvent() {
				break
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			chunk := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			if dataStr != "" {
				dataStr += "\n" + chunk
			} else {
				dataStr = chunk
			}
		}
	}
	_ = processEvent()
	if err := scanner.Err(); err != nil {
		return err
	}

	if lastStreamErr != nil {
		return lastStreamErr
	}

	// Send output_text.done for the text content
	if sentOutputItemAdded {
		sendEvent("response.output_text.done", map[string]any{
			"output_index":  messageOutputIndex,
			"content_index": 0,
			"item_id":       outputItemID,
			"text":          outputText.String(),
		})
	}

	// Close tool call items
	for _, callID := range toolCallOrder {
		itemID := toolCallItemIDByID[callID]
		name := toolCallNameByID[callID]
		args := toolCallArgsByID[callID]
		sendEvent("response.output_item.done", map[string]any{
			"output_index": toolCallOutputIndexByID[callID],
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

	// Send output_item.done for the text message if it was opened
	if sentOutputItemAdded {
		sendEvent("response.output_item.done", map[string]any{
			"output_index": messageOutputIndex,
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

	// Build the completed output in output_index order.
	var indexedItems []struct {
		index int
		item  map[string]any
	}
	if sentOutputItemAdded {
		indexedItems = append(indexedItems, struct {
			index int
			item  map[string]any
		}{
			index: messageOutputIndex,
			item: map[string]any{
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
	for _, callID := range toolCallOrder {
		indexedItems = append(indexedItems, struct {
			index int
			item  map[string]any
		}{
			index: toolCallOutputIndexByID[callID],
			item: map[string]any{
				"type":      "function_call",
				"id":        toolCallItemIDByID[callID],
				"call_id":   callID,
				"name":      toolCallNameByID[callID],
				"arguments": toolCallArgsByID[callID],
			},
		})
	}
	sort.SliceStable(indexedItems, func(i, j int) bool {
		return indexedItems[i].index < indexedItems[j].index
	})
	completedOutput := make([]any, 0, len(indexedItems))
	for _, entry := range indexedItems {
		completedOutput = append(completedOutput, entry.item)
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
			"output": completedOutput,
			"usage": map[string]any{
				"input_tokens":  info.InputTokens,
				"output_tokens": info.OutputTokens,
				"total_tokens":  totalTokens,
			},
		},
	})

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

			// function_call_output → tool_result (merge consecutive results into one user message)
			if itemType == "function_call_output" {
				callID, _ := item["call_id"].(string)
				var output string
				if s, ok := item["output"].(string); ok {
					output = s
				} else if item["output"] != nil {
					if b, err := json.Marshal(item["output"]); err == nil {
						output = string(b)
					}
				}
				toolResultBlock := map[string]any{
					"type":        "tool_result",
					"tool_use_id": callID,
					"content":     output,
				}
				merged := false
				if n := len(messages); n > 0 && messages[n-1]["role"] == "user" {
					if blocks, ok := messages[n-1]["content"].([]map[string]any); ok && len(blocks) > 0 {
						if bt, _ := blocks[0]["type"].(string); bt == "tool_result" {
							messages[n-1]["content"] = append(blocks, toolResultBlock)
							merged = true
						}
					}
				}
				if !merged {
					messages = append(messages, map[string]any{
						"role":    "user",
						"content": []map[string]any{toolResultBlock},
					})
				}
				continue
			}

			// function_call → assistant message with tool_use (merge consecutive calls into one assistant message)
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
				var inputObj any
				if err := json.Unmarshal([]byte(args), &inputObj); err != nil {
					inputObj = map[string]any{}
				}
				toolUseBlock := map[string]any{
					"type":  "tool_use",
					"id":    callID,
					"name":  name,
					"input": inputObj,
				}
				merged := false
				if n := len(messages); n > 0 && messages[n-1]["role"] == "assistant" {
					if blocks, ok := messages[n-1]["content"].([]map[string]any); ok && len(blocks) > 0 {
						if bt, _ := blocks[0]["type"].(string); bt == "tool_use" {
							messages[n-1]["content"] = append(blocks, toolUseBlock)
							merged = true
						}
					}
				}
				if !merged {
					messages = append(messages, map[string]any{
						"role":    "assistant",
						"content": []map[string]any{toolUseBlock},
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
			// Map Responses API roles to Claude roles
			if role == "system" || role == "developer" {
				sysText := extractTextFromContent(item["content"])
				if sysText != "" {
					if existing, _ := claudeReq["system"].(string); existing != "" {
						claudeReq["system"] = existing + "\n\n" + sysText
					} else {
						claudeReq["system"] = sysText
					}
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
									block := map[string]any{
										"type": "text",
										"text": t,
									}
									if cc, ok := m["cache_control"].(map[string]any); ok {
										block["cache_control"] = cc
									}
									parts = append(parts, block)
								}
							} else if textType == "input_image" || textType == "image_url" {
								if img := responsesImageToClaudeBlock(m); img != nil {
									parts = append(parts, img)
								}
							}
						}
					}
					if len(parts) > 0 {
						if len(parts) == 1 && parts[0]["type"] == "text" {
							content = parts[0]["text"]
						} else {
							content = parts
						}
					} else {
						content = ""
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
					params := tool["parameters"]
					// Also accept Chat-Completions-shaped nested function definitions.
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
					t := map[string]any{
						"type":         "function",
						"name":         name,
						"description":  desc,
						"input_schema": params,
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
					// OpenAI/Responses: {"type":"function","name":"..."} or
					// {"type":"function","function":{"name":"..."}}
					// Claude: {"type":"tool","name":"..."}
					name := ""
					if functionObj, ok := v["function"].(map[string]any); ok {
						name, _ = functionObj["name"].(string)
					}
					if name == "" {
						name, _ = v["name"].(string)
					}
					if name != "" {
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
			default:
				claudeReq["tool_choice"] = v
			}
		}
	}

	// max_output_tokens → max_tokens
	explicitMaxTokens := req.MaxOutputTokens != nil && *req.MaxOutputTokens > 0
	if explicitMaxTokens {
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
		thinking := reasoningToThinking(thinkingLevelUsed)
		if tt, _ := thinking["type"].(string); tt == "enabled" {
			maxTokens, _ := claudeReq["max_tokens"].(int)
			if budget, ok := thinking["budget_tokens"].(int); ok {
				if maxTokens <= budget {
					if !explicitMaxTokens {
						// Ensure Claude's max_tokens > budget_tokens requirement.
						claudeReq["max_tokens"] = budget + 1024
					} else {
						thinking["budget_tokens"] = maxTokens - 1024
					}
				}
				if b, _ := thinking["budget_tokens"].(int); b < 1024 {
					// max_tokens too small for extended thinking; disable it
					thinking = map[string]any{"type": "disabled"}
				}
			}
		}
		claudeReq["thinking"] = thinking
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
