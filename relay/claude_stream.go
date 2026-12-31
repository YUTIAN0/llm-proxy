package relay

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

//nolint:errcheck
func (a *ClaudeToOpenAIAdaptor) streamClaudeResponse(c *gin.Context, resp *http.Response, info *RelayInfo) error {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(resp.Body)
		log.Printf("[relay] upstream stream error: status=%d body=%s", resp.StatusCode, string(errBody))
		var errResp map[string]any
		if json.Unmarshal(errBody, &errResp) == nil {
			c.Status(resp.StatusCode)
			c.JSON(resp.StatusCode, a.convertErrorToClaude(errResp))
			return fmt.Errorf("upstream returned %d", resp.StatusCode)
		}
		c.Status(resp.StatusCode)
		_, _ = c.Writer.Write(errBody)
		return fmt.Errorf("upstream returned %d", resp.StatusCode)
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	debugLog("[CLIENT RESPONSE] setting SSE headers for client")

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return fmt.Errorf("streaming not supported")
	}

	state := &ClaudeStreamState{
		ToolBlocks: make(map[int]*ToolBlockState),
	}

	var utf8Remainder []byte
	scanner := bufio.NewScanner(resp.Body)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)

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

			// DEBUG: log first few upstream SSE events
			if dataStr != "[DONE]" {
				debugUpstream := dataStr
				if len(debugUpstream) > 500 {
					debugUpstream = debugUpstream[:500] + "..."
				}
				debugLog("[UPSTREAM SSE] data=%s", debugUpstream)
			} else {
				debugLog("[UPSTREAM SSE] data=[DONE]")
			}

			if dataStr == "[DONE]" {
				a.sendStreamEnd(c, state)
				flusher.Flush()
				break
			}

			var sseEvent map[string]any
			if err := json.Unmarshal([]byte(dataStr), &sseEvent); err != nil {
				continue
			}

			a.openaiSseToClaudeWithState(c, sseEvent, state)
			if !info.FirstTokenRecorded {
				info.FirstTokenTime = time.Now()
				info.FirstTokenRecorded = true
			}
			flusher.Flush()
		}
	}

	if err := scanner.Err(); err != nil {
		log.Printf("[relay] stream read error: %v", err)
		return err
	}

	// Ensure the client receives a proper end event even when upstream closes
	// the stream without sending [DONE].
	if !state.SentMessageStop {
		a.sendStreamEnd(c, state)
		flusher.Flush()
	}

	info.InputTokens = state.InputTokens
	info.OutputTokens = state.OutputTokens
	if info.InputTokens == 0 {
		info.InputTokens = info.PreCountTokens
	}
	return nil
}

//nolint:errcheck
func (a *ClaudeToOpenAIAdaptor) sendStreamEnd(c *gin.Context, state *ClaudeStreamState) {
	if state.SentMessageStop {
		return
	}

	a.flushPendingText(c, state)
	a.stopOpenBlocks(c, state)

	stopReason := state.StopReason
	if stopReason == "" {
		if len(state.ToolBlocks) > 0 {
			stopReason = "tool_use"
		} else {
			stopReason = "end_turn"
		}
	}

	c.Writer.WriteString("event: message_delta\n")
	deltaData, _ := json.Marshal(MessageDeltaEvent{
		Type: "message_delta",
		Usage: MessageDeltaUsage{
			InputTokens:                 state.InputTokens,
			OutputTokens:                state.OutputTokens,
			CacheCreationInputTokens:    0,
			CacheReadInputTokens:        0,
			ClaudeCacheCreation5MTokens: 0,
			ClaudeCacheCreation1HTokens: 0,
		},
		Delta: MessageDeltaContent{
			StopReason: stopReason,
		},
	})
	c.Writer.WriteString("data: " + string(deltaData) + "\n\n")
	logClientSSE("message_delta", deltaData)

	c.Writer.WriteString("event: message_stop\n")
	c.Writer.WriteString("data: {\"type\":\"message_stop\"}\n\n")
	logClientSSE("message_stop", []byte(`{"type":"message_stop"}`))

	state.SentMessageStop = true
}

//nolint:errcheck
func (a *ClaudeToOpenAIAdaptor) stopOpenBlocks(c *gin.Context, state *ClaudeStreamState) {
	switch state.LastMessageType {
	case LastMessageTypeThinking:
		c.Writer.WriteString("event: content_block_stop\n")
		c.Writer.WriteString(fmt.Sprintf("data: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", state.Index))
	case LastMessageTypeText:
		c.Writer.WriteString("event: content_block_stop\n")
		c.Writer.WriteString(fmt.Sprintf("data: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", state.Index))
	case LastMessageTypeTools:
		for i := state.ToolCallBaseIndex; i <= state.ToolCallBaseIndex+state.ToolCallMaxOffset; i++ {
			c.Writer.WriteString("event: content_block_stop\n")
			c.Writer.WriteString(fmt.Sprintf("data: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", i))
		}
	}
}

func (a *ClaudeToOpenAIAdaptor) stopOpenBlocksAndAdvance(c *gin.Context, state *ClaudeStreamState) {
	if state.LastMessageType == LastMessageTypeNone {
		return
	}

	a.stopOpenBlocks(c, state)

	switch state.LastMessageType {
	case LastMessageTypeTools:
		state.Index = state.ToolCallBaseIndex + state.ToolCallMaxOffset + 1
		state.ToolCallBaseIndex = 0
		state.ToolCallMaxOffset = 0
	default:
		state.Index++
	}

	state.LastMessageType = LastMessageTypeNone
}

//nolint:errcheck
func (a *ClaudeToOpenAIAdaptor) openaiSseToClaudeWithState(c *gin.Context, sseEvent map[string]any, state *ClaudeStreamState) {
	if state.MessageID == "" {
		if id, ok := sseEvent["id"].(string); ok {
			state.MessageID = id
		}
	}
	if state.Model == "" {
		if m, ok := sseEvent["model"].(string); ok {
			state.Model = m
		}
	}

	if usage, ok := sseEvent["usage"].(map[string]any); ok {
		if pt, ok := usage["prompt_tokens"].(float64); ok {
			state.InputTokens = int(pt)
		}
		if ct, ok := usage["completion_tokens"].(float64); ok {
			state.OutputTokens = int(ct)
		}
	}

	choices, ok := sseEvent["choices"].([]any)
	if !ok || len(choices) == 0 {
		if usage, ok := sseEvent["usage"].(map[string]any); ok && state.SentMessageStart {
			if pt, ok := usage["prompt_tokens"].(float64); ok {
				state.InputTokens = int(pt)
			}
			if ct, ok := usage["completion_tokens"].(float64); ok {
				state.OutputTokens = int(ct)
			}
		}
		return
	}

	choice, ok := choices[0].(map[string]any)
	if !ok {
		return
	}
	delta, _ := choice["delta"].(map[string]any)
	finishReason, _ := choice["finish_reason"].(string)

	if !state.SentMessageStart {
		state.SentMessageStart = true

		c.Writer.WriteString("event: message_start\n")
		msg, _ := json.Marshal(MessageStartEvent{
			Type: "message_start",
			Message: MessageData{
				Type:    "message",
				Role:    "assistant",
				ID:      state.MessageID,
				Model:   state.Model,
				Content: []any{},
				Usage: MessageUsage{
					InputTokens:                 state.InputTokens,
					CacheCreationInputTokens:    0,
					CacheReadInputTokens:        0,
					OutputTokens:                0,
					ClaudeCacheCreation5MTokens: 0,
					ClaudeCacheCreation1HTokens: 0,
				},
			},
		})
		c.Writer.WriteString("data: " + string(msg) + "\n\n")
		logClientSSE("message_start", msg)
	}

	if delta != nil {
		if toolCalls, ok := delta["tool_calls"].([]any); ok && len(toolCalls) > 0 {
			a.handleToolCalls(c, toolCalls, state)
		}
		if reasoning, ok := delta["reasoning"].(string); ok && reasoning != "" {
			a.handleThinkingContent(c, reasoning, state)
		} else if reasoning, ok := delta["reasoning_content"].(string); ok && reasoning != "" {
			a.handleThinkingContent(c, reasoning, state)
		}
		if text, ok := delta["content"].(string); ok && text != "" {
			a.handleTextContent(c, text, state)
		}
	}

	if finishReason != "" && !state.SentMessageStop {
		state.SentMessageStop = true
		stopReason := mapStopReasonFromFinish(finishReason)
		state.StopReason = stopReason

		a.flushPendingText(c, state)
		a.stopOpenBlocks(c, state)

		c.Writer.WriteString("event: message_delta\n")
		deltaData, _ := json.Marshal(MessageDeltaEvent{
			Type: "message_delta",
			Usage: MessageDeltaUsage{
				InputTokens:                 state.InputTokens,
				OutputTokens:                state.OutputTokens,
				CacheCreationInputTokens:    0,
				CacheReadInputTokens:        0,
				ClaudeCacheCreation5MTokens: 0,
				ClaudeCacheCreation1HTokens: 0,
			},
			Delta: MessageDeltaContent{
				StopReason: stopReason,
			},
		})
		c.Writer.WriteString("data: " + string(deltaData) + "\n\n")

		c.Writer.WriteString("event: message_stop\n")
		c.Writer.WriteString("data: {\"type\":\"message_stop\"}\n\n")
	}
}

//nolint:errcheck
func (a *ClaudeToOpenAIAdaptor) handleToolCalls(c *gin.Context, toolCalls []any, state *ClaudeStreamState) {
	a.flushPendingText(c, state)
	if state.LastMessageType != LastMessageTypeTools {
		a.stopOpenBlocksAndAdvance(c, state)
		state.ToolCallBaseIndex = state.Index
		state.ToolCallMaxOffset = 0
		state.LastMessageType = LastMessageTypeTools
	}

	for i, tc := range toolCalls {
		toolCall, ok := tc.(map[string]any)
		if !ok {
			continue
		}

		offset := i
		if idx, ok := toolCall["index"].(float64); ok {
			offset = int(idx)
		}

		if offset > state.ToolCallMaxOffset {
			state.ToolCallMaxOffset = offset
		}

		blockIndex := state.ToolCallBaseIndex + offset

		toolID, _ := toolCall["id"].(string)
		funcMap, _ := toolCall["function"].(map[string]any)
		funcName, _ := funcMap["name"].(string)
		funcArgs, _ := funcMap["arguments"].(string)

		if _, exists := state.ToolBlocks[blockIndex]; !exists && (toolID != "" || funcName != "") {
			c.Writer.WriteString("event: content_block_start\n")
			blockData, _ := json.Marshal(ContentBlockStartEvent{
				Type:  "content_block_start",
				Index: blockIndex,
				ContentBlock: ToolUseContentBlock{
					Type:  "tool_use",
					ID:    toolID,
					Name:  funcName,
					Input: map[string]any{},
				},
			})
			c.Writer.WriteString("data: " + string(blockData) + "\n\n")

			state.ToolBlocks[blockIndex] = &ToolBlockState{
				Index:     blockIndex,
				ID:        toolID,
				Name:      funcName,
				Started:   true,
				Arguments: "",
			}
		}

		if funcArgs != "" {
			c.Writer.WriteString("event: content_block_delta\n")
			deltaData, _ := json.Marshal(ContentBlockDeltaEvent{
				Type:  "content_block_delta",
				Index: blockIndex,
				Delta: InputJSONDelta{
					Type:        "input_json_delta",
					PartialJSON: funcArgs,
				},
			})
			c.Writer.WriteString("data: " + string(deltaData) + "\n\n")
		}
	}

	state.Index = state.ToolCallBaseIndex + state.ToolCallMaxOffset
}

//nolint:errcheck
func (a *ClaudeToOpenAIAdaptor) handleThinkingContent(c *gin.Context, content string, state *ClaudeStreamState) {
	a.flushPendingText(c, state)
	if state.LastMessageType != LastMessageTypeThinking {
		a.stopOpenBlocksAndAdvance(c, state)

		c.Writer.WriteString("event: content_block_start\n")
		blockData, _ := json.Marshal(ContentBlockStartEvent{
			Type:  "content_block_start",
			Index: state.Index,
			ContentBlock: ThinkingContentBlock{
				Type:     "thinking",
				Thinking: "",
			},
		})
		c.Writer.WriteString("data: " + string(blockData) + "\n\n")

		state.LastMessageType = LastMessageTypeThinking
		state.SentThinkingStart = true
	}

	c.Writer.WriteString("event: content_block_delta\n")
	deltaData, _ := json.Marshal(ContentBlockDeltaEvent{
		Type:  "content_block_delta",
		Index: state.Index,
		Delta: ThinkingDelta{
			Type:     "thinking_delta",
			Thinking: content,
		},
	})
	c.Writer.WriteString("data: " + string(deltaData) + "\n\n")
}

func (a *ClaudeToOpenAIAdaptor) handleTextContent(c *gin.Context, text string, state *ClaudeStreamState) {
	if text == "" {
		return
	}
	state.PendingText += text
	a.processTextBuffer(c, state, false)
}

// flushPendingText emits any buffered text such as a partial <think> tag at
// stream end or before switching to another content type.
func (a *ClaudeToOpenAIAdaptor) flushPendingText(c *gin.Context, state *ClaudeStreamState) {
	if state.PendingText != "" {
		a.processTextBuffer(c, state, true)
	}
	state.InThinkTag = false
}

// processTextBuffer consumes buffered text, handling <think>/<thinking> blocks
// even when the opening or closing tag is split across streaming chunks.
func (a *ClaudeToOpenAIAdaptor) processTextBuffer(c *gin.Context, state *ClaudeStreamState, flush bool) {
	openers := []string{"<think>", "<thinking>"}
	closers := []string{"</think>", "</thinking>"}
	for {
		buf := state.PendingText
		if buf == "" {
			return
		}
		if state.InThinkTag {
			if idx, closerLen := indexClosingTag(buf, closers); idx >= 0 {
				if idx > 0 {
					a.emitThinkingDelta(c, buf[:idx], state)
				}
				state.PendingText = buf[idx+closerLen:]
				state.InThinkTag = false
				a.stopOpenBlocksAndAdvance(c, state)
				continue
			}
			if !flush {
				hold := partialSuffixLen(buf, closers)
				if emitLen := len(buf) - hold; emitLen > 0 {
					a.emitThinkingDelta(c, buf[:emitLen], state)
					state.PendingText = buf[emitLen:]
				}
				return
			}
			a.emitThinkingDelta(c, buf, state)
			state.PendingText = ""
			return
		}

		lead := leadingNewlines(buf)
		rest := buf[lead:]
		if openerLen := matchedOpenerLen(rest, openers); openerLen > 0 {
			state.InThinkTag = true
			state.PendingText = rest[openerLen:]
			continue
		}
		if !flush {
			if rest == "" || isPrefixOfAny(rest, openers) {
				return
			}
		}
		a.emitTextDelta(c, buf, state)
		state.PendingText = ""
	}
}

func leadingNewlines(s string) int {
	i := 0
	for i < len(s) && (s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

func matchedOpenerLen(s string, openers []string) int {
	for _, opener := range openers {
		if strings.HasPrefix(s, opener) {
			return len(opener)
		}
	}
	return 0
}

func indexClosingTag(s string, closers []string) (int, int) {
	bestIdx, bestLen := -1, 0
	for _, closer := range closers {
		if idx := strings.Index(s, closer); idx >= 0 && (bestIdx == -1 || idx < bestIdx) {
			bestIdx, bestLen = idx, len(closer)
		}
	}
	return bestIdx, bestLen
}

// partialSuffixLen returns the length of the longest suffix of s that is a
// prefix of any target string, so it can be held until the next chunk arrives.
func partialSuffixLen(s string, targets []string) int {
	maxHold := 0
	for _, target := range targets {
		limit := len(target) - 1
		if limit > len(s) {
			limit = len(s)
		}
		for k := limit; k > maxHold; k-- {
			if strings.HasSuffix(s, target[:k]) {
				maxHold = k
				break
			}
		}
	}
	return maxHold
}

func isPrefixOfAny(s string, targets []string) bool {
	for _, target := range targets {
		if strings.HasPrefix(target, s) {
			return true
		}
	}
	return false
}

//nolint:errcheck
func (a *ClaudeToOpenAIAdaptor) emitThinkingDelta(c *gin.Context, content string, state *ClaudeStreamState) {
	if state.LastMessageType != LastMessageTypeThinking {
		a.stopOpenBlocksAndAdvance(c, state)

		c.Writer.WriteString("event: content_block_start\n")
		blockData, _ := json.Marshal(ContentBlockStartEvent{
			Type:  "content_block_start",
			Index: state.Index,
			ContentBlock: ThinkingContentBlock{
				Type:     "thinking",
				Thinking: "",
			},
		})
		c.Writer.WriteString("data: " + string(blockData) + "\n\n")
		logClientSSE("content_block_start", blockData)

		state.LastMessageType = LastMessageTypeThinking
		state.SentThinkingStart = true
	}

	c.Writer.WriteString("event: content_block_delta\n")
	deltaData, _ := json.Marshal(ContentBlockDeltaEvent{
		Type:  "content_block_delta",
		Index: state.Index,
		Delta: ThinkingDelta{
			Type:     "thinking_delta",
			Thinking: content,
		},
	})
	c.Writer.WriteString("data: " + string(deltaData) + "\n\n")
	logClientSSE("content_block_delta", deltaData)
}

//nolint:errcheck
func (a *ClaudeToOpenAIAdaptor) emitTextDelta(c *gin.Context, text string, state *ClaudeStreamState) {
	if state.LastMessageType == LastMessageTypeThinking || state.LastMessageType == LastMessageTypeTools {
		a.stopOpenBlocksAndAdvance(c, state)
	}

	if state.LastMessageType != LastMessageTypeText {
		c.Writer.WriteString("event: content_block_start\n")
		blockData, _ := json.Marshal(ContentBlockStartEvent{
			Type:  "content_block_start",
			Index: state.Index,
			ContentBlock: TextContentBlock{
				Type: "text",
				Text: "",
			},
		})
		c.Writer.WriteString("data: " + string(blockData) + "\n\n")
		logClientSSE("content_block_start", blockData)

		state.LastMessageType = LastMessageTypeText
		state.SentTextStart = true
	}

	c.Writer.WriteString("event: content_block_delta\n")
	deltaData, _ := json.Marshal(ContentBlockDeltaEvent{
		Type:  "content_block_delta",
		Index: state.Index,
		Delta: TextDelta{
			Type: "text_delta",
			Text: text,
		},
	})
	c.Writer.WriteString("data: " + string(deltaData) + "\n\n")
	logClientSSE("content_block_delta", deltaData)
}

func (a *ClaudeToOpenAIAdaptor) extractThinkingTags(text string, state *ClaudeStreamState) (thinking string, remaining string) {
	// Check for <think> tags (used by MiniMax and other models)
	if strings.HasPrefix(text, "<think>") {
		endTag := "</think>"
		if endIdx := strings.Index(text, endTag); endIdx > 0 {
			thinking = text[len("<think>"):endIdx]
			remaining = text[endIdx+len(endTag):]
			return thinking, remaining
		}
		thinking = text[len("<think>"):]
		remaining = ""
		return thinking, remaining
	}

	// Check for <thinking> tags
	if strings.HasPrefix(text, "<thinking>") {
		endTag := "</thinking>"
		if endIdx := strings.Index(text, endTag); endIdx > 0 {
			thinking = text[len("<thinking>"):endIdx]
			remaining = text[endIdx+len(endTag):]
			return thinking, remaining
		}
		thinking = text[len("<thinking>"):]
		remaining = ""
		return thinking, remaining
	}

	// Check for <think>\n or <think>\r\n prefix (some models add newline)
	trimmed := strings.TrimLeftFunc(text, func(r rune) bool {
		return r == '\n' || r == '\r'
	})
	if strings.HasPrefix(trimmed, "<think>") {
		prefix := text[:len(text)-len(trimmed)]
		endTag := "</think>"
		rest := trimmed[len("<think>"):]
		if endIdx := strings.Index(rest, endTag); endIdx > 0 {
			thinking = rest[:endIdx]
			remaining = prefix + rest[endIdx+len(endTag):]
			return thinking, remaining
		}
		thinking = rest
		remaining = prefix
		return thinking, remaining
	}

	remaining = text
	return "", remaining
}
