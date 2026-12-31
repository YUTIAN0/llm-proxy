package service

import (
	"fmt"
	"strings"
	"sync"

	"github.com/llm-proxy/dto"
	"github.com/tiktoken-go/tokenizer"
	"github.com/tiktoken-go/tokenizer/codec"
)

var (
	defaultEncoder tokenizer.Codec
	encoderOnce    sync.Once
)

// InitTokenEncoders ensures the shared tokenizer is initialized.
func InitTokenEncoders() {
	_ = getEncoder()
}

func getEncoder() tokenizer.Codec {
	encoderOnce.Do(func() {
		defaultEncoder = codec.NewCl100kBase()
	})
	return defaultEncoder
}

// CountTextToken counts tokens in plain text using tiktoken cl100k_base.
func CountTextToken(text string) int {
	if text == "" {
		return 0
	}
	n, _ := getEncoder().Count(text)
	return n
}

// CountRequestTokens counts input tokens for a converted OpenAI request.
// Uses the same formula as tiktoken for GPT-3.5/4: ~3 tokens per message + content tokens.
func CountRequestTokens(req *dto.OpenAIChatRequest) int {
	tokens := 0

	for _, msg := range req.Messages {
		tokens += 3 // per message
		tokens += countMessageTokens(msg)
	}
	tokens += 3 // response format

	// Tools: ~8 tokens per tool definition
	if len(req.Tools) > 0 {
		tokens += len(req.Tools) * 8
		for _, tool := range req.Tools {
			if tool.Function != nil {
				tokens += CountTextToken(tool.Function.Name)
				tokens += CountTextToken(fmt.Sprintf("%v", tool.Function.Parameters))
			}
		}
	}

	return tokens
}

// CountRequestMapTokens counts input tokens for a raw OpenAI request map while
// preserving unknown fields during passthrough. Mirrors CountRequestTokens.
func CountRequestMapTokens(req map[string]any) int {
	if req == nil {
		return 0
	}
	tokens := 3
	if msgs, ok := req["messages"].([]any); ok {
		for _, raw := range msgs {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			tokens += 3
			if name, ok := m["name"].(string); ok && name != "" {
				tokens += 1 + CountTextToken(name)
			}
			tokens += countContentValueTokens(m["content"])
			if rc, ok := m["reasoning_content"].(string); ok && rc != "" {
				tokens += CountTextToken(rc)
			}
			if tcs, ok := m["tool_calls"].([]any); ok {
				for _, rawTC := range tcs {
					tc, ok := rawTC.(map[string]any)
					if !ok {
						continue
					}
					if id, ok := tc["id"].(string); ok && id != "" {
						tokens += CountTextToken(id)
					}
					if fn, ok := tc["function"].(map[string]any); ok {
						if name, ok := fn["name"].(string); ok && name != "" {
							tokens += CountTextToken(name)
						}
						if args, ok := fn["arguments"].(string); ok && args != "" {
							tokens += CountTextToken(args)
						}
					}
				}
			}
		}
	}
	if tools, ok := req["tools"].([]any); ok && len(tools) > 0 {
		tokens += len(tools) * 8
		for _, raw := range tools {
			tm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			fn, _ := tm["function"].(map[string]any)
			if fn == nil {
				continue
			}
			if name, ok := fn["name"].(string); ok {
				tokens += CountTextToken(name)
			}
			if params, ok := fn["parameters"]; ok {
				tokens += CountTextToken(fmt.Sprintf("%v", params))
			}
		}
	}
	return tokens
}

func countContentValueTokens(content any) int {
	switch c := content.(type) {
	case string:
		return CountTextToken(c)
	case []any:
		total := 0
		for _, raw := range c {
			part, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := part["text"].(string); ok && t != "" {
				total += CountTextToken(t)
			}
		}
		return total
	case []dto.MediaContent:
		total := 0
		for _, mc := range c {
			if mc.Type == "text" {
				total += CountTextToken(mc.Text)
			}
		}
		return total
	}
	return 0
}

func countMessageTokens(msg dto.OpenAIMessage) int {
	tokens := 0

	if msg.Name != "" {
		tokens += 1
		tokens += CountTextToken(msg.Name)
	}

	switch c := msg.Content.(type) {
	case string:
		tokens += CountTextToken(c)
	case []dto.MediaContent:
		for _, mc := range c {
			switch mc.Type {
			case "text":
				tokens += CountTextToken(mc.Text)
			case "image_url":
				// Images counted separately, skip here
			}
		}
	}

	// Count reasoning tokens
	if msg.ReasoningContent != "" {
		tokens += CountTextToken(msg.ReasoningContent)
	}

	// Count tool call tokens
	for _, tc := range msg.ToolCalls {
		if tc.ID != "" {
			tokens += CountTextToken(tc.ID)
		}
		if tc.Function.Name != "" {
			tokens += CountTextToken(tc.Function.Name)
		}
		if tc.Function.Arguments != "" {
			tokens += CountTextToken(tc.Function.Arguments)
		}
	}

	return tokens
}

// FormatMessagesForCount converts messages to a single string for token counting.
func FormatMessagesForCount(messages []dto.OpenAIMessage) string {
	var b strings.Builder
	for _, msg := range messages {
		name := ""
		if msg.Name != "" {
			name = " " + msg.Name
		}
		content := ""
		switch c := msg.Content.(type) {
		case string:
			content = c
		case []dto.MediaContent:
			for _, mc := range c {
				if mc.Type == "text" {
					content += mc.Text
				}
			}
		}
		b.WriteString(fmt.Sprintf("\n%s%s: %s", msg.Role, name, content))
	}
	b.WriteString("\n")
	return b.String()
}
