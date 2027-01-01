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
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/proxy"
)

// ResponsesAdaptor handles requests from clients speaking the OpenAI Responses API,
// converting them to Chat Completions format for upstream, and converting responses back.
type ResponsesAdaptor struct{}

func (a *ResponsesAdaptor) GetRequestURL(info *RelayInfo) (string, error) {
	baseURL := info.BaseURL
	if strings.HasSuffix(baseURL, "/v1") {
		return fmt.Sprintf("%s/chat/completions", baseURL), nil
	}
	return fmt.Sprintf("%s/v1/chat/completions", baseURL), nil
}

func (a *ResponsesAdaptor) SetupRequestHeader(req *http.Header, info *RelayInfo) error {
	req.Set("Content-Type", "application/json")
	req.Set("Authorization", "Bearer "+info.APIKey)
	for k, v := range info.CustomHeaders {
		req.Set(k, v)
	}
	return nil
}

func (a *ResponsesAdaptor) ConvertRequest(c *gin.Context, info *RelayInfo, requestBody []byte) (any, error) {
	// Parse client's Responses-format request
	var responsesReq dto.OpenAIResponsesRequest
	if err := json.Unmarshal(requestBody, &responsesReq); err != nil {
		return nil, fmt.Errorf("failed to parse responses request: %w", err)
	}

	setOriginModel(info, responsesReq.Model)
	info.UpstreamModel = resolveUpstreamModel(info, responsesReq.Model)
	if responsesReq.Stream != nil && *responsesReq.Stream {
		info.IsStream = true
	}

	// Convert Responses → Chat Completions
	chatReq, err := ResponsesRequestToChatRequest(&responsesReq, info.ThinkingLevel)
	if err != nil {
		return nil, fmt.Errorf("failed to convert responses to chat: %w", err)
	}
	chatReq.Model = info.UpstreamModel

	return chatReq, nil
}

func (a *ResponsesAdaptor) DoRequest(c *gin.Context, info *RelayInfo, requestBody io.Reader) (any, error) {
	url, err := a.GetRequestURL(info)
	if err != nil {
		return nil, err
	}
	httpReq, err := newUpstreamRequest(c, info, "POST", url, requestBody)
	if err != nil {
		return nil, err
	}
	_ = a.SetupRequestHeader(&httpReq.Header, info)
	finalizeUpstreamHeaders(httpReq, info)

	client := proxy.GetClientWithTimeout(getRequestTimeout())
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (a *ResponsesAdaptor) DoResponse(c *gin.Context, resp *http.Response, info *RelayInfo) (any, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if info.IsStream {
		return string(body), nil
	}

	// Parse upstream Chat Completions response
	var chatResp map[string]any
	if err := json.Unmarshal(body, &chatResp); err != nil {
		var raw any
		if json.Unmarshal(body, &raw) == nil {
			return raw, nil
		}
		return nil, fmt.Errorf("failed to parse upstream response: %w", err)
	}

	// Check for upstream error
	if errObj, ok := chatResp["error"]; ok {
		errMsg := fmt.Sprintf("%v", errObj)
		return map[string]any{"error": map[string]any{"message": errMsg, "type": "upstream_error"}}, nil
	}

	// Convert Chat Completions response → Responses format
	responsesResp, err := ChatResponseToResponsesResponse(chatResp, info.OriginModel)
	if err != nil {
		return nil, fmt.Errorf("failed to convert chat to responses: %w", err)
	}

	// Extract usage for stats
	applyResponsesUsage(&info.TokenUsage, responsesResp.Usage)

	return responsesResp, nil
}

// streamChatToResponses reads upstream Chat Completions SSE events and writes
// OpenAI Responses API SSE events back to the client.
func (a *ResponsesAdaptor) streamChatToResponses(c *gin.Context, httpResp *http.Response, info *RelayInfo) error {
	defer httpResp.Body.Close()

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")

	responseID := fmt.Sprintf("resp_%d", time.Now().UnixNano())
	outputItemID := fmt.Sprintf("msg_%d", time.Now().UnixNano())
	scanner := bufio.NewScanner(httpResp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 256*1024)

	var outputText strings.Builder
	var reasoningText strings.Builder
	var usageText strings.Builder
	var streamFinishReason string
	sentCreated := false
	sentOutputItemAdded := false
	messageOutputIndex := -1
	nextOutputIndex := 0
	var model string
	createdAt := int(time.Now().Unix())

	// Tool call tracking (ordered for deterministic output)
	toolCallIndexByID := make(map[string]int)
	toolCallNameByID := make(map[string]string)
	toolCallArgsByID := make(map[string]*strings.Builder)
	toolCallArgsSentLen := make(map[string]int)
	toolCallItemIDByID := make(map[string]string)
	toolCallOutputIndexByID := make(map[string]int)
	toolCallOrder := make([]string, 0)
	toolCallAdded := make(map[string]bool)
	toolCallArgs := func(callID string) string {
		if b := toolCallArgsByID[callID]; b != nil {
			return b.String()
		}
		return ""
	}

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

	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}

		var chunk map[string]any
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}

		// Extract model from chunk
		if m, ok := chunk["model"].(string); ok && m != "" {
			model = m
			info.UpstreamModel = m
		}

		// Upstream stream error event: terminate with Responses-compatible events.
		if errObj, ok := chunk["error"]; ok && errObj != nil {
			sendEvent("error", map[string]any{
				"error": errObj,
			})
			sendEvent("response.failed", map[string]any{
				"response": map[string]any{
					"id":     responseID,
					"object": "response",
					"status": "failed",
					"model":  info.OriginModel,
					"error":  errObj,
					"output": []any{},
				},
			})
			return nil
		}

		// Extract usage from chunk if available (including usage-only chunks)
		if usageRaw, ok := chunk["usage"].(map[string]any); ok {
			applyOpenAIUsage(&info.TokenUsage, usageRaw)
		}

		// Process choices
		choices, ok := chunk["choices"].([]any)
		if !ok || len(choices) == 0 {
			continue
		}
		choice, ok := choices[0].(map[string]any)
		if !ok {
			continue
		}

		delta, _ := choice["delta"].(map[string]any)
		finishReason, _ := choice["finish_reason"].(string)

		if delta != nil {
			// Content delta
			if content, ok := delta["content"].(string); ok && content != "" {
				if !sendOutputItemAdded() {
					return nil
				}
				outputText.WriteString(content)
				usageText.WriteString(content)
				sendEvent("response.output_text.delta", map[string]any{
					"output_index":  messageOutputIndex,
					"content_index": 0,
					"item_id":       outputItemID,
					"delta":         content,
				})
			}

			// Reasoning content delta
			if rc, ok := delta["reasoning_content"].(string); ok && rc != "" {
				if !sendResponseCreated() {
					return nil
				}
				reasoningText.WriteString(rc)
				usageText.WriteString(rc)
				sendEvent("response.reasoning_summary_text.delta", map[string]any{
					"delta": rc,
				})
			}

			// Tool calls delta
			if toolCallsRaw, ok := delta["tool_calls"].([]any); ok {
				for _, tc := range toolCallsRaw {
					tcMap, ok := tc.(map[string]any)
					if !ok {
						continue
					}
					callID, _ := tcMap["id"].(string)
					idx, _ := tcMap["index"].(float64)
					fn, _ := tcMap["function"].(map[string]any)

					if callID == "" {
						// Try to find by index
						for cid, storedIdx := range toolCallIndexByID {
							if storedIdx == int(idx) {
								callID = cid
								break
							}
						}
					}

					if callID != "" {
						if _, exists := toolCallIndexByID[callID]; !exists {
							toolCallIndexByID[callID] = int(idx)
							toolCallOrder = append(toolCallOrder, callID)
							itemID := fmt.Sprintf("fc_%s_%d", callID, time.Now().UnixNano())
							toolCallItemIDByID[callID] = itemID
							toolCallOutputIndexByID[callID] = nextOutputIndex
							nextOutputIndex++
						}
					}

					var appendedArgs string
					if fn != nil {
						if name, ok := fn["name"].(string); ok && name != "" && callID != "" {
							toolCallNameByID[callID] = name
						}
						if args, ok := fn["arguments"].(string); ok && args != "" && callID != "" {
							b := toolCallArgsByID[callID]
							if b == nil {
								b = &strings.Builder{}
								toolCallArgsByID[callID] = b
							}
							b.WriteString(args)
							appendedArgs = args
						}
					}

					if callID != "" {
						if !sendResponseCreated() {
							return nil
						}
						itemID := toolCallItemIDByID[callID]
						name := toolCallNameByID[callID]
						outputIndex := toolCallOutputIndexByID[callID]
						// Send output_item.added for each new tool call
						if name != "" && !toolCallAdded[callID] {
							toolCallAdded[callID] = true
							sendEvent("response.output_item.added", map[string]any{
								"output_index": outputIndex,
								"item": map[string]any{
									"type":      "function_call",
									"id":        itemID,
									"call_id":   callID,
									"name":      name,
									"arguments": "",
									"status":    "in_progress",
								},
							})
						}
						if toolCallAdded[callID] {
							b := toolCallArgsByID[callID]
							total := 0
							if b != nil {
								total = b.Len()
							}
							sentLen := toolCallArgsSentLen[callID]
							if total > sentLen {
								var deltaArgs string
								if appendedArgs != "" && sentLen == total-len(appendedArgs) {
									deltaArgs = appendedArgs
								} else if b != nil {
									deltaArgs = b.String()[sentLen:]
								}
								toolCallArgsSentLen[callID] = total
								sendEvent("response.function_call_arguments.delta", map[string]any{
									"output_index":  outputIndex,
									"content_index": 0,
									"item_id":       itemID,
									"delta":         deltaArgs,
								})
							}
						}
					}
				}
			}
		}

		// Handle finish_reason
		if finishReason != "" {
			if finishReason == "length" {
				// Remember truncation so response.completed can report status=incomplete.
				streamFinishReason = finishReason
			}
		}
	}
	if err := scanner.Err(); err != nil {
		sendEvent("response.failed", map[string]any{
			"response": map[string]any{
				"id":     responseID,
				"object": "response",
				"status": "failed",
				"model":  info.OriginModel,
				"error":  map[string]any{"message": err.Error(), "type": "stream_error"},
				"output": []any{},
			},
		})
		return err
	}

	// Send reasoning summary completion before final output events.
	if reasoningText.Len() > 0 {
		sendEvent("response.reasoning_summary_text.done", map[string]any{
			"text": reasoningText.String(),
		})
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
		args := toolCallArgs(callID)
		sendEvent("response.function_call_arguments.done", map[string]any{
			"output_index": toolCallOutputIndexByID[callID],
			"item_id":      itemID,
			"arguments":    args,
		})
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
	if info.InputTokens == 0 {
		if n := info.EnsurePreCountTokens(); n > 0 {
			info.InputTokens = n
		}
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
				"arguments": toolCallArgs(callID),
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

	// Send response.completed (or incomplete when upstream hit max tokens)
	responseObj := map[string]any{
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
		"usage":  responsesUsageMap(&info.TokenUsage),
	}
	eventType := "response.completed"
	if streamFinishReason == "length" {
		responseObj["status"] = "incomplete"
		responseObj["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
		eventType = "response.incomplete"
	}
	sendEvent(eventType, map[string]any{"response": responseObj})

	// Final [DONE]
	fmt.Fprintf(c.Writer, "data: [DONE]\n\n")
	c.Writer.Flush()

	return nil
}

func (a *ResponsesAdaptor) GetModelList() []string {
	return []string{}
}

func (a *ResponsesAdaptor) GetChannelName() string {
	return "openai-responses"
}

// ResponsesPassthroughAdaptor forwards Responses API requests directly to upstream
// without any protocol conversion. Used when upstream supports Responses natively.
type ResponsesPassthroughAdaptor struct{}

func (a *ResponsesPassthroughAdaptor) GetRequestURL(info *RelayInfo) (string, error) {
	baseURL := info.BaseURL
	if strings.HasSuffix(baseURL, "/v1") {
		return fmt.Sprintf("%s/responses", baseURL), nil
	}
	return fmt.Sprintf("%s/v1/responses", baseURL), nil
}

func (a *ResponsesPassthroughAdaptor) SetupRequestHeader(req *http.Header, info *RelayInfo) error {
	req.Set("Content-Type", "application/json")
	req.Set("Authorization", "Bearer "+info.APIKey)
	for k, v := range info.CustomHeaders {
		req.Set(k, v)
	}
	return nil
}

func (a *ResponsesPassthroughAdaptor) ConvertRequest(c *gin.Context, info *RelayInfo, requestBody []byte) (any, error) {
	// Parse Responses request as a generic map to preserve unknown fields,
	// only replacing model with alias-resolved value.
	var req map[string]any
	if err := json.Unmarshal(requestBody, &req); err != nil {
		return nil, fmt.Errorf("failed to parse responses request: %w", err)
	}
	model, _ := req["model"].(string)
	if model == "" {
		return nil, fmt.Errorf("model is required")
	}
	setOriginModel(info, model)
	info.UpstreamModel = resolveUpstreamModel(info, model)
	req["model"] = info.UpstreamModel
	if s, ok := req["stream"].(bool); ok && s {
		info.IsStream = true
	}
	return req, nil
}

func (a *ResponsesPassthroughAdaptor) DoRequest(c *gin.Context, info *RelayInfo, requestBody io.Reader) (any, error) {
	url, err := a.GetRequestURL(info)
	if err != nil {
		return nil, err
	}
	httpReq, err := newUpstreamRequest(c, info, "POST", url, requestBody)
	if err != nil {
		return nil, err
	}
	_ = a.SetupRequestHeader(&httpReq.Header, info)
	finalizeUpstreamHeaders(httpReq, info)
	client := proxy.GetClientWithTimeout(getRequestTimeout())
	return client.Do(httpReq)
}

func (a *ResponsesPassthroughAdaptor) DoResponse(c *gin.Context, resp *http.Response, info *RelayInfo) (any, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if info.IsStream {
		return string(body), nil
	}

	// Passthrough: parse and return the Responses response as-is
	var result any
	if json.Unmarshal(body, &result) != nil {
		return string(body), nil
	}
	return result, nil
}

func (a *ResponsesPassthroughAdaptor) GetModelList() []string {
	return []string{}
}

func (a *ResponsesPassthroughAdaptor) GetChannelName() string {
	return "openai-responses-passthrough"
}

// streamPassthrough forwards upstream Responses SSE events directly to the client.
func (a *ResponsesPassthroughAdaptor) streamPassthrough(c *gin.Context, httpResp *http.Response, info *RelayInfo) error {
	defer httpResp.Body.Close()

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")

	scanner := bufio.NewScanner(httpResp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 256*1024)

	for scanner.Scan() {
		line := scanner.Text()
		if _, err := fmt.Fprintf(c.Writer, "%s\n", line); err != nil {
			return err
		}
		if line == "" {
			c.Writer.Flush()
		}

		// Extract usage from response.completed events
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data != "[DONE]" {
				var event dto.ResponsesStreamEvent
				if json.Unmarshal([]byte(data), &event) == nil {
					if (event.Type == "response.completed" || event.Type == "response.incomplete") && event.Response != nil {
						applyResponsesUsage(&info.TokenUsage, event.Response.Usage)
					}
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	c.Writer.Flush()
	return nil
}
