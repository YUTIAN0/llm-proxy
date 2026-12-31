package relay

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/llm-proxy/dto"
)

// CovertOpenAI2Gemini converts an OpenAI chat completion request to Gemini format.
// Based on new-api relay/channel/gemini/relay-gemini.go CovertOpenAI2Gemini.
func CovertOpenAI2Gemini(openaiReq *dto.OpenAIChatRequest) (map[string]any, error) {
	geminiReq := map[string]any{
		"contents":         make([]map[string]any, 0),
		"generationConfig": map[string]any{},
	}

	genConfig := geminiReq["generationConfig"].(map[string]any)
	if openaiReq.Temperature != nil {
		genConfig["temperature"] = *openaiReq.Temperature
	}
	if openaiReq.TopP != nil && *openaiReq.TopP > 0 {
		genConfig["topP"] = *openaiReq.TopP
	}
	if openaiReq.MaxTokens != nil && *openaiReq.MaxTokens > 0 {
		genConfig["maxOutputTokens"] = *openaiReq.MaxTokens
	}
	if openaiReq.MaxCompletionTokens != nil && *openaiReq.MaxCompletionTokens > 0 {
		genConfig["maxOutputTokens"] = *openaiReq.MaxCompletionTokens
	}
	if openaiReq.N != nil && *openaiReq.N > 1 {
		genConfig["candidateCount"] = *openaiReq.N
	}
	if openaiReq.TopK != nil {
		genConfig["topK"] = *openaiReq.TopK
	}
	if openaiReq.Seed != nil {
		genConfig["seed"] = *openaiReq.Seed
	}
	if openaiReq.FrequencyPenalty != nil {
		genConfig["frequencyPenalty"] = *openaiReq.FrequencyPenalty
	}
	if openaiReq.PresencePenalty != nil {
		genConfig["presencePenalty"] = *openaiReq.PresencePenalty
	}
	if openaiReq.Logprobs != nil {
		genConfig["responseLogprobs"] = *openaiReq.Logprobs
	}
	if openaiReq.TopLogprobs != nil {
		genConfig["logprobs"] = *openaiReq.TopLogprobs
	}
	if rf := openAIToGeminiResponseFormat(openaiReq.ResponseFormat); rf != nil {
		for k, v := range rf {
			genConfig[k] = v
		}
	}
	if thinking := openAIReasoningToGeminiThinking(openaiReq.ReasoningEffort); thinking != nil {
		geminiReq["thinkingConfig"] = thinking
	}

	// Stop sequences
	if openaiReq.Stop != nil {
		stops := parseStopSequences(openaiReq.Stop)
		if len(stops) > 5 {
			stops = stops[:5]
		}
		if len(stops) > 0 {
			genConfig["stopSequences"] = stops
		}
	}

	// Safety settings - set all to BLOCK_NONE for maximum compatibility
	safetySettings := make([]map[string]any, 0)
	categories := []string{
		"HARM_CATEGORY_HARASSMENT",
		"HARM_CATEGORY_HATE_SPEECH",
		"HARM_CATEGORY_SEXUALLY_EXPLICIT",
		"HARM_CATEGORY_DANGEROUS_CONTENT",
	}
	for _, cat := range categories {
		safetySettings = append(safetySettings, map[string]any{
			"category":  cat,
			"threshold": "BLOCK_NONE",
		})
	}
	geminiReq["safetySettings"] = safetySettings

	// Tools
	if len(openaiReq.Tools) > 0 {
		functions := make([]map[string]any, 0)
		for _, tool := range openaiReq.Tools {
			if tool.Function == nil {
				continue
			}
			fn := map[string]any{
				"name": tool.Function.Name,
			}
			if tool.Function.Description != "" {
				fn["description"] = tool.Function.Description
			}
			if tool.Function.Parameters != nil {
				// Clean parameters for Gemini compatibility
				cleaned := cleanFunctionParameters(tool.Function.Parameters)
				fn["parameters"] = cleaned
			}
			functions = append(functions, fn)
		}
		if len(functions) > 0 {
			geminiReq["tools"] = []map[string]any{
				{"functionDeclarations": functions},
			}
		}

		// tool_choice → toolConfig
		if openaiReq.ToolChoice != nil {
			geminiReq["toolConfig"] = convertToolChoiceToGeminiConfig(openaiReq.ToolChoice)
		}
	}

	// Messages → contents + systemInstruction
	var systemParts []string
	contents := make([]map[string]any, 0)
	// Map tool_call_id → function name so tool results can carry the name
	// Gemini's functionResponse requires (OpenAI only references the call id).
	toolCallNames := make(map[string]string)

	for _, msg := range openaiReq.Messages {
		switch msg.Role {
		case "system", "developer":
			text := extractTextContent(msg.Content)
			if text != "" {
				systemParts = append(systemParts, text)
			}
		case "assistant":
			for _, tc := range msg.ToolCalls {
				if tc.ID != "" && tc.Function.Name != "" {
					toolCallNames[tc.ID] = tc.Function.Name
				}
			}
			parts := convertOpenAIMessageToGeminiParts(msg, "model")
			if len(parts) > 0 {
				contents = append(contents, map[string]any{
					"role":  "model",
					"parts": parts,
				})
			}
		case "tool":
			// Tool result → user message with functionResponse
			name := toolCallNames[msg.ToolCallID]
			if name == "" {
				name = msg.Name
			}
			if name == "" {
				name = strings.TrimPrefix(msg.ToolCallID, "call_")
			}
			if name == "" {
				name = "unknown_tool"
			}
			respContent := extractTextContent(msg.Content)
			// Try to parse as JSON object
			var respObj map[string]any
			if err := json.Unmarshal([]byte(respContent), &respObj); err != nil {
				respObj = map[string]any{"result": respContent}
			}
			contents = append(contents, map[string]any{
				"role": "user",
				"parts": []map[string]any{
					{
						"functionResponse": map[string]any{
							"name":     name,
							"response": respObj,
						},
					},
				},
			})
		default: // user
			parts := convertOpenAIMessageToGeminiParts(msg, "user")
			if len(parts) > 0 {
				contents = append(contents, map[string]any{
					"role":  "user",
					"parts": parts,
				})
			}
		}
	}

	// Gemini expects alternating roles; merge consecutive same-role turns such as
	// multiple tool results or consecutive user messages into one content entry.
	mergedContents := make([]map[string]any, 0, len(contents))
	for _, content := range contents {
		if n := len(mergedContents); n > 0 && mergedContents[n-1]["role"] == content["role"] {
			prevParts, _ := mergedContents[n-1]["parts"].([]map[string]any)
			curParts, _ := content["parts"].([]map[string]any)
			mergedContents[n-1]["parts"] = append(prevParts, curParts...)
			continue
		}
		mergedContents = append(mergedContents, content)
	}
	geminiReq["contents"] = mergedContents

	if len(systemParts) > 0 {
		geminiReq["systemInstruction"] = map[string]any{
			"parts": []map[string]any{
				{"text": strings.Join(systemParts, "\n")},
			},
		}
	}

	return geminiReq, nil
}

// convertOpenAIMessageToGeminiParts converts an OpenAI message to Gemini parts.
func convertOpenAIMessageToGeminiParts(msg dto.OpenAIMessage, role string) []map[string]any {
	parts := make([]map[string]any, 0)

	// Handle tool_calls (assistant message with function calls)
	if len(msg.ToolCalls) > 0 {
		for _, tc := range msg.ToolCalls {
			args := map[string]any{}
			if tc.Function.Arguments != "" {
				_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			}
			parts = append(parts, map[string]any{
				"functionCall": map[string]any{
					"name": tc.Function.Name,
					"args": args,
				},
			})
		}
	}

	// Handle content (text and images)
	contentParts := convertOpenAIContentToGeminiParts(msg.Content)
	if len(contentParts) == 0 {
		if text := extractTextContent(msg.Content); text != "" {
			contentParts = []map[string]any{{"text": text}}
		}
	}
	parts = append(parts, contentParts...)

	return parts
}

// convertOpenAIContentToGeminiParts converts OpenAI text/image content parts to Gemini parts.
func convertOpenAIContentToGeminiParts(content any) []map[string]any {
	switch c := content.(type) {
	case string:
		if c != "" {
			return []map[string]any{{"text": c}}
		}
	case []any:
		parts := make([]map[string]any, 0, len(c))
		for _, raw := range c {
			m, ok := raw.(map[string]any)
			if !ok {
				if s, ok := raw.(string); ok && s != "" {
					parts = append(parts, map[string]any{"text": s})
				}
				continue
			}
			partType, _ := m["type"].(string)
			switch partType {
			case "text", "input_text", "output_text":
				if t, _ := m["text"].(string); t != "" {
					parts = append(parts, map[string]any{"text": t})
				}
			case "image_url", "input_image", "image":
				if img := openAIImagePartToGemini(m); img != nil {
					parts = append(parts, img)
				}
			default:
				if t, _ := m["text"].(string); t != "" {
					parts = append(parts, map[string]any{"text": t})
				}
			}
		}
		return parts
	case []dto.MediaContent:
		parts := make([]map[string]any, 0, len(c))
		for _, mc := range c {
			switch mc.Type {
			case "text":
				if mc.Text != "" {
					parts = append(parts, map[string]any{"text": mc.Text})
				}
			case "image_url":
				if mc.ImageURL != nil && mc.ImageURL.URL != "" {
					if img := imageURLToGeminiPart(mc.ImageURL.URL); img != nil {
						parts = append(parts, img)
					}
				}
			}
		}
		return parts
	}
	return nil
}

// openAIImageURL extracts the image URL from an OpenAI-compatible content part.
func openAIImageURL(part map[string]any) string {
	switch v := part["image_url"].(type) {
	case string:
		return v
	case map[string]any:
		if u, _ := v["url"].(string); u != "" {
			return u
		}
	}
	if u, _ := part["url"].(string); u != "" {
		return u
	}
	if source, ok := part["source"].(map[string]any); ok {
		if s, _ := source["url"].(string); s != "" {
			return s
		}
		if mediaType, _ := source["media_type"].(string); mediaType != "" {
			if data, _ := source["data"].(string); data != "" {
				return fmt.Sprintf("data:%s;base64,%s", mediaType, data)
			}
		}
	}
	return ""
}

func openAIImagePartToGemini(part map[string]any) map[string]any {
	u := openAIImageURL(part)
	if u == "" {
		return nil
	}
	return imageURLToGeminiPart(u)
}

func imageURLToGeminiPart(u string) map[string]any {
	if mimeType, data, ok := dataURLToInlineData(u); ok {
		return map[string]any{
			"inlineData": map[string]any{
				"mimeType": mimeType,
				"data":     data,
			},
		}
	}
	return map[string]any{
		"fileData": map[string]any{
			"mimeType": guessImageMimeType(u),
			"fileUri":  u,
		},
	}
}

func dataURLToInlineData(u string) (mimeType, data string, ok bool) {
	if !strings.HasPrefix(u, "data:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(u, "data:")
	comma := strings.Index(rest, ",")
	if comma < 0 {
		return "", "", false
	}
	meta := rest[:comma]
	payload := rest[comma+1:]
	if !strings.Contains(meta, ";base64") || payload == "" {
		return "", "", false
	}
	mimeType = strings.Split(meta, ";")[0]
	if mimeType == "" {
		return "", "", false
	}
	return mimeType, payload, true
}

func guessImageMimeType(u string) string {
	if idx := strings.IndexAny(u, "?#"); idx >= 0 {
		u = u[:idx]
	}
	lower := strings.ToLower(u)
	switch {
	case strings.HasSuffix(lower, ".png"):
		return "image/png"
	case strings.HasSuffix(lower, ".gif"):
		return "image/gif"
	case strings.HasSuffix(lower, ".webp"):
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

// extractTextContent extracts text from OpenAI message content (string or array).
func extractTextContent(content any) string {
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

// convertToolChoiceToGeminiConfig converts OpenAI tool_choice to Gemini toolConfig.
func convertToolChoiceToGeminiConfig(toolChoice any) map[string]any {
	config := map[string]any{
		"functionCallingConfig": map[string]any{},
	}
	fcc := config["functionCallingConfig"].(map[string]any)

	switch tc := toolChoice.(type) {
	case string:
		switch tc {
		case "auto":
			fcc["mode"] = "AUTO"
		case "none":
			fcc["mode"] = "NONE"
		case "required":
			fcc["mode"] = "ANY"
		default:
			fcc["mode"] = "AUTO"
		}
	case map[string]any:
		if tcType, ok := tc["type"].(string); ok && tcType == "function" {
			fcc["mode"] = "ANY"
			name := ""
			if fn, ok := tc["function"].(map[string]any); ok {
				name, _ = fn["name"].(string)
			}
			if name == "" {
				name, _ = tc["name"].(string)
			}
			if name != "" {
				fcc["allowedFunctionNames"] = []string{name}
			}
		}
	}

	return config
}

// parseStopSequences parses stop parameter (string or array) into a string slice.
func parseStopSequences(stop any) []string {
	if stop == nil {
		return nil
	}
	switch v := stop.(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []string:
		return v
	case []any:
		seqs := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				seqs = append(seqs, s)
			}
		}
		return seqs
	}
	return nil
}

// openAIToGeminiResponseFormat maps OpenAI response_format to Gemini
// generationConfig fields (responseMimeType / responseSchema).
func openAIToGeminiResponseFormat(rf any) map[string]any {
	m, ok := rf.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	t, _ := m["type"].(string)
	switch t {
	case "json_object":
		return map[string]any{"responseMimeType": "application/json"}
	case "json_schema":
		out := map[string]any{"responseMimeType": "application/json"}
		js, _ := m["json_schema"].(map[string]any)
		if js == nil {
			js = m
		}
		if schema, ok := js["schema"]; ok && schema != nil {
			out["responseSchema"] = cleanFunctionParameters(schema)
		}
		return out
	case "text":
		return map[string]any{"responseMimeType": "text/plain"}
	}
	return nil
}

// openAIReasoningToGeminiThinking maps reasoning_effort to Gemini thinkingConfig.
func openAIReasoningToGeminiThinking(effort string) map[string]any {
	switch strings.ToLower(effort) {
	case "none":
		return map[string]any{"thinkingBudget": 0, "includeThoughts": false}
	case "low":
		return map[string]any{"thinkingBudget": 1024, "includeThoughts": true}
	case "medium":
		return map[string]any{"thinkingBudget": 4096, "includeThoughts": true}
	case "high":
		return map[string]any{"thinkingBudget": 8192, "includeThoughts": true}
	}
	return nil
}

// cleanFunctionParameters recursively removes unsupported fields from Gemini function parameters.
func cleanFunctionParameters(params any) any {
	if params == nil {
		return nil
	}

	allowedFields := map[string]bool{
		"type": true, "description": true, "properties": true,
		"required": true, "items": true, "enum": true,
		"anyOf": true, "nullable": true, "format": true,
		"pattern": true, "minimum": true, "maximum": true,
		"minLength": true, "maxLength": true,
		"minItems": true, "maxItems": true,
		"minProperties": true, "maxProperties": true,
		"default": true, "title": true,
	}

	switch v := params.(type) {
	case map[string]any:
		cleaned := make(map[string]any)
		for k, val := range v {
			if allowedFields[k] {
				cleaned[k] = cleanFunctionParameters(val)
			}
		}
		// Normalize type to uppercase for Gemini
		if t, ok := cleaned["type"].(string); ok {
			switch strings.ToLower(t) {
			case "object":
				cleaned["type"] = "OBJECT"
			case "array":
				cleaned["type"] = "ARRAY"
			case "string":
				cleaned["type"] = "STRING"
			case "integer":
				cleaned["type"] = "INTEGER"
			case "number":
				cleaned["type"] = "NUMBER"
			case "boolean":
				cleaned["type"] = "BOOLEAN"
			}
		}
		return cleaned
	case []any:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = cleanFunctionParameters(item)
		}
		return result
	default:
		return params
	}
}

// GeminiFinishReasonToOpenAI maps Gemini finish reasons to OpenAI format.
func GeminiFinishReasonToOpenAI(reason string) string {
	switch reason {
	case "STOP":
		return "stop"
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "RECITATION", "SPII", "BLOCKLIST", "PROHIBITED_CONTENT":
		return "content_filter"
	default:
		return "stop"
	}
}

// ResponseGeminiChat2OpenAI converts a Gemini GenerateContentResponse to OpenAI format.
// Based on new-api responseGeminiChat2OpenAI.
func ResponseGeminiChat2OpenAI(geminiResp map[string]any, model string) map[string]any {
	candidates, _ := geminiResp["candidates"].([]any)
	usageMetadata, _ := geminiResp["usageMetadata"].(map[string]any)

	choices := make([]map[string]any, 0, len(candidates))
	for i, c := range candidates {
		candidate, ok := c.(map[string]any)
		if !ok {
			continue
		}

		content, _ := candidate["content"].(map[string]any)
		parts, _ := content["parts"].([]any)

		text := ""
		var toolCalls []map[string]any
		reasoning := ""

		for _, p := range parts {
			part, ok := p.(map[string]any)
			if !ok {
				continue
			}
			// Function call
			if fc, ok := part["functionCall"].(map[string]any); ok {
				name, _ := fc["name"].(string)
				args, _ := fc["args"].(map[string]any)
				argsJSON, _ := json.Marshal(args)
				toolCalls = append(toolCalls, map[string]any{
					"id":   fmt.Sprintf("call_%d_%d", i, len(toolCalls)),
					"type": "function",
					"function": map[string]any{
						"name":      name,
						"arguments": string(argsJSON),
					},
				})
				continue
			}
			// Thought part
			if thought, ok := part["thought"].(bool); ok && thought {
				if t, ok := part["text"].(string); ok {
					reasoning += t
				}
				continue
			}
			// Text part
			if t, ok := part["text"].(string); ok {
				text += t
			}
		}

		finishReason := "stop"
		if fr, ok := candidate["finishReason"].(string); ok {
			finishReason = GeminiFinishReasonToOpenAI(fr)
		}
		if len(toolCalls) > 0 {
			finishReason = "tool_calls"
		}

		choice := map[string]any{
			"index": i,
			"message": map[string]any{
				"role":    "assistant",
				"content": text,
			},
			"finish_reason": finishReason,
		}

		if reasoning != "" {
			choice["message"].(map[string]any)["reasoning_content"] = reasoning
		}
		if len(toolCalls) > 0 {
			choice["message"].(map[string]any)["tool_calls"] = toolCalls
			choice["message"].(map[string]any)["content"] = nil
		}

		choices = append(choices, choice)
	}

	result := map[string]any{
		"id":      fmt.Sprintf("chatcmpl-%s", model),
		"object":  "chat.completion",
		"created": 0,
		"model":   model,
		"choices": choices,
	}

	// Usage
	if usageMetadata != nil {
		promptTokens, _ := usageMetadata["promptTokenCount"].(float64)
		totalTokens, _ := usageMetadata["totalTokenCount"].(float64)
		candidatesTokens, _ := usageMetadata["candidatesTokenCount"].(float64)
		thoughtsTokens, _ := usageMetadata["thoughtsTokenCount"].(float64)
		completionTokens := candidatesTokens + thoughtsTokens
		if completionTokens == 0 && totalTokens > 0 {
			completionTokens = totalTokens - promptTokens
		}
		result["usage"] = map[string]any{
			"prompt_tokens":     int(promptTokens),
			"completion_tokens": int(completionTokens),
			"total_tokens":      int(totalTokens),
		}
	}

	return result
}

// StreamResponseGeminiChat2OpenAI converts a single Gemini SSE chunk to OpenAI stream format.
// Based on new-api streamResponseGeminiChat2OpenAI.
func StreamResponseGeminiChat2OpenAI(geminiResp map[string]any) (map[string]any, bool) {
	candidates, _ := geminiResp["candidates"].([]any)
	isStop := false

	choices := make([]map[string]any, 0, len(candidates))
	for candidateIdx, c := range candidates {
		candidate, ok := c.(map[string]any)
		if !ok {
			continue
		}

		// Check for finish reason
		var finishReason *string
		if fr, ok := candidate["finishReason"].(string); ok {
			if fr == "STOP" {
				isStop = true
				stop := "stop"
				finishReason = &stop
			} else {
				mapped := GeminiFinishReasonToOpenAI(fr)
				finishReason = &mapped
			}
		}

		content, _ := candidate["content"].(map[string]any)
		parts, _ := content["parts"].([]any)

		var textParts []string
		var thoughtParts []string
		var toolCalls []map[string]any

		for _, p := range parts {
			part, ok := p.(map[string]any)
			if !ok {
				continue
			}

			// Function call
			if fc, ok := part["functionCall"].(map[string]any); ok {
				name, _ := fc["name"].(string)
				args, _ := fc["args"].(map[string]any)
				argsJSON, _ := json.Marshal(args)
				toolCalls = append(toolCalls, map[string]any{
					"id":   fmt.Sprintf("call_%d", len(toolCalls)),
					"type": "function",
					"function": map[string]any{
						"name":      name,
						"arguments": string(argsJSON),
					},
				})
				continue
			}

			// Thought
			if thought, ok := part["thought"].(bool); ok && thought {
				if t, ok := part["text"].(string); ok && t != "" {
					thoughtParts = append(thoughtParts, t)
				}
				continue
			}

			// Text
			if t, ok := part["text"].(string); ok && t != "\n" && t != "" {
				textParts = append(textParts, t)
			}
		}

		// Build delta
		delta := map[string]any{}
		if len(thoughtParts) > 0 {
			delta["reasoning_content"] = strings.Join(thoughtParts, "\n")
		}
		if len(textParts) > 0 {
			delta["content"] = strings.Join(textParts, "\n")
		}
		if len(toolCalls) > 0 {
			delta["tool_calls"] = toolCalls
			fr := "tool_calls"
			finishReason = &fr
		}

		choice := map[string]any{
			"index": candidateIdx,
			"delta": delta,
		}
		if finishReason != nil {
			choice["finish_reason"] = *finishReason
		}

		choices = append(choices, choice)
	}

	result := map[string]any{
		"object":  "chat.completion.chunk",
		"choices": choices,
	}

	return result, isStop
}
