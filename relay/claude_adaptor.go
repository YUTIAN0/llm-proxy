package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/proxy"
)

type ClaudeToOpenAIAdaptor struct{}

func (a *ClaudeToOpenAIAdaptor) GetRequestURL(info *RelayInfo) (string, error) {
	baseURL := info.BaseURL
	if strings.HasSuffix(baseURL, "/v1") {
		return fmt.Sprintf("%s/chat/completions", baseURL), nil
	}
	return fmt.Sprintf("%s/v1/chat/completions", baseURL), nil
}

func (a *ClaudeToOpenAIAdaptor) SetupRequestHeader(req *http.Header, info *RelayInfo) error {
	req.Set("Content-Type", "application/json")
	req.Set("Authorization", "Bearer "+info.APIKey)
	for k, v := range info.CustomHeaders {
		req.Set(k, v)
	}
	return nil
}

func (a *ClaudeToOpenAIAdaptor) ConvertRequest(c *gin.Context, info *RelayInfo, requestBody []byte) (any, error) {
	var claudeReq map[string]any
	if err := json.Unmarshal(requestBody, &claudeReq); err != nil {
		return nil, err
	}

	model := "unknown"
	if m, ok := claudeReq["model"].(string); ok {
		info.OriginModel = m
		model = channel.ResolveModelAlias(m)
		info.UpstreamModel = model
	}

	messages := make([]dto.OpenAIMessage, 0)

	// Handle system prompt (string or array)
	if system, ok := claudeReq["system"]; ok {
		messages = a.convertSystemMessage(system)
	}

	// Convert messages
	if msgList, ok := claudeReq["messages"].([]any); ok {
		for _, m := range msgList {
			if msgMap, ok := m.(map[string]any); ok {
				converted := a.convertClaudeMessage(msgMap)
				messages = append(messages, converted...)
			}
		}
	}

	maxTokens := 4096
	if mt, ok := claudeReq["max_tokens"].(float64); ok {
		maxTokens = int(mt)
	}

	result := &dto.OpenAIChatRequest{
		Model:    model,
		Messages: messages,
	}

	// Handle max_tokens vs max_completion_tokens for o-series
	if isOpenAiOSeries(model) {
		result.MaxCompletionTokens = &maxTokens
	} else {
		result.MaxTokens = &maxTokens
	}

	if s, ok := claudeReq["stream"].(bool); ok && s {
		info.IsStream = true
		stream := true
		result.Stream = &stream
		// Ask OpenAI-compatible upstreams to include usage in the final SSE chunk
		// so converted Claude message_delta events can carry accurate usage.
		result.StreamOptions = &dto.StreamOptions{IncludeUsage: true}
	}

	if tools, ok := claudeReq["tools"].([]any); ok {
		result.Tools = a.convertTools(tools)
	}

	// Handle tool_choice
	if toolChoice, ok := claudeReq["tool_choice"]; ok {
		result.ToolChoice = a.convertToolChoice(toolChoice)
	}

	if temp, ok := claudeReq["temperature"].(float64); ok {
		result.Temperature = &temp
	}

	if topP, ok := claudeReq["top_p"].(float64); ok {
		result.TopP = &topP
	}

	if topK, ok := claudeReq["top_k"].(float64); ok {
		k := int(topK)
		result.TopK = &k
	}

	// Handle stop_sequences
	if stopSeq, ok := claudeReq["stop_sequences"].([]any); ok {
		if len(stopSeq) == 1 {
			if s, ok := stopSeq[0].(string); ok {
				result.Stop = s
			}
		} else {
			result.Stop = stopSeq
		}
	}

	// Preserve Claude metadata.user_id as OpenAI's user identifier.
	if metadata, ok := claudeReq["metadata"].(map[string]any); ok {
		if userID, ok := metadata["user_id"].(string); ok && userID != "" {
			result.User = userID
		}
	}

	// Handle thinking/reasoning parameters. Claude 4.7+ may send effort at
	// the top level as output_config.effort rather than inside thinking.
	if outputConfig, ok := claudeReq["output_config"].(map[string]any); ok {
		if effort := a.resolveReasoningEffort(map[string]any{"output_config": outputConfig}, model); effort != "" {
			result.ReasoningEffort = effort
		}
		if format, ok := outputConfig["format"].(map[string]any); ok {
			result.ResponseFormat = claudeFormatToOpenAIResponseFormat(format)
		}
	}
	if result.ReasoningEffort == "" {
		if thinking, ok := claudeReq["thinking"].(map[string]any); ok {
			if effort := a.resolveReasoningEffort(thinking, model); effort != "" {
				result.ReasoningEffort = effort
			}
		} else if info.ThinkingLevel != "" {
			result.ReasoningEffort = info.ThinkingLevel
		}
	}

	return result, nil
}

// isOpenAiOSeries checks if model is OpenAI o-series (o1, o3, o4-mini, etc.)
func isOpenAiOSeries(model string) bool {
	if len(model) > 1 && model[0] == 'o' {
		if b := model[1]; b >= '0' && b <= '9' {
			return true
		}
	}
	return false
}

// convertSystemMessage converts Claude system to OpenAI format
func (a *ClaudeToOpenAIAdaptor) convertSystemMessage(system any) []dto.OpenAIMessage {
	messages := make([]dto.OpenAIMessage, 0)

	switch s := system.(type) {
	case string:
		if s != "" {
			messages = append(messages, dto.OpenAIMessage{Role: "system", Content: s})
		}
	case []any:
		// Multiple system messages - combine into one, preserving cache_control.
		var texts []string
		var cacheControl *dto.CacheControl
		for _, item := range s {
			if itemMap, ok := item.(map[string]any); ok {
				if text, ok := itemMap["text"].(string); ok && text != "" {
					texts = append(texts, text)
				}
				if cacheControl == nil {
					cacheControl = parseCacheControl(itemMap["cache_control"])
				}
			}
		}
		if len(texts) > 0 {
			combined := strings.Join(texts, "\n")
			messages = append(messages, dto.OpenAIMessage{Role: "system", Content: combined, CacheControl: cacheControl})
		}
	}

	return messages
}

// convertClaudeMessage converts a Claude message to OpenAI format
func (a *ClaudeToOpenAIAdaptor) convertClaudeMessage(msgMap map[string]any) []dto.OpenAIMessage {
	messages := make([]dto.OpenAIMessage, 0)

	role, _ := msgMap["role"].(string)
	if role == "" {
		role = "user"
	}

	content := msgMap["content"]

	// Handle string content
	if contentStr, ok := content.(string); ok {
		messages = append(messages, dto.OpenAIMessage{
			Role:    role,
			Content: contentStr,
		})
		return messages
	}

	// Handle array content
	contentArray, ok := content.([]any)
	if !ok {
		return messages
	}

	// Handle regular content (text, images, tool_use) and tool_result blocks.
	var textParts []string
	var mediaContents []dto.MediaContent
	var toolCalls []dto.ToolCall
	var toolResults []dto.OpenAIMessage
	var messageCacheControl *dto.CacheControl

	for _, item := range contentArray {
		if itemMap, ok := item.(map[string]any); ok {
			itemType, _ := itemMap["type"].(string)

			switch itemType {
			case "tool_result":
				toolUseID, _ := itemMap["tool_use_id"].(string)
				toolContent := itemMap["content"]

				contentStr := ""
				switch c := toolContent.(type) {
				case string:
					contentStr = c
				case []any:
					var texts []string
					for _, p := range c {
						if pMap, ok := p.(map[string]any); ok {
							if text, ok := pMap["text"].(string); ok {
								texts = append(texts, text)
							}
						}
					}
					contentStr = strings.Join(texts, "\n")
				}

				toolResults = append(toolResults, dto.OpenAIMessage{
					Role:       "tool",
					Content:    contentStr,
					ToolCallID: toolUseID,
				})

			case "text":
				if text, ok := itemMap["text"].(string); ok && text != "" {
					textParts = append(textParts, text)
					cc := parseCacheControl(itemMap["cache_control"])
					if cc != nil && messageCacheControl == nil {
						messageCacheControl = cc
					}
					mediaContents = append(mediaContents, dto.MediaContent{
						Type:         "text",
						Text:         text,
						CacheControl: cc,
					})
				}

			case "image":
				cc := parseCacheControl(itemMap["cache_control"])
				if cc != nil && messageCacheControl == nil {
					messageCacheControl = cc
				}
				if source, ok := itemMap["source"].(map[string]any); ok {
					switch source["type"] {
					case "url":
						if u, _ := source["url"].(string); u != "" {
							mediaContents = append(mediaContents, dto.MediaContent{
								Type: "image_url",
								ImageURL: &dto.ImageURL{
									URL: u,
								},
								CacheControl: cc,
							})
						}
					default:
						mediaType, _ := source["media_type"].(string)
						data, _ := source["data"].(string)
						if mediaType != "" && data != "" {
							imageURL := fmt.Sprintf("data:%s;base64,%s", mediaType, data)
							mediaContents = append(mediaContents, dto.MediaContent{
								Type: "image_url",
								ImageURL: &dto.ImageURL{
									URL: imageURL,
								},
								CacheControl: cc,
							})
						}
					}
				}

			case "tool_use":
				toolID, _ := itemMap["id"].(string)
				toolName, _ := itemMap["name"].(string)
				toolInput := itemMap["input"]

				inputJSON := "{}"
				if toolInput != nil {
					if b, err := json.Marshal(toolInput); err == nil {
						inputJSON = string(b)
					}
				}

				toolCalls = append(toolCalls, dto.ToolCall{
					ID:   toolID,
					Type: "function",
					Function: dto.FunctionResponse{
						Name:      toolName,
						Arguments: inputJSON,
					},
				})
			}
		}
	}

	// Emit every tool_result as its own OpenAI tool message. Any accompanying
	// text/content is preserved as a separate message of the original role.
	if len(toolResults) > 0 {
		messages = append(messages, toolResults...)
		if len(mediaContents) > 0 {
			messages = append(messages, dto.OpenAIMessage{Role: role, Content: mediaContents})
		} else if len(textParts) > 0 {
			messages = append(messages, dto.OpenAIMessage{Role: role, Content: strings.Join(textParts, "\n")})
		}
		return messages
	}

	// Build the message
	msg := dto.OpenAIMessage{Role: role, CacheControl: messageCacheControl}

	if len(toolCalls) > 0 {
		msg.ToolCalls = toolCalls
		if len(textParts) > 0 {
			msg.Content = strings.Join(textParts, "\n")
		} else {
			msg.Content = ""
		}
	} else if messageCacheControl != nil && len(mediaContents) > 0 {
		msg.Content = mediaContents
	} else if len(mediaContents) > 0 {
		msg.Content = mediaContents
	} else if len(textParts) > 0 {
		msg.Content = strings.Join(textParts, "\n")
	}

	if msg.Content != nil || len(msg.ToolCalls) > 0 {
		messages = append(messages, msg)
	}

	return messages
}

func parseCacheControl(v any) *dto.CacheControl {
	ccMap, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	cc := &dto.CacheControl{Type: "ephemeral"}
	if t, ok := ccMap["type"].(string); ok && t != "" {
		cc.Type = t
	}
	return cc
}

// claudeFormatToOpenAIResponseFormat maps Claude output_config.format to the
// OpenAI response_format object.
func claudeFormatToOpenAIResponseFormat(format map[string]any) any {
	t, _ := format["type"].(string)
	switch t {
	case "json_object", "json":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		schema := format["schema"]
		if schema == nil {
			schema = map[string]any{"type": "object"}
		}
		js := map[string]any{
			"name":   "response",
			"schema": schema,
		}
		if name, ok := format["name"].(string); ok && name != "" {
			js["name"] = name
		}
		if strict, ok := format["strict"].(bool); ok {
			js["strict"] = strict
		}
		return map[string]any{"type": "json_schema", "json_schema": js}
	default:
		return nil
	}
}

// convertToolChoice converts Claude tool_choice to OpenAI format
func (a *ClaudeToOpenAIAdaptor) convertToolChoice(toolChoice any) any {
	switch tc := toolChoice.(type) {
	case string:
		switch tc {
		case "auto":
			return "auto"
		case "any":
			return "required"
		case "none":
			return "none"
		default:
			return tc
		}
	case map[string]any:
		// Claude format: {"type": "tool", "name": "tool_name"}
		if tcType, ok := tc["type"].(string); ok {
			if tcType == "tool" {
				if name, ok := tc["name"].(string); ok {
					return map[string]any{
						"type": "function",
						"function": map[string]any{
							"name": name,
						},
					}
				}
			}
		}
		return tc
	default:
		return toolChoice
	}
}

// resolveReasoningEffort maps Claude thinking to OpenAI reasoning_effort
// Note: Only use universally supported values: none, low, medium, high
// (xhigh is not supported by vLLM and other OpenAI-compatible servers)
func (a *ClaudeToOpenAIAdaptor) resolveReasoningEffort(thinking map[string]any, model string) string {
	// Check for output_config.effort first (Claude 4.7)
	if outputConfig, ok := thinking["output_config"].(map[string]any); ok {
		if effort, ok := outputConfig["effort"].(string); ok {
			switch effort {
			case "low", "medium", "high":
				return effort
			case "max":
				return "high"
			}
		}
	}

	// Map thinking.type to reasoning_effort
	thinkingType, _ := thinking["type"].(string)
	switch thinkingType {
	case "adaptive":
		return "high"
	case "enabled":
		budgetTokens := 0
		if bt, ok := thinking["budget_tokens"].(float64); ok {
			budgetTokens = int(bt)
		}
		switch {
		case budgetTokens < 4000:
			return "low"
		case budgetTokens < 16000:
			return "medium"
		default:
			return "high"
		}
	}

	return ""
}

func (a *ClaudeToOpenAIAdaptor) convertTools(claudeTools []any) []dto.OpenAITool {
	tools := make([]dto.OpenAITool, 0)
	for _, t := range claudeTools {
		if toolMap, ok := t.(map[string]any); ok {
			// Skip BatchTool type
			if toolType, ok := toolMap["type"].(string); ok && toolType == "BatchTool" {
				continue
			}

			// Check if already in OpenAI format (has "function" field)
			if fn, ok := toolMap["function"].(map[string]any); ok {
				tool := dto.OpenAITool{Type: "function"}
				tool.Function = &dto.FunctionRequest{}
				if name, ok := fn["name"].(string); ok {
					tool.Function.Name = name
				}
				if desc, ok := fn["description"].(string); ok {
					tool.Function.Description = desc
				}
				if params, ok := fn["parameters"].(map[string]any); ok {
					tool.Function.Parameters = params
				}
				if strict, ok := fn["strict"].(bool); ok {
					tool.Function.Strict = &strict
				}
				// Preserve cache_control
				if cc, ok := toolMap["cache_control"].(map[string]any); ok {
					tool.CacheControl = &dto.CacheControl{Type: "ephemeral"}
					if ccType, ok := cc["type"].(string); ok {
						tool.CacheControl.Type = ccType
					}
				}
				tools = append(tools, tool)
				continue
			}

			// Native Claude format: {"name": "...", "description": "...", "input_schema": {...}}
			if name, ok := toolMap["name"].(string); ok {
				tool := dto.OpenAITool{Type: "function"}
				tool.Function = &dto.FunctionRequest{Name: name}
				if desc, ok := toolMap["description"].(string); ok {
					tool.Function.Description = desc
				}
				if schema, ok := toolMap["input_schema"].(map[string]any); ok {
					tool.Function.Parameters = schema
				}
				if strict, ok := toolMap["strict"].(bool); ok {
					tool.Function.Strict = &strict
				}
				// Preserve cache_control
				if cc, ok := toolMap["cache_control"].(map[string]any); ok {
					tool.CacheControl = &dto.CacheControl{Type: "ephemeral"}
					if ccType, ok := cc["type"].(string); ok {
						tool.CacheControl.Type = ccType
					}
				}
				tools = append(tools, tool)
			}
		}
	}
	return tools
}

func (a *ClaudeToOpenAIAdaptor) DoRequest(c *gin.Context, info *RelayInfo, requestBody io.Reader) (any, error) {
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

func (a *ClaudeToOpenAIAdaptor) DoResponse(c *gin.Context, resp *http.Response, info *RelayInfo) (any, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var openaiResp map[string]any
	if json.Unmarshal(body, &openaiResp) == nil {
		if usage, ok := openaiResp["usage"].(map[string]any); ok {
			applyOpenAIUsage(&info.TokenUsage, usage)
		}
	}
	claudeResp := a.convertOpenAIToClaude(body, info.OriginModel)
	return claudeResp, nil
}

func (a *ClaudeToOpenAIAdaptor) convertOpenAIToClaude(openaiBody []byte, model string) map[string]any {
	var openaiResp map[string]any
	if err := json.Unmarshal(openaiBody, &openaiResp); err != nil {
		return map[string]any{
			"id":          "error",
			"content":     []any{},
			"model":       model,
			"stop_reason": "error",
			"type":        "message",
			"usage":       map[string]any{"input_tokens": 0, "output_tokens": 0},
		}
	}

	usage := map[string]any{"input_tokens": 0, "output_tokens": 0}
	if u, ok := openaiResp["usage"].(map[string]any); ok {
		var tmp TokenUsage
		applyOpenAIUsage(&tmp, u)
		usage = claudeUsageMap(&tmp)
	}

	choices, ok := openaiResp["choices"].([]any)
	if !ok || len(choices) == 0 {
		return map[string]any{
			"id":            openaiResp["id"],
			"type":          "message",
			"role":          "assistant",
			"content":       []map[string]any{{"type": "text", "text": ""}},
			"model":         model,
			"stop_reason":   "end_turn",
			"stop_sequence": nil,
			"usage":         usage,
		}
	}

	choice, ok := choices[0].(map[string]any)
	if !ok {
		return map[string]any{
			"id":            openaiResp["id"],
			"type":          "message",
			"role":          "assistant",
			"content":       []map[string]any{{"type": "text", "text": ""}},
			"model":         model,
			"stop_reason":   "end_turn",
			"stop_sequence": nil,
			"usage":         usage,
		}
	}
	msg, _ := choice["message"].(map[string]any)

	text := ""
	if c, ok := msg["content"].(string); ok {
		text = c
	}

	content := make([]map[string]any, 0)

	if r, ok := msg["reasoning"].(string); ok && r != "" {
		content = append(content, map[string]any{
			"type":          "thinking",
			"thinking":      r,
			"cache_control": map[string]string{"type": "ephemeral"},
		})
	} else if r, ok := msg["reasoning_content"].(string); ok && r != "" {
		content = append(content, map[string]any{
			"type":     "thinking",
			"thinking": r,
		})
	}

	if toolCalls, ok := msg["tool_calls"].([]any); ok && len(toolCalls) > 0 {
		for _, tc := range toolCalls {
			if tcMap, ok := tc.(map[string]any); ok {
				toolUse := map[string]any{"type": "tool_use", "input": map[string]any{}}
				if id, ok := tcMap["id"].(string); ok {
					toolUse["id"] = id
				}
				if fn, ok := tcMap["function"].(map[string]any); ok {
					if name, ok := fn["name"].(string); ok {
						toolUse["name"] = name
					}
					if arguments, ok := fn["arguments"].(string); ok && arguments != "" {
						// Parse JSON string to an object for Claude's input field
						var parsedInput any
						if err := json.Unmarshal([]byte(arguments), &parsedInput); err == nil {
							if m, ok := parsedInput.(map[string]any); ok {
								toolUse["input"] = m
							}
						}
					}
				}
				content = append(content, toolUse)
			}
		}
	}

	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}

	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": ""})
	}

	return map[string]any{
		"id":            openaiResp["id"],
		"type":          "message",
		"role":          "assistant",
		"content":       content,
		"model":         model,
		"stop_reason":   mapStopReason(openaiResp),
		"stop_sequence": nil,
		"usage":         usage,
	}
}

func (a *ClaudeToOpenAIAdaptor) convertErrorToClaude(errResp map[string]any) map[string]any {
	errType := "api_error"
	errMsg := "unknown error"

	if e, ok := errResp["error"].(map[string]any); ok {
		if t, ok := e["type"].(string); ok {
			errType = t
		}
		if m, ok := e["message"].(string); ok {
			errMsg = m
		}
	}

	return map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": errMsg,
		},
	}
}

func (a *ClaudeToOpenAIAdaptor) GetModelList() []string {
	return []string{}
}

func (a *ClaudeToOpenAIAdaptor) GetChannelName() string {
	return "claude"
}
