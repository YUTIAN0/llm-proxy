package relay

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/llm-proxy/dto"
)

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
		var textParts []dto.ResponsesOutputContent
		flushText := func() {
			if len(textParts) == 0 {
				return
			}
			outputItems = append(outputItems, dto.ResponsesOutput{
				Type:    "message",
				ID:      fmt.Sprintf("msg_%d", time.Now().UnixNano()),
				Status:  "completed",
				Role:    "assistant",
				Content: textParts,
			})
			textParts = nil
		}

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
				flushText()
				callID, _ := blockMap["id"].(string)
				name, _ := blockMap["name"].(string)
				input := blockMap["input"]
				if input == nil {
					input = map[string]any{}
				}
				argsStr := "{}"
				if b, err := json.Marshal(input); err == nil {
					argsStr = string(b)
				}
				argsRaw, _ := json.Marshal(argsStr)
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
		}
		flushText()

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

// responsesImageToClaudeBlock converts a Responses API image part into a Claude image block.
func responsesImageToClaudeBlock(part map[string]any) map[string]any {
	imageURL, _ := part["image_url"].(string)
	if imageURL == "" {
		if u, ok := part["url"].(string); ok {
			imageURL = u
		} else if imgObj, ok := part["image_url"].(map[string]any); ok {
			imageURL, _ = imgObj["url"].(string)
		}
	}
	if imageURL == "" {
		return nil
	}
	if strings.HasPrefix(imageURL, "data:") {
		rest := strings.TrimPrefix(imageURL, "data:")
		comma := strings.Index(rest, ",")
		if comma < 0 {
			return nil
		}
		meta := rest[:comma]
		data := rest[comma+1:]
		mediaType := strings.Split(meta, ";")[0]
		if !strings.Contains(meta, ";base64") || mediaType == "" || data == "" {
			return nil
		}
		return map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": mediaType,
				"data":       data,
			},
		}
	}
	return map[string]any{
		"type": "image",
		"source": map[string]any{
			"type": "url",
			"url":  imageURL,
		},
	}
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
