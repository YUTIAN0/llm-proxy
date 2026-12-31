package relay

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/proxy"
)

type GeminiToOpenAIAdaptor struct{}

func (a *GeminiToOpenAIAdaptor) GetRequestURL(info *RelayInfo) (string, error) {
	baseURL := info.BaseURL
	if strings.HasSuffix(baseURL, "/v1") {
		return fmt.Sprintf("%s/chat/completions", baseURL), nil
	}
	return fmt.Sprintf("%s/v1/chat/completions", baseURL), nil
}

func (a *GeminiToOpenAIAdaptor) SetupRequestHeader(req *http.Header, info *RelayInfo) error {
	req.Set("Content-Type", "application/json")
	req.Set("Authorization", "Bearer "+info.APIKey)
	for k, v := range info.CustomHeaders {
		req.Set(k, v)
	}
	return nil
}

func (a *GeminiToOpenAIAdaptor) ConvertRequest(c *gin.Context, info *RelayInfo, requestBody []byte) (any, error) {
	var geminiReq map[string]any
	if err := json.Unmarshal(requestBody, &geminiReq); err != nil {
		return nil, err
	}

	model := info.OriginModel
	if model == "" {
		model = "unknown"
	}
	upstreamModel := channel.ResolveModelAlias(model)
	info.UpstreamModel = upstreamModel

	// Convert Gemini contents to OpenAI messages
	messages := make([]dto.OpenAIMessage, 0)

	// System instructions
	if sysInstr, ok := geminiReq["systemInstruction"].(map[string]any); ok {
		if parts, ok := sysInstr["parts"].([]any); ok {
			var texts []string
			for _, p := range parts {
				if partMap, ok := p.(map[string]any); ok {
					if text, ok := partMap["text"].(string); ok && text != "" {
						texts = append(texts, text)
					}
				}
			}
			if len(texts) > 0 {
				messages = append(messages, dto.OpenAIMessage{
					Role:    "system",
					Content: strings.Join(texts, "\n"),
				})
			}
		}
	}

	// Contents → messages
	pendingCallIDs := make(map[string][]string)
	callCounter := 0
	if contents, ok := geminiReq["contents"].([]any); ok {
		for _, c := range contents {
			contentMap, ok := c.(map[string]any)
			if !ok {
				continue
			}

			role := "user"
			if r, ok := contentMap["role"].(string); ok {
				if r == "model" {
					role = "assistant"
				}
			}

			if parts, ok := contentMap["parts"].([]any); ok {
				msg := dto.OpenAIMessage{Role: role}
				var textParts []string
				var mediaParts []dto.MediaContent
				hasImage := false
				var toolCalls []dto.ToolCall
				var toolResults []dto.OpenAIMessage

				for _, p := range parts {
					partMap, ok := p.(map[string]any)
					if !ok {
						continue
					}

					// Text part
					if text, ok := partMap["text"].(string); ok {
						if text != "" {
							textParts = append(textParts, text)
							mediaParts = append(mediaParts, dto.MediaContent{Type: "text", Text: text})
						}
						continue
					}

					// Function call
					if fc, ok := partMap["functionCall"].(map[string]any); ok {
						name, _ := fc["name"].(string)
						args := fc["args"]
						argsJSON := "{}"
						if args != nil {
							if b, err := json.Marshal(args); err == nil {
								argsJSON = string(b)
							}
						}
						callID := fmt.Sprintf("call_%s_%d", name, callCounter)
						callCounter++
						pendingCallIDs[name] = append(pendingCallIDs[name], callID)
						toolCalls = append(toolCalls, dto.ToolCall{
							ID:   callID,
							Type: "function",
							Function: dto.FunctionResponse{
								Name:      name,
								Arguments: argsJSON,
							},
						})
						continue
					}

					// Function response
					if fr, ok := partMap["functionResponse"].(map[string]any); ok {
						name, _ := fr["name"].(string)
						toolID := ""
						if ids := pendingCallIDs[name]; len(ids) > 0 {
							toolID = ids[0]
							pendingCallIDs[name] = ids[1:]
						} else {
							toolID = fmt.Sprintf("call_%s_0", name)
						}
						respContent := fr["response"]
						respStr := ""
						if b, err := json.Marshal(respContent); err == nil {
							respStr = string(b)
						} else {
							respStr = fmt.Sprintf("%v", respContent)
						}
						toolResults = append(toolResults, dto.OpenAIMessage{
							Role:       "tool",
							Content:    respStr,
							ToolCallID: toolID,
						})
						continue
					}

					// Inline data (image)
					if inline, ok := partMap["inlineData"].(map[string]any); ok {
						mimeType, _ := inline["mimeType"].(string)
						data, _ := inline["data"].(string)
						if strings.HasPrefix(mimeType, "image/") && data != "" {
							mediaParts = append(mediaParts, dto.MediaContent{
								Type: "image_url",
								ImageURL: &dto.ImageURL{
									URL: fmt.Sprintf("data:%s;base64,%s", mimeType, data),
								},
							})
							hasImage = true
						}
					}

					// File data (image URL)
					if fileData, ok := partMap["fileData"].(map[string]any); ok {
						mimeType, _ := fileData["mimeType"].(string)
						fileURI, _ := fileData["fileUri"].(string)
						if strings.HasPrefix(mimeType, "image/") && fileURI != "" {
							mediaParts = append(mediaParts, dto.MediaContent{
								Type:     "image_url",
								ImageURL: &dto.ImageURL{URL: fileURI},
							})
							hasImage = true
						}
					}
				}

				// Build the message, preserving assistant text alongside tool calls
				// and multimodal content for user messages.
				if len(toolCalls) > 0 {
					msg.ToolCalls = toolCalls
					if len(textParts) > 0 {
						msg.Content = strings.Join(textParts, "\n")
					} else {
						msg.Content = ""
					}
				} else if hasImage {
					msg.Content = mediaParts
				} else if len(textParts) > 0 {
					msg.Content = strings.Join(textParts, "\n")
				}

				if msg.Content != nil || len(msg.ToolCalls) > 0 {
					messages = append(messages, msg)
				}
				// Handle tool results as tool messages (one per functionResponse part)
				if len(toolResults) > 0 {
					messages = append(messages, toolResults...)
				}
			}
		}
	}

	maxTokens := 4096
	result := &dto.OpenAIChatRequest{
		Model:    upstreamModel,
		Messages: messages,
	}
	if genCfg, ok := geminiReq["generationConfig"].(map[string]any); ok {
		if mt, ok := genCfg["maxOutputTokens"].(float64); ok {
			maxTokens = int(mt)
		}
		if temp, ok := genCfg["temperature"].(float64); ok {
			result.Temperature = &temp
		}
		if topP, ok := genCfg["topP"].(float64); ok {
			result.TopP = &topP
		}
		if topK, ok := genCfg["topK"].(float64); ok {
			k := int(topK)
			result.TopK = &k
		}
		if cc, ok := genCfg["candidateCount"].(float64); ok && int(cc) > 0 {
			n := int(cc)
			result.N = &n
		}
		if seqs, ok := genCfg["stopSequences"].([]any); ok && len(seqs) > 0 {
			stops := make([]string, 0, len(seqs))
			for _, s := range seqs {
				if str, ok := s.(string); ok && str != "" {
					stops = append(stops, str)
				}
			}
			if len(stops) == 1 {
				result.Stop = stops[0]
			} else if len(stops) > 1 {
				result.Stop = stops
			}
		}
		if seed, ok := genCfg["seed"].(float64); ok {
			s := int64(seed)
			result.Seed = &s
		}
		if fp, ok := genCfg["frequencyPenalty"].(float64); ok {
			result.FrequencyPenalty = &fp
		}
		if pp, ok := genCfg["presencePenalty"].(float64); ok {
			result.PresencePenalty = &pp
		}
		if lp, ok := genCfg["responseLogprobs"].(bool); ok {
			result.Logprobs = &lp
		}
		if tl, ok := genCfg["logprobs"].(float64); ok {
			n := int(tl)
			result.TopLogprobs = &n
		}
		if rf := geminiGenerationConfigToResponseFormat(genCfg); rf != nil {
			result.ResponseFormat = rf
		}
	}
	if tc, ok := geminiReq["thinkingConfig"].(map[string]any); ok {
		result.ReasoningEffort = geminiThinkingToReasoningEffort(tc)
	}
	result.MaxTokens = &maxTokens

	// Convert Gemini functionDeclarations to OpenAI tools.
	if tools, ok := geminiReq["tools"].([]any); ok {
		for _, t := range tools {
			toolMap, ok := t.(map[string]any)
			if !ok {
				continue
			}
			decls, ok := toolMap["functionDeclarations"].([]any)
			if !ok {
				continue
			}
			for _, d := range decls {
				declMap, ok := d.(map[string]any)
				if !ok {
					continue
				}
				name, _ := declMap["name"].(string)
				if name == "" {
					continue
				}
				desc, _ := declMap["description"].(string)
				result.Tools = append(result.Tools, dto.OpenAITool{
					Type: "function",
					Function: &dto.FunctionRequest{
						Name:        name,
						Description: desc,
						Parameters:  normalizeGeminiSchema(declMap["parameters"]),
					},
				})
			}
		}
	}

	// Convert Gemini toolConfig to OpenAI tool_choice.
	if toolConfig, ok := geminiReq["toolConfig"].(map[string]any); ok {
		if fcc, ok := toolConfig["functionCallingConfig"].(map[string]any); ok {
			if mode, ok := fcc["mode"].(string); ok {
				switch mode {
				case "AUTO":
					result.ToolChoice = "auto"
				case "NONE":
					result.ToolChoice = "none"
				case "ANY":
					if names, ok := fcc["allowedFunctionNames"].([]any); ok && len(names) == 1 {
						if name, ok := names[0].(string); ok && name != "" {
							result.ToolChoice = map[string]any{
								"type":     "function",
								"function": map[string]any{"name": name},
							}
							break
						}
					}
					result.ToolChoice = "required"
				}
			}
		}
	}

	// Always set stream based on info.IsStream (detected from URL or query param)
	if info.IsStream {
		stream := true
		result.Stream = &stream
		result.StreamOptions = &dto.StreamOptions{IncludeUsage: true}
	}

	return result, nil
}

// geminiGenerationConfigToResponseFormat maps Gemini responseMimeType and
// responseSchema to the OpenAI response_format representation.
func geminiGenerationConfigToResponseFormat(genCfg map[string]any) any {
	mime, _ := genCfg["responseMimeType"].(string)
	switch mime {
	case "application/json":
		if schema, ok := genCfg["responseSchema"]; ok && schema != nil {
			return map[string]any{
				"type": "json_schema",
				"json_schema": map[string]any{
					"name":   "response",
					"schema": schema,
					"strict": true,
				},
			}
		}
		return map[string]any{"type": "json_object"}
	}
	return nil
}

// geminiThinkingToReasoningEffort maps Gemini thinkingConfig to reasoning_effort.
func geminiThinkingToReasoningEffort(tc map[string]any) string {
	if level, ok := tc["thinkingLevel"].(string); ok {
		switch strings.ToLower(level) {
		case "none", "minimal":
			return "none"
		case "low":
			return "low"
		case "medium":
			return "medium"
		case "high":
			return "high"
		}
	}
	if budget, ok := tc["thinkingBudget"].(float64); ok {
		switch {
		case budget <= 0:
			return "none"
		case budget < 2048:
			return "low"
		case budget < 8192:
			return "medium"
		default:
			return "high"
		}
	}
	if include, ok := tc["includeThoughts"].(bool); ok && include {
		return "medium"
	}
	return ""
}

func (a *GeminiToOpenAIAdaptor) DoRequest(c *gin.Context, info *RelayInfo, requestBody io.Reader) (any, error) {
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

func (a *GeminiToOpenAIAdaptor) DoResponse(c *gin.Context, resp *http.Response, info *RelayInfo) (any, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if info.IsStream {
		// Non-streaming fallback for stream path - shouldn't normally reach here
		return string(body), nil
	}

	var openaiResp map[string]any
	if err := json.Unmarshal(body, &openaiResp); err != nil {
		return nil, err
	}

	return a.convertOpenAIToGemini(openaiResp, info.OriginModel), nil
}

func (a *GeminiToOpenAIAdaptor) convertOpenAIToGemini(openaiResp map[string]any, model string) map[string]any {
	if errMsg, ok := openaiResp["error"].(string); ok && errMsg != "" {
		return map[string]any{
			"error": map[string]any{
				"code":    "upstream_error",
				"message": errMsg,
			},
		}
	}
	if errMap, ok := openaiResp["error"].(map[string]any); ok {
		return map[string]any{"error": errMap}
	}

	candidates := make([]map[string]any, 0)

	if choices, ok := openaiResp["choices"].([]any); ok {
		for i, ch := range choices {
			if choice, ok := ch.(map[string]any); ok {
				msg, _ := choice["message"].(map[string]any)
				content := ""
				if c, ok := msg["content"].(string); ok {
					content = c
				}

				parts := make([]map[string]any, 0)
				if rc, ok := msg["reasoning_content"].(string); ok && rc != "" {
					parts = append(parts, map[string]any{"thought": true, "text": rc})
				}
				if toolCalls, ok := msg["tool_calls"].([]any); ok {
					for _, tc := range toolCalls {
						tcMap, ok := tc.(map[string]any)
						if !ok {
							continue
						}
						fn, _ := tcMap["function"].(map[string]any)
						name, _ := fn["name"].(string)
						argsStr, _ := fn["arguments"].(string)
						argsMap := map[string]any{}
						if argsStr != "" {
							_ = json.Unmarshal([]byte(argsStr), &argsMap)
						}
						parts = append(parts, map[string]any{
							"functionCall": map[string]any{
								"name": name,
								"args": argsMap,
							},
						})
					}
				}
				if content != "" || len(parts) == 0 {
					parts = append(parts, map[string]any{"text": content})
				}

				finishReason := "STOP"
				if fr, ok := choice["finish_reason"].(string); ok {
					switch fr {
					case "length":
						finishReason = "MAX_TOKENS"
					case "content_filter":
						finishReason = "SAFETY"
					}
				}

				candidates = append(candidates, map[string]any{
					"content": map[string]any{
						"parts": parts,
						"role":  "model",
					},
					"finishReason": finishReason,
					"index":        i,
				})
			}
		}
	}

	result := map[string]any{"candidates": candidates}

	if usage, ok := openaiResp["usage"].(map[string]any); ok {
		result["usageMetadata"] = map[string]any{
			"promptTokenCount":     usage["prompt_tokens"],
			"candidatesTokenCount": usage["completion_tokens"],
			"totalTokenCount":      usage["total_tokens"],
		}
	}

	return result
}

// streamGeminiResponse handles Gemini streaming: reads upstream OpenAI SSE, converts to Gemini format.
//
//nolint:errcheck
func (a *GeminiToOpenAIAdaptor) streamGeminiResponse(c *gin.Context, resp *http.Response, info *RelayInfo) error {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(resp.Body)
		log.Printf("[relay] upstream gemini stream error: status=%d body=%s", resp.StatusCode, string(errBody))
		c.Status(resp.StatusCode)
		c.Writer.Write(errBody)
		return fmt.Errorf("upstream returned %d", resp.StatusCode)
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return fmt.Errorf("streaming not supported")
	}

	var utf8Remainder []byte
	scanner := bufio.NewScanner(resp.Body)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	streamState := &geminiStreamState{tools: make(map[int]*geminiStreamToolCall)}
	inputTokens := 0
	outputTokens := 0

	for scanner.Scan() {
		line := scanner.Text()

		if strings.HasPrefix(line, "data:") {
			dataBytes := append(utf8Remainder, []byte(strings.TrimSpace(strings.TrimPrefix(line, "data:")))...)
			utf8Remainder = nil

			dataStr := string(dataBytes)
			if !utf8.ValidString(dataStr) {
				for i := 0; i < len(dataStr); {
					r, size := utf8.DecodeRuneInString(dataStr[i:])
					if r == utf8.RuneError {
						utf8Remainder = []byte(dataStr[i:])
						dataStr = dataStr[:i]
						break
					}
					i += size
				}
			}

			debugLog("[UPSTREAM GEMINI SSE] data=%s", truncateStr(dataStr, 500))

			if dataStr == "[DONE]" {
				// Extract usage from last chunk if available
				flusher.Flush()
				break
			}

			var openaiResp map[string]any
			if err := json.Unmarshal([]byte(dataStr), &openaiResp); err != nil {
				continue
			}

			// Extract usage if present
			if usage, ok := openaiResp["usage"].(map[string]any); ok {
				if pt, ok := usage["prompt_tokens"].(float64); ok {
					inputTokens = int(pt)
				}
				if ct, ok := usage["completion_tokens"].(float64); ok {
					outputTokens = int(ct)
				}
			}

			// Convert OpenAI chunk to Gemini format
			geminiChunk := a.convertOpenAIStreamChunkToGemini(openaiResp, streamState)
			if geminiChunk != nil {
				chunkData, _ := json.Marshal(geminiChunk)
				c.Writer.WriteString("data: " + string(chunkData) + "\n\n")
				if !info.FirstTokenRecorded {
					info.FirstTokenTime = time.Now()
					info.FirstTokenRecorded = true
				}
				flusher.Flush()
			}
		}
	}

	// Flush any tool calls that never received a finish_reason chunk.
	if toolParts := flushGeminiToolParts(streamState); len(toolParts) > 0 {
		chunkData, _ := json.Marshal(map[string]any{
			"candidates": []map[string]any{
				{
					"content": map[string]any{
						"parts": toolParts,
						"role":  "model",
					},
				},
			},
		})
		c.Writer.WriteString("data: " + string(chunkData) + "\n\n")
		flusher.Flush()
	}

	info.InputTokens = inputTokens
	info.OutputTokens = outputTokens
	if info.InputTokens == 0 {
		info.InputTokens = info.PreCountTokens
	}

	if err := scanner.Err(); err != nil {
		log.Printf("[relay] gemini stream read error: %v", err)
		return err
	}
	return nil
}

// geminiStreamToolCall accumulates streamed OpenAI tool_call fragments.
type geminiStreamToolCall struct {
	name      string
	arguments strings.Builder
}

type geminiStreamState struct {
	tools map[int]*geminiStreamToolCall
	order []int
}

// flushGeminiToolParts converts accumulated tool call fragments into Gemini parts.
func flushGeminiToolParts(state *geminiStreamState) []map[string]any {
	if state == nil || len(state.tools) == 0 {
		return nil
	}
	sort.Ints(state.order)
	parts := make([]map[string]any, 0, len(state.order))
	for _, idx := range state.order {
		call := state.tools[idx]
		argsMap := map[string]any{}
		if s := call.arguments.String(); s != "" {
			_ = json.Unmarshal([]byte(s), &argsMap)
		}
		parts = append(parts, map[string]any{
			"functionCall": map[string]any{
				"name": call.name,
				"args": argsMap,
			},
		})
	}
	state.tools = make(map[int]*geminiStreamToolCall)
	state.order = nil
	return parts
}

// convertOpenAIStreamChunkToGemini converts an OpenAI stream chunk to Gemini format,
// emitting incremental text/thought deltas and aggregating streamed tool calls.
func (a *GeminiToOpenAIAdaptor) convertOpenAIStreamChunkToGemini(openaiResp map[string]any, state *geminiStreamState) map[string]any {
	choices, ok := openaiResp["choices"].([]any)
	if !ok || len(choices) == 0 {
		// Check for usage in final chunk
		if usage, ok := openaiResp["usage"].(map[string]any); ok {
			return map[string]any{
				"usageMetadata": map[string]any{
					"promptTokenCount":     usage["prompt_tokens"],
					"candidatesTokenCount": usage["completion_tokens"],
					"totalTokenCount":      usage["total_tokens"],
				},
			}
		}
		return nil
	}

	choice, ok := choices[0].(map[string]any)
	if !ok {
		return nil
	}

	parts := make([]map[string]any, 0)

	if delta, ok := choice["delta"].(map[string]any); ok {
		// Handle reasoning content (thinking)
		if reasoning, ok := delta["reasoning_content"].(string); ok && reasoning != "" {
			parts = append(parts, map[string]any{
				"thought": true,
				"text":    reasoning,
			})
		}

		// Handle regular content
		if content, ok := delta["content"].(string); ok && content != "" {
			parts = append(parts, map[string]any{
				"text": content,
			})
		}

		// Handle tool calls (accumulate fragments; flush on finish_reason)
		if toolCalls, ok := delta["tool_calls"].([]any); ok && len(toolCalls) > 0 {
			for i, tc := range toolCalls {
				tcMap, ok := tc.(map[string]any)
				if !ok {
					continue
				}
				idx := i
				if v, ok := tcMap["index"].(float64); ok {
					idx = int(v)
				}
				call, exists := state.tools[idx]
				if !exists {
					call = &geminiStreamToolCall{}
					state.tools[idx] = call
					state.order = append(state.order, idx)
				}
				if funcMap, ok := tcMap["function"].(map[string]any); ok {
					if name, ok := funcMap["name"].(string); ok && name != "" {
						call.name = name
					}
					if args, ok := funcMap["arguments"].(string); ok && args != "" {
						call.arguments.WriteString(args)
					}
				}
			}
		}
	}

	// Check finish reason
	finishReason := ""
	if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
		switch fr {
		case "length":
			finishReason = "MAX_TOKENS"
		case "content_filter":
			finishReason = "SAFETY"
		default:
			finishReason = "STOP"
		}
		if toolParts := flushGeminiToolParts(state); len(toolParts) > 0 {
			parts = append(parts, toolParts...)
		}
	}

	if len(parts) == 0 && finishReason == "" {
		return nil
	}

	result := map[string]any{
		"candidates": []map[string]any{
			{
				"content": map[string]any{
					"parts": parts,
					"role":  "model",
				},
			},
		},
	}

	if finishReason != "" {
		result["candidates"].([]map[string]any)[0]["finishReason"] = finishReason
	}

	if usage, ok := openaiResp["usage"].(map[string]any); ok {
		result["usageMetadata"] = map[string]any{
			"promptTokenCount":     usage["prompt_tokens"],
			"candidatesTokenCount": usage["completion_tokens"],
			"totalTokenCount":      usage["total_tokens"],
		}
	}

	return result
}

// normalizeGeminiSchema converts Gemini uppercase schema types to standard
// JSON Schema lowercase types expected by OpenAI-compatible upstreams.
func normalizeGeminiSchema(schema any) any {
	switch v := schema.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			switch k {
			case "type":
				if t, ok := val.(string); ok {
					out[k] = normalizeGeminiSchemaType(t)
					continue
				}
				if list, ok := val.([]any); ok {
					normalized := make([]any, len(list))
					for i, item := range list {
						if t, ok := item.(string); ok {
							normalized[i] = normalizeGeminiSchemaType(t)
						} else {
							normalized[i] = item
						}
					}
					out[k] = normalized
					continue
				}
				out[k] = val
			case "properties":
				if props, ok := val.(map[string]any); ok {
					normalized := make(map[string]any, len(props))
					for name, prop := range props {
						normalized[name] = normalizeGeminiSchema(prop)
					}
					out[k] = normalized
				} else {
					out[k] = val
				}
			case "items":
				if items, ok := val.(map[string]any); ok {
					out[k] = normalizeGeminiSchema(items)
				} else if items, ok := val.([]any); ok {
					normalized := make([]any, len(items))
					for i, item := range items {
						normalized[i] = normalizeGeminiSchema(item)
					}
					out[k] = normalized
				} else {
					out[k] = val
				}
			case "anyOf", "oneOf", "allOf":
				if list, ok := val.([]any); ok {
					normalized := make([]any, len(list))
					for i, item := range list {
						normalized[i] = normalizeGeminiSchema(item)
					}
					out[k] = normalized
				} else {
					out[k] = val
				}
			case "additionalProperties":
				out[k] = normalizeGeminiSchema(val)
			default:
				out[k] = val
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = normalizeGeminiSchema(item)
		}
		return out
	default:
		return schema
	}
}

func normalizeGeminiSchemaType(t string) string {
	switch strings.ToUpper(t) {
	case "OBJECT":
		return "object"
	case "ARRAY":
		return "array"
	case "STRING":
		return "string"
	case "INTEGER":
		return "integer"
	case "NUMBER":
		return "number"
	case "BOOLEAN":
		return "boolean"
	case "NULL":
		return "null"
	default:
		return strings.ToLower(t)
	}
}

func (a *GeminiToOpenAIAdaptor) GetModelList() []string {
	return []string{}
}

func (a *GeminiToOpenAIAdaptor) GetChannelName() string {
	return "gemini_to_openai"
}

func truncateStr(s string, maxLen int) string {
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}
