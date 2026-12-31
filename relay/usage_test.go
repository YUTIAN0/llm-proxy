package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/dto"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/metrics"
)

func TestApplyOpenAIUsage(t *testing.T) {
	var u TokenUsage
	applyOpenAIUsage(&u, map[string]any{
		"prompt_tokens":     float64(120),
		"completion_tokens": float64(60),
		"total_tokens":      float64(180),
		"prompt_tokens_details": map[string]any{
			"cached_tokens": float64(40),
		},
		"completion_tokens_details": map[string]any{
			"reasoning_tokens": float64(25),
		},
	})
	if u.InputTokens != 120 || u.OutputTokens != 60 || u.TotalTokens != 180 ||
		u.CacheReadTokens != 40 || u.ReasoningTokens != 25 || u.CacheCreationTokens != 0 {
		t.Fatalf("unexpected OpenAI usage: %+v", u)
	}

	// Responses-style input/output keys with details.
	var r TokenUsage
	applyOpenAIUsage(&r, map[string]any{
		"input_tokens":  float64(80),
		"output_tokens": float64(20),
		"input_tokens_details": map[string]any{
			"cached_tokens": float64(10),
		},
		"output_tokens_details": map[string]any{
			"reasoning_tokens": float64(5),
		},
	})
	if r.InputTokens != 80 || r.OutputTokens != 20 || r.TotalTokens != 100 ||
		r.CacheReadTokens != 10 || r.ReasoningTokens != 5 {
		t.Fatalf("unexpected Responses-style usage: %+v", r)
	}
}

func TestApplyClaudeUsageMergesStreamEvents(t *testing.T) {
	var u TokenUsage
	applyClaudeUsage(&u, map[string]any{
		"input_tokens":                float64(10),
		"cache_read_input_tokens":     float64(100),
		"cache_creation_input_tokens": float64(50),
		"cache_creation": map[string]any{
			"ephemeral_5m_input_tokens": float64(30),
			"ephemeral_1h_input_tokens": float64(20),
		},
		"output_tokens": float64(1),
	})
	if u.InputTokens != 160 || u.OutputTokens != 1 || u.TotalTokens != 161 ||
		u.CacheReadTokens != 100 || u.CacheCreationTokens != 50 ||
		u.CacheCreation5MTokens != 30 || u.CacheCreation1HTokens != 20 {
		t.Fatalf("unexpected message_start usage: %+v", u)
	}

	// message_delta usually only carries output_tokens; cache fields must survive.
	applyClaudeUsage(&u, map[string]any{"output_tokens": float64(25)})
	if u.InputTokens != 160 || u.OutputTokens != 25 || u.TotalTokens != 185 ||
		u.CacheReadTokens != 100 || u.CacheCreationTokens != 50 ||
		u.CacheCreation5MTokens != 30 || u.CacheCreation1HTokens != 20 {
		t.Fatalf("unexpected merged usage: %+v", u)
	}

	if got := claudeRawInput(&u); got != 10 {
		t.Fatalf("expected raw input_tokens 10, got %d", got)
	}
	m := claudeUsageMap(&u)
	if asInt(m["input_tokens"]) != 10 || asInt(m["cache_read_input_tokens"]) != 100 ||
		asInt(m["cache_creation_input_tokens"]) != 50 || asInt(m["output_tokens"]) != 25 ||
		asInt(m["claude_cache_creation_5_m_tokens"]) != 30 || asInt(m["claude_cache_creation_1_h_tokens"]) != 20 {
		t.Fatalf("unexpected claude usage map: %v", m)
	}
	msg := claudeMessageUsage(&u)
	if msg.InputTokens != 10 || msg.CacheReadInputTokens != 100 || msg.CacheCreationInputTokens != 50 ||
		msg.OutputTokens != 25 || msg.ClaudeCacheCreation5MTokens != 30 || msg.ClaudeCacheCreation1HTokens != 20 {
		t.Fatalf("unexpected Claude message usage: %+v", msg)
	}
}

func TestApplyClaudeUsageBreakdownFallback(t *testing.T) {
	var u TokenUsage
	applyClaudeUsage(&u, map[string]any{
		"input_tokens":  float64(5),
		"output_tokens": float64(7),
		"cache_creation": map[string]any{
			"ephemeral_5m_input_tokens": float64(3),
			"ephemeral_1h_input_tokens": float64(4),
		},
	})
	if u.CacheCreationTokens != 7 || u.InputTokens != 12 || u.OutputTokens != 7 || u.TotalTokens != 19 {
		t.Fatalf("unexpected breakdown fallback usage: %+v", u)
	}
}

func TestApplyGeminiUsage(t *testing.T) {
	var u TokenUsage
	applyGeminiUsage(&u, map[string]any{
		"promptTokenCount":        float64(100),
		"candidatesTokenCount":    float64(30),
		"thoughtsTokenCount":      float64(10),
		"cachedContentTokenCount": float64(60),
		"totalTokenCount":         float64(140),
	})
	if u.InputTokens != 100 || u.OutputTokens != 40 || u.TotalTokens != 140 ||
		u.ReasoningTokens != 10 || u.CacheReadTokens != 60 {
		t.Fatalf("unexpected Gemini usage: %+v", u)
	}
	meta := geminiUsageMetadataMap(&u)
	if asInt(meta["promptTokenCount"]) != 100 || asInt(meta["candidatesTokenCount"]) != 30 ||
		asInt(meta["thoughtsTokenCount"]) != 10 || asInt(meta["cachedContentTokenCount"]) != 60 ||
		asInt(meta["totalTokenCount"]) != 140 {
		t.Fatalf("unexpected Gemini usageMetadata: %v", meta)
	}
}

func TestFineGrainedTokenDetails(t *testing.T) {
	var u TokenUsage
	applyOpenAIUsage(&u, map[string]any{
		"prompt_tokens":     float64(100),
		"completion_tokens": float64(50),
		"total_tokens":      float64(150),
		"prompt_tokens_details": map[string]any{
			"cached_tokens": float64(20),
			"audio_tokens":  float64(5),
			"image_tokens":  float64(6),
			"text_tokens":   float64(69),
		},
		"completion_tokens_details": map[string]any{
			"reasoning_tokens":           float64(10),
			"audio_tokens":               float64(2),
			"text_tokens":                float64(38),
			"accepted_prediction_tokens": float64(7),
			"rejected_prediction_tokens": float64(3),
		},
	})
	if u.InputAudioTokens != 5 || u.InputImageTokens != 6 || u.InputTextTokens != 69 ||
		u.OutputAudioTokens != 2 || u.OutputTextTokens != 38 ||
		u.AcceptedPredictionTokens != 7 || u.RejectedPredictionTokens != 3 {
		t.Fatalf("unexpected fine-grained OpenAI usage: %+v", u)
	}
	m := openAIUsageMap(&u)
	pd, _ := m["prompt_tokens_details"].(map[string]any)
	if asInt(pd["cached_tokens"]) != 20 || asInt(pd["audio_tokens"]) != 5 ||
		asInt(pd["image_tokens"]) != 6 || asInt(pd["text_tokens"]) != 69 {
		t.Fatalf("unexpected OpenAI prompt details map: %v", pd)
	}
	cd, _ := m["completion_tokens_details"].(map[string]any)
	if asInt(cd["reasoning_tokens"]) != 10 || asInt(cd["audio_tokens"]) != 2 ||
		asInt(cd["text_tokens"]) != 38 || asInt(cd["accepted_prediction_tokens"]) != 7 ||
		asInt(cd["rejected_prediction_tokens"]) != 3 {
		t.Fatalf("unexpected OpenAI completion details map: %v", cd)
	}

	ru := responsesUsageFromTokenUsage(&u)
	if ru == nil || ru.InputTokensDetails == nil || ru.OutputTokensDetails == nil {
		t.Fatalf("missing typed Responses details: %+v", ru)
	}
	if ru.InputTokensDetails.CachedTokens != 20 || ru.InputTokensDetails.AudioTokens != 5 ||
		ru.InputTokensDetails.ImageTokens != 6 || ru.InputTokensDetails.TextTokens != 69 ||
		ru.OutputTokensDetails.ReasoningTokens != 10 || ru.OutputTokensDetails.AudioTokens != 2 ||
		ru.OutputTokensDetails.TextTokens != 38 || ru.OutputTokensDetails.AcceptedPredictionTokens != 7 ||
		ru.OutputTokensDetails.RejectedPredictionTokens != 3 {
		t.Fatalf("unexpected typed Responses details: %+v / %+v", ru.InputTokensDetails, ru.OutputTokensDetails)
	}

	var typed TokenUsage
	applyResponsesUsage(&typed, ru)
	if typed.InputAudioTokens != 5 || typed.InputImageTokens != 6 || typed.InputTextTokens != 69 ||
		typed.OutputAudioTokens != 2 || typed.OutputTextTokens != 38 ||
		typed.AcceptedPredictionTokens != 7 || typed.RejectedPredictionTokens != 3 {
		t.Fatalf("typed Responses usage lost fine-grained fields: %+v", typed)
	}
}

func TestGeminiFineGrainedTokenDetails(t *testing.T) {
	var u TokenUsage
	applyGeminiUsage(&u, map[string]any{
		"promptTokenCount":        float64(100),
		"candidatesTokenCount":    float64(30),
		"thoughtsTokenCount":      float64(10),
		"cachedContentTokenCount": float64(60),
		"toolUsePromptTokenCount": float64(7),
		"totalTokenCount":         float64(147),
		"cacheTokensDetails": []any{
			map[string]any{"modality": "TEXT", "tokenCount": float64(50)},
			map[string]any{"modality": "IMAGE", "tokenCount": float64(10)},
		},
		"thoughtsTokensDetails": []any{
			map[string]any{"modality": "TEXT", "tokenCount": float64(10)},
		},
	})
	if u.ToolUsePromptTokens != 7 || u.CacheTokensDetails["TEXT"] != 50 ||
		u.CacheTokensDetails["IMAGE"] != 10 || u.ThoughtsTokensDetails["TEXT"] != 10 {
		t.Fatalf("unexpected Gemini fine-grained usage: %+v", u)
	}
	meta := geminiUsageMetadataMap(&u)
	if asInt(meta["toolUsePromptTokenCount"]) != 7 {
		t.Fatalf("toolUsePromptTokenCount missing: %v", meta)
	}
	cacheList, _ := meta["cacheTokensDetails"].([]any)
	if len(cacheList) != 2 {
		t.Fatalf("cacheTokensDetails missing: %v", meta)
	}
	first, _ := cacheList[0].(map[string]any)
	if first["modality"] != "IMAGE" || asInt(first["tokenCount"]) != 10 {
		t.Fatalf("cacheTokensDetails not preserved/sorted: %v", cacheList)
	}
	thoughtsList, _ := meta["thoughtsTokensDetails"].([]any)
	if len(thoughtsList) != 1 {
		t.Fatalf("thoughtsTokensDetails missing: %v", meta)
	}
}

func TestApplyResponsesUsage(t *testing.T) {
	var u TokenUsage
	applyResponsesUsage(&u, &dto.ResponsesUsage{
		InputTokens:  90,
		OutputTokens: 30,
		InputTokensDetails: &dto.ResponsesTokenDetails{
			CachedTokens: 45,
		},
		OutputTokensDetails: &dto.ResponsesTokenDetails{
			ReasoningTokens: 12,
		},
	})
	if u.InputTokens != 90 || u.OutputTokens != 30 || u.TotalTokens != 120 ||
		u.CacheReadTokens != 45 || u.ReasoningTokens != 12 {
		t.Fatalf("unexpected Responses usage: %+v", u)
	}
}

func TestUsageConversionPreservesCacheAndReasoning(t *testing.T) {
	// Chat Completions -> Responses.
	chatResp := map[string]any{
		"id": "chatcmpl-1",
		"choices": []any{
			map[string]any{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": "hi",
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     float64(100),
			"completion_tokens": float64(50),
			"total_tokens":      float64(150),
			"prompt_tokens_details": map[string]any{
				"cached_tokens": float64(40),
			},
			"completion_tokens_details": map[string]any{
				"reasoning_tokens": float64(20),
			},
		},
	}
	resp, err := ChatResponseToResponsesResponse(chatResp, "m")
	if err != nil {
		t.Fatalf("ChatResponseToResponsesResponse: %v", err)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 50 ||
		resp.Usage.TotalTokens != 150 || resp.Usage.InputTokensDetails == nil ||
		resp.Usage.InputTokensDetails.CachedTokens != 40 || resp.Usage.OutputTokensDetails == nil ||
		resp.Usage.OutputTokensDetails.ReasoningTokens != 20 {
		t.Fatalf("unexpected Responses usage: %+v", resp.Usage)
	}

	// Chat Completions -> Responses/compact.
	compact, err := ChatResponseToCompactResponse(chatResp, "m")
	if err != nil {
		t.Fatalf("ChatResponseToCompactResponse: %v", err)
	}
	if compact.Usage == nil || compact.Usage.InputTokensDetails == nil ||
		compact.Usage.InputTokensDetails.CachedTokens != 40 || compact.Usage.OutputTokensDetails == nil ||
		compact.Usage.OutputTokensDetails.ReasoningTokens != 20 {
		t.Fatalf("unexpected compact usage: %+v", compact.Usage)
	}

	// Claude -> Responses: normalized input includes cache tokens, cached snapshot exposed.
	claudeResp := map[string]any{
		"id": "msg_1",
		"content": []any{
			map[string]any{"type": "text", "text": "hi"},
		},
		"usage": map[string]any{
			"input_tokens":                float64(10),
			"output_tokens":               float64(25),
			"cache_read_input_tokens":     float64(100),
			"cache_creation_input_tokens": float64(50),
		},
	}
	cresp, err := ClaudeToResponsesResponse(claudeResp, "claude-x")
	if err != nil {
		t.Fatalf("ClaudeToResponsesResponse: %v", err)
	}
	if cresp.Usage == nil || cresp.Usage.InputTokens != 160 || cresp.Usage.OutputTokens != 25 ||
		cresp.Usage.TotalTokens != 185 || cresp.Usage.InputTokensDetails == nil ||
		cresp.Usage.InputTokensDetails.CachedTokens != 100 {
		t.Fatalf("unexpected Claude->Responses usage: %+v", cresp.Usage)
	}

	// Responses -> Chat.
	chat := ResponsesResponseToChatResponse(&dto.OpenAIResponsesResponse{
		ID:    "resp_1",
		Model: "m",
		Usage: &dto.ResponsesUsage{
			InputTokens:  90,
			OutputTokens: 30,
			TotalTokens:  120,
			InputTokensDetails: &dto.ResponsesTokenDetails{
				CachedTokens: 45,
			},
			OutputTokensDetails: &dto.ResponsesTokenDetails{
				ReasoningTokens: 12,
			},
		},
	}, "m")
	chatUsage, _ := chat["usage"].(map[string]any)
	if asInt(chatUsage["prompt_tokens"]) != 90 || asInt(chatUsage["completion_tokens"]) != 30 ||
		asInt(chatUsage["total_tokens"]) != 120 {
		t.Fatalf("unexpected Responses->Chat usage: %v", chatUsage)
	}
	if details, _ := chatUsage["prompt_tokens_details"].(map[string]any); asInt(details["cached_tokens"]) != 45 {
		t.Fatalf("Responses->Chat missing cached details: %v", chatUsage)
	}
	if details, _ := chatUsage["completion_tokens_details"].(map[string]any); asInt(details["reasoning_tokens"]) != 12 {
		t.Fatalf("Responses->Chat missing reasoning details: %v", chatUsage)
	}
}

func TestGeminiAndClaudeAdaptorUsageMapping(t *testing.T) {
	gemini := ResponseGeminiChat2OpenAI(map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"parts": []any{map[string]any{"text": "hi"}},
				},
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":        float64(100),
			"candidatesTokenCount":    float64(30),
			"thoughtsTokenCount":      float64(10),
			"cachedContentTokenCount": float64(60),
			"totalTokenCount":         float64(140),
		},
	}, "gemini-x")
	usage, _ := gemini["usage"].(map[string]any)
	if asInt(usage["prompt_tokens"]) != 100 || asInt(usage["completion_tokens"]) != 40 ||
		asInt(usage["total_tokens"]) != 140 {
		t.Fatalf("unexpected Gemini->OpenAI usage: %v", usage)
	}
	if details, _ := usage["prompt_tokens_details"].(map[string]any); asInt(details["cached_tokens"]) != 60 {
		t.Fatalf("Gemini->OpenAI missing cached details: %v", usage)
	}
	if details, _ := usage["completion_tokens_details"].(map[string]any); asInt(details["reasoning_tokens"]) != 10 {
		t.Fatalf("Gemini->OpenAI missing reasoning details: %v", usage)
	}

	streamChunk, _ := StreamResponseGeminiChat2OpenAI(map[string]any{
		"candidates": []any{
			map[string]any{"finishReason": "STOP"},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":        float64(100),
			"candidatesTokenCount":    float64(30),
			"thoughtsTokenCount":      float64(10),
			"cachedContentTokenCount": float64(60),
			"totalTokenCount":         float64(140),
		},
	})
	streamUsage, _ := streamChunk["usage"].(map[string]any)
	if asInt(streamUsage["prompt_tokens"]) != 100 || asInt(streamUsage["completion_tokens"]) != 40 ||
		asInt(streamUsage["total_tokens"]) != 140 {
		t.Fatalf("unexpected Gemini stream usage: %v", streamUsage)
	}

	claudeAdaptor := &ClaudeToOpenAIAdaptor{}
	claude := claudeAdaptor.convertOpenAIToClaude([]byte(`{
		"id":"chatcmpl-1",
		"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],
		"usage":{
			"prompt_tokens":100,
			"completion_tokens":50,
			"total_tokens":150,
			"prompt_tokens_details":{"cached_tokens":40},
			"completion_tokens_details":{"reasoning_tokens":20}
		}
	}`), "claude-x")
	claudeUsage, _ := claude["usage"].(map[string]any)
	if asInt(claudeUsage["input_tokens"]) != 60 || asInt(claudeUsage["output_tokens"]) != 50 ||
		asInt(claudeUsage["cache_read_input_tokens"]) != 40 {
		t.Fatalf("unexpected OpenAI->Claude usage: %v", claudeUsage)
	}

	geminiAdaptor := &GeminiToOpenAIAdaptor{}
	toGemini := geminiAdaptor.convertOpenAIToGemini(map[string]any{
		"choices": []any{
			map[string]any{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "hi"},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     float64(100),
			"completion_tokens": float64(50),
			"total_tokens":      float64(150),
			"prompt_tokens_details": map[string]any{
				"cached_tokens": float64(40),
			},
			"completion_tokens_details": map[string]any{
				"reasoning_tokens": float64(20),
			},
		},
	}, "gemini-x")
	meta, _ := toGemini["usageMetadata"].(map[string]any)
	if asInt(meta["promptTokenCount"]) != 100 || asInt(meta["candidatesTokenCount"]) != 30 ||
		asInt(meta["thoughtsTokenCount"]) != 20 || asInt(meta["cachedContentTokenCount"]) != 40 ||
		asInt(meta["totalTokenCount"]) != 150 {
		t.Fatalf("unexpected OpenAI->Gemini usageMetadata: %v", meta)
	}
}

func TestStreamOpenAIToClaudeUsageDetails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"m","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		"",
		`data: {"id":"chatcmpl-1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":20}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(sse))}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	info := &RelayInfo{OriginModel: "m"}
	if err := (&ClaudeToOpenAIAdaptor{}).streamClaudeResponse(c, resp, info); err != nil {
		t.Fatalf("streamClaudeResponse: %v", err)
	}
	if info.InputTokens != 100 || info.OutputTokens != 50 || info.TotalTokens != 150 ||
		info.CacheReadTokens != 40 || info.ReasoningTokens != 20 {
		t.Fatalf("unexpected streamed info usage: %+v", info.TokenUsage)
	}
	out := w.Body.String()
	for _, want := range []string{
		`"input_tokens":60`,
		`"cache_read_input_tokens":40`,
		`"output_tokens":50`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Claude SSE missing %q:\n%s", want, out)
		}
	}
}

func TestStreamResponsesToClaudeUsageDetails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":100,"cache_creation_input_tokens":50,"cache_creation":{"ephemeral_5m_input_tokens":30,"ephemeral_1h_input_tokens":20}}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","usage":{"output_tokens":25}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(sse))}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	info := &RelayInfo{OriginModel: "claude-x"}
	if err := (&ResponsesToClaudeAdaptor{}).streamClaudeToResponses(c, resp, info); err != nil {
		t.Fatalf("streamClaudeToResponses: %v", err)
	}
	if info.InputTokens != 160 || info.OutputTokens != 25 || info.TotalTokens != 185 ||
		info.CacheReadTokens != 100 || info.CacheCreationTokens != 50 ||
		info.CacheCreation5MTokens != 30 || info.CacheCreation1HTokens != 20 {
		t.Fatalf("unexpected streamed info usage: %+v", info.TokenUsage)
	}

	var completed map[string]any
	for _, ev := range parseSSEJSONEvents(t, w.Body.String()) {
		if ev["type"] == "response.completed" {
			completed = ev
		}
	}
	if completed == nil {
		t.Fatal("missing response.completed event")
	}
	respObj, _ := completed["response"].(map[string]any)
	usage, _ := respObj["usage"].(map[string]any)
	if asInt(usage["input_tokens"]) != 160 || asInt(usage["output_tokens"]) != 25 ||
		asInt(usage["total_tokens"]) != 185 {
		t.Fatalf("unexpected response.completed usage: %v", usage)
	}
	if details, _ := usage["input_tokens_details"].(map[string]any); asInt(details["cached_tokens"]) != 100 {
		t.Fatalf("response.completed missing cached details: %v", usage)
	}
}

func TestStreamChatToResponsesUsageDetails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"m","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		"",
		`data: {"id":"chatcmpl-1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":20}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(sse))}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	info := &RelayInfo{OriginModel: "m", StartTime: time.Now()}
	if err := (&ResponsesAdaptor{}).streamChatToResponses(c, resp, info); err != nil {
		t.Fatalf("streamChatToResponses: %v", err)
	}
	if info.InputTokens != 100 || info.OutputTokens != 50 || info.TotalTokens != 150 ||
		info.CacheReadTokens != 40 || info.ReasoningTokens != 20 {
		t.Fatalf("unexpected streamed info usage: %+v", info.TokenUsage)
	}
	var completed map[string]any
	for _, ev := range parseSSEJSONEvents(t, w.Body.String()) {
		if ev["type"] == "response.completed" {
			completed = ev
		}
	}
	if completed == nil {
		t.Fatal("missing response.completed event")
	}
	respObj, _ := completed["response"].(map[string]any)
	usage, _ := respObj["usage"].(map[string]any)
	if asInt(usage["input_tokens"]) != 100 || asInt(usage["output_tokens"]) != 50 ||
		asInt(usage["total_tokens"]) != 150 {
		t.Fatalf("unexpected response.completed usage: %v", usage)
	}
	if details, _ := usage["input_tokens_details"].(map[string]any); asInt(details["cached_tokens"]) != 40 {
		t.Fatalf("response.completed missing cached details: %v", usage)
	}
	if details, _ := usage["output_tokens_details"].(map[string]any); asInt(details["reasoning_tokens"]) != 20 {
		t.Fatalf("response.completed missing reasoning details: %v", usage)
	}
}

func TestFeature_CacheUsageRecordedEndToEnd(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":20}}}`))
	}))
	defer stub.Close()

	cfg := &config.Config{
		DefaultChannel: "a",
		Channels:       []config.ChannelConfig{{Name: "a", BaseURL: stub.URL, Format: "openai", Models: []string{"m"}}},
	}
	router := setupFeatureRouter(t, cfg)
	channel.InitStats(config.StatsConfig{Enabled: true})
	t.Cleanup(channel.StopStats)
	metrics.Reset()
	t.Cleanup(metrics.Reset)

	w := doFeatureRequest(router, "POST", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"cached_tokens":40`) || !strings.Contains(w.Body.String(), `"reasoning_tokens":20`) {
		t.Errorf("response usage details missing: %s", w.Body.String())
	}

	snap := metrics.GetSnapshot()
	if snap.TokensIn != 100 || snap.TokensOut != 50 || snap.TokensCacheRead != 40 ||
		snap.TokensCacheCreation != 0 || snap.TokensReasoning != 20 {
		t.Errorf("unexpected metrics snapshot: %+v", snap)
	}
	stats := channel.StatsSnapshot()
	keys, _ := stats["keys"].([]map[string]any)
	if len(keys) != 1 {
		t.Fatalf("expected 1 stats key, got %v", stats)
	}
	if keys[0]["input_tokens"] != int64(100) || keys[0]["output_tokens"] != int64(50) ||
		keys[0]["cache_read_tokens"] != int64(40) || keys[0]["cache_creation_tokens"] != int64(0) ||
		keys[0]["reasoning_tokens"] != int64(20) {
		t.Errorf("unexpected channel stats: %v", keys[0])
	}
}

func TestStreamErrorRecordsChannelStats(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer stub.Close()

	cfg := &config.Config{
		DefaultChannel: "a",
		Channels:       []config.ChannelConfig{{Name: "a", BaseURL: stub.URL, Format: "openai", Models: []string{"m"}}},
	}
	router := setupFeatureRouter(t, cfg)
	channel.InitStats(config.StatsConfig{Enabled: true})
	t.Cleanup(channel.StopStats)

	_ = doFeatureRequest(router, "POST", "/v1/chat/completions", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`, "")
	stats := channel.StatsSnapshot()
	keys, _ := stats["keys"].([]map[string]any)
	if len(keys) != 1 || keys[0]["requests"] != int64(1) {
		t.Fatalf("expected stats recorded for failed stream, got %v", stats)
	}
}

func TestRequestLogFormatLabels(t *testing.T) {
	cases := []struct {
		clientFormat   string
		adaptor        Adaptor
		upstreamFormat string
		want           string
	}{
		{"", &OpenAIAdaptor{}, "openai", "OpenAI Compatible->OpenAI Compatible"},
		{"responses", &ResponsesAdaptor{}, "openai", "OpenAI Responses->OpenAI Compatible"},
		{"responses", &ResponsesPassthroughAdaptor{}, "responses", "OpenAI Responses->OpenAI Responses"},
		{"responses", &ResponsesToClaudeAdaptor{}, "claude", "OpenAI Responses->Claude Messages"},
		{"responses_compact", &ResponsesCompactAdaptor{}, "openai", "OpenAI Responses Compact->OpenAI Compatible"},
		{"responses_compact", &ResponsesCompactAdaptor{}, "responses_compact", "OpenAI Responses Compact->OpenAI Responses Compact"},
		{"claude", &ClaudeToOpenAIAdaptor{}, "openai", "Claude Messages->OpenAI Compatible"},
		{"gemini_to_openai", &GeminiToOpenAIAdaptor{}, "openai", "Google Gemini->OpenAI Compatible"},
		{"", &OpenAIToGeminiAdaptor{}, "gemini", "OpenAI Compatible->Google Gemini"},
	}
	for _, tc := range cases {
		info := &RelayInfo{Format: tc.clientFormat, UpstreamFormat: tc.upstreamFormat}
		got := clientFormatLabel(info.Format) + "->" + upstreamFormatLabel(resolveUpstreamFormat(info, tc.adaptor))
		if got != tc.want {
			t.Errorf("format label for %q/%T = %q, want %q", tc.clientFormat, tc.adaptor, got, tc.want)
		}
	}
}

func TestWriteAuditLogIncludesMetadataAndFineDetails(t *testing.T) {
	auditFile := t.TempDir() + "/audit.jsonl"
	old := currentConfig()
	SetConfig(&config.Config{Log: config.LogConfig{AuditFile: auditFile}})
	t.Cleanup(func() { SetConfig(old) })

	info := &RelayInfo{
		RequestID:        "req-audit",
		Endpoint:         "/v1/responses",
		Method:           "POST",
		Format:           "responses",
		UpstreamFormat:   "openai",
		ClientIP:         "203.0.113.9",
		UserAgent:        "test-agent/1.0",
		ClientAPIKeyName: "alice",
		ChannelName:      "primary",
		OriginModel:      "m",
		UpstreamModel:    "up",
		TokenUsage: TokenUsage{
			InputTokens:              160,
			OutputTokens:             40,
			TotalTokens:              200,
			CacheReadTokens:          100,
			CacheCreationTokens:      50,
			ReasoningTokens:          12,
			InputAudioTokens:         5,
			InputImageTokens:         6,
			InputTextTokens:          149,
			OutputAudioTokens:        2,
			OutputTextTokens:         38,
			AcceptedPredictionTokens: 7,
			RejectedPredictionTokens: 3,
			ToolUsePromptTokens:      4,
			CacheTokensDetails:       map[string]int{"TEXT": 80, "IMAGE": 20},
			ThoughtsTokensDetails:    map[string]int{"TEXT": 12},
		},
		RetryCount:        1,
		AttemptedChannels: []string{"primary", "backup"},
		UpstreamDuration:  70 * time.Millisecond,
		QueueDuration:     20 * time.Millisecond,
		UpstreamErrorType: "rate_limit_error",
		UpstreamErrorCode: "429",
		StartTime:         time.Now().Add(-100 * time.Millisecond),
	}
	writeAuditLog(info, &OpenAIAdaptor{}, http.StatusTooManyRequests, 100*time.Millisecond, fmt.Errorf("upstream returned 429"))

	entries, err := logger.ReadAuditFile(auditFile)
	if err != nil {
		t.Fatalf("ReadAuditFile: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 audit entry, got %d", len(entries))
	}
	e := entries[0]
	if e.Endpoint != "/v1/responses" || e.Method != "POST" || e.Format != "responses" ||
		e.UpstreamFormat != "openai" || e.ClientIP != "203.0.113.9" || e.UserAgent != "test-agent/1.0" {
		t.Errorf("audit metadata missing: %+v", e)
	}
	if e.RetryCount != 1 || len(e.AttemptedChannels) != 2 || e.AttemptedChannels[0] != "primary" ||
		e.AttemptedChannels[1] != "backup" {
		t.Errorf("audit retry fields mismatch: %+v", e)
	}
	if e.UpstreamDurationMS <= 0 || e.QueueDurationMS != 20 ||
		e.UpstreamErrorType != "rate_limit_error" || e.UpstreamErrorCode != "429" {
		t.Errorf("audit timing/error fields mismatch: %+v", e)
	}
	if e.InputAudioTokens != 5 || e.OutputTextTokens != 38 || e.AcceptedPredictionTokens != 7 ||
		e.RejectedPredictionTokens != 3 || e.ToolUsePromptTokens != 4 ||
		e.CacheTokensByModality["IMAGE"] != 20 || e.ThoughtsTokensByModality["TEXT"] != 12 {
		t.Errorf("audit fine-grained token fields mismatch: %+v", e)
	}
	if e.TotalTokens != 200 || e.CacheReadTokens != 100 || e.CacheCreationTokens != 50 || e.ReasoningTokens != 12 {
		t.Errorf("audit cache fields mismatch: %+v", e)
	}
}

func TestStreamOpenAIToClaudeUsageOnlyChunkAfterFinish(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"m","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		"",
		`data: {"id":"chatcmpl-1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"",
		`data: {"id":"chatcmpl-1","model":"m","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":20}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(sse))}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	info := &RelayInfo{OriginModel: "m"}
	if err := (&ClaudeToOpenAIAdaptor{}).streamClaudeResponse(c, resp, info); err != nil {
		t.Fatalf("streamClaudeResponse: %v", err)
	}
	events := parseSSEJSONEvents(t, w.Body.String())
	if len(events) < 2 || events[len(events)-2]["type"] != "message_delta" ||
		events[len(events)-1]["type"] != "message_stop" {
		t.Fatalf("expected message_delta followed by message_stop, got %v", events)
	}
	usage, _ := events[len(events)-2]["usage"].(map[string]any)
	if asInt(usage["input_tokens"]) != 60 || asInt(usage["cache_read_input_tokens"]) != 40 ||
		asInt(usage["output_tokens"]) != 50 {
		t.Fatalf("message_delta missing final usage: %v", usage)
	}
	if info.InputTokens != 100 || info.OutputTokens != 50 || info.TotalTokens != 150 ||
		info.CacheReadTokens != 40 || info.ReasoningTokens != 20 {
		t.Fatalf("unexpected info usage: %+v", info.TokenUsage)
	}
}

func TestStreamClaudeReadErrorPreservesUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sse := "data: {\"id\":\"x\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"id\":\"x\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50,\"total_tokens\":150,\"prompt_tokens_details\":{\"cached_tokens\":40},\"completion_tokens_details\":{\"reasoning_tokens\":20}}}\n\n"
	body := io.NopCloser(io.MultiReader(strings.NewReader(sse), iotest.ErrReader(io.ErrUnexpectedEOF)))
	resp := &http.Response{StatusCode: http.StatusOK, Body: body}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	info := &RelayInfo{OriginModel: "m"}
	if err := (&ClaudeToOpenAIAdaptor{}).streamClaudeResponse(c, resp, info); err == nil {
		t.Fatal("expected stream read error")
	}
	if info.InputTokens != 100 || info.OutputTokens != 50 || info.TotalTokens != 150 ||
		info.CacheReadTokens != 40 || info.ReasoningTokens != 20 {
		t.Fatalf("usage lost after read error: %+v", info.TokenUsage)
	}
	if !strings.Contains(w.Body.String(), "event: message_stop") {
		t.Errorf("expected clean stream end after finish_reason, got %s", w.Body.String())
	}
}

func TestResponsesFallbackFailureWritesFinalAudit(t *testing.T) {
	auditFile := t.TempDir() + "/audit.jsonl"
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/responses") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"type":"not_found_error","message":"responses unsupported"}}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"server_error","code":"overloaded","message":"busy"}}`))
	}))
	defer stub.Close()

	cfg := &config.Config{
		DefaultChannel: "probe-fail",
		Channels:       []config.ChannelConfig{{Name: "probe-fail", BaseURL: stub.URL, Format: "openai", Models: []string{"probe-fail-model"}}},
		Retry: config.RetryConfig{
			Enabled: true, MaxAttempts: 2, StatusCodes: []int{503},
			InitialBackoff: "1ms", MaxBackoff: "1ms", Multiplier: 1,
		},
		Log: config.LogConfig{AuditFile: auditFile},
	}
	router := setupFeatureRouter(t, cfg)
	w := doFeatureRequest(router, "POST", "/v1/responses",
		`{"model":"probe-fail-model","input":"hi"}`, "")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 after fallback failure, got %d: %s", w.Code, w.Body.String())
	}
	entries, err := logger.ReadAuditFile(auditFile)
	if err != nil {
		t.Fatalf("ReadAuditFile: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 final audit entry, got %d: %+v", len(entries), entries)
	}
	e := entries[0]
	if e.StatusCode != http.StatusBadGateway || e.Error == "" ||
		e.Endpoint != "/v1/responses" || e.Format != "responses" || e.UpstreamFormat != "openai" {
		t.Fatalf("unexpected final audit entry: %+v", e)
	}
}

func TestCompact503FallsBackToConversionSingleAudit(t *testing.T) {
	auditFile := t.TempDir() + "/audit.jsonl"
	var compactHits, chatHits atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/responses/compact"):
			compactHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"type":"server_error","message":"busy"}}`))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			chatHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(openAIChatResponse("compacted")))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer stub.Close()

	cfg := &config.Config{
		DefaultChannel: "compact-503",
		Channels:       []config.ChannelConfig{{Name: "compact-503", BaseURL: stub.URL, Format: "openai", Models: []string{"compact-503-model"}}},
		Retry: config.RetryConfig{
			Enabled: true, MaxAttempts: 2, StatusCodes: []int{503},
			InitialBackoff: "1ms", MaxBackoff: "1ms", Multiplier: 1,
		},
		Log: config.LogConfig{AuditFile: auditFile},
	}
	router := setupFeatureRouter(t, cfg)
	w := doFeatureRequest(router, "POST", "/v1/responses/compact",
		`{"model":"compact-503-model","input":"hello"}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected compact fallback 200, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"response.compaction"`) ||
		!strings.Contains(w.Body.String(), `"compacted"`) {
		t.Errorf("unexpected compact response: %s", w.Body.String())
	}
	if compactHits.Load() != 1 || chatHits.Load() != 1 {
		t.Errorf("expected 1 compact and 1 chat hit, got compact=%d chat=%d",
			compactHits.Load(), chatHits.Load())
	}
	entries, err := logger.ReadAuditFile(auditFile)
	if err != nil {
		t.Fatalf("ReadAuditFile: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 audit entry, got %d: %+v", len(entries), entries)
	}
	e := entries[0]
	if e.StatusCode != http.StatusOK || e.Endpoint != "/v1/responses/compact" ||
		e.Format != "responses_compact" || e.UpstreamFormat != "openai" {
		t.Fatalf("unexpected compact audit entry: %+v", e)
	}
}

func TestParseUpstreamErrorFieldsGeminiStatus(t *testing.T) {
	errType, errCode, message := parseUpstreamErrorFields(
		[]byte(`{"error":{"code":400,"message":"bad request","status":"INVALID_ARGUMENT"}}`))
	if errType != "INVALID_ARGUMENT" || errCode != "400" || message != "bad request" {
		t.Fatalf("unexpected parsed fields: type=%q code=%q message=%q", errType, errCode, message)
	}
	errType, errCode, _ = parseUpstreamErrorFields(
		[]byte(`{"error":{"type":"invalid_request_error","code":"bad_param","message":"x"}}`))
	if errType != "invalid_request_error" || errCode != "bad_param" {
		t.Fatalf("type should take precedence over status: type=%q code=%q", errType, errCode)
	}
}
