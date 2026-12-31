package metrics

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMetricsHandlerExposition(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	IncInFlight()
	defer DecInFlight()
	ObserveRequest("/v1/chat/completions", 200, 150*time.Millisecond)
	ObserveRequest("/v1/chat/completions", 500, 2*time.Second)
	ObserveUpstream("primary", "gpt-4o", 200, 100*time.Millisecond)
	AddTokens("primary", "gpt-4o", 10, 20)
	RecordRetry("primary", "429")
	RecordRateLimit("rpm")
	RecordConfigReload(true)
	SetChannelHealth("primary", "healthy")
	SetCircuitBreakerState("primary", "gpt-4o", "closed")

	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("unexpected content type %q", ct)
	}
	body := w.Body.String()
	for _, want := range []string{
		`llm_proxy_requests_total{endpoint="/v1/chat/completions",status="200"} 1`,
		`llm_proxy_requests_total{endpoint="/v1/chat/completions",status="500"} 1`,
		`llm_proxy_requests_in_flight 1`,
		`llm_proxy_upstream_requests_total{channel="primary",model="gpt-4o",status="200"} 1`,
		`llm_proxy_tokens_total{direction="input",channel="primary",model="gpt-4o"} 10`,
		`llm_proxy_tokens_total{direction="output",channel="primary",model="gpt-4o"} 20`,
		`llm_proxy_retries_total{channel="primary",reason="429"} 1`,
		`llm_proxy_rate_limit_rejections_total{scope="rpm"} 1`,
		`llm_proxy_config_reloads_total{result="success"} 1`,
		`llm_proxy_channel_health{channel="primary",status="healthy"} 1`,
		`llm_proxy_circuit_breaker_state{channel="primary",model="gpt-4o",state="closed"} 1`,
		`llm_proxy_request_duration_seconds_count 2`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\n%s", want, body)
		}
	}

	snap := GetSnapshot()
	if snap.Requests != 2 || snap.Errors != 1 || snap.TokensIn != 10 || snap.TokensOut != 20 {
		t.Errorf("unexpected snapshot: %+v", snap)
	}
}

func TestMetricsCacheAndReasoningTokens(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	AddTokenUsage("primary", "claude-x", 160, 40, 100, 50, 12)

	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	Handler().ServeHTTP(w, req)
	body := w.Body.String()
	for _, want := range []string{
		`llm_proxy_tokens_total{direction="input",channel="primary",model="claude-x"} 160`,
		`llm_proxy_tokens_total{direction="output",channel="primary",model="claude-x"} 40`,
		`llm_proxy_cache_tokens_total{type="read",channel="primary",model="claude-x"} 100`,
		`llm_proxy_cache_tokens_total{type="creation",channel="primary",model="claude-x"} 50`,
		`llm_proxy_reasoning_tokens_total{channel="primary",model="claude-x"} 12`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\n%s", want, body)
		}
	}

	snap := GetSnapshot()
	if snap.TokensIn != 160 || snap.TokensOut != 40 || snap.TokensCacheRead != 100 ||
		snap.TokensCacheCreation != 50 || snap.TokensReasoning != 12 {
		t.Errorf("unexpected snapshot: %+v", snap)
	}
}

func TestMetricsFineGrainedTokenDetails(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	AddTokenUsage("primary", "gemini-x", 100, 50, 60, 0, 10,
		TokenDetails{
			InputAudioTokens:         5,
			InputImageTokens:         6,
			InputTextTokens:          89,
			OutputAudioTokens:        2,
			OutputTextTokens:         38,
			AcceptedPredictionTokens: 7,
			RejectedPredictionTokens: 3,
			ToolUsePromptTokens:      4,
			CacheTokensByModality:    map[string]int{"TEXT": 50, "IMAGE": 10},
			ThoughtsTokensByModality: map[string]int{"TEXT": 10},
		})

	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	Handler().ServeHTTP(w, req)
	body := w.Body.String()
	for _, want := range []string{
		`llm_proxy_modality_tokens_total{direction="input",modality="audio",channel="primary",model="gemini-x"} 5`,
		`llm_proxy_modality_tokens_total{direction="input",modality="image",channel="primary",model="gemini-x"} 6`,
		`llm_proxy_modality_tokens_total{direction="input",modality="text",channel="primary",model="gemini-x"} 89`,
		`llm_proxy_modality_tokens_total{direction="output",modality="audio",channel="primary",model="gemini-x"} 2`,
		`llm_proxy_modality_tokens_total{direction="output",modality="text",channel="primary",model="gemini-x"} 38`,
		`llm_proxy_modality_tokens_total{direction="input",modality="tool_use",channel="primary",model="gemini-x"} 4`,
		`llm_proxy_prediction_tokens_total{type="accepted",channel="primary",model="gemini-x"} 7`,
		`llm_proxy_prediction_tokens_total{type="rejected",channel="primary",model="gemini-x"} 3`,
		`llm_proxy_cache_modality_tokens_total{modality="IMAGE",channel="primary",model="gemini-x"} 10`,
		`llm_proxy_cache_modality_tokens_total{modality="TEXT",channel="primary",model="gemini-x"} 50`,
		`llm_proxy_reasoning_modality_tokens_total{modality="TEXT",channel="primary",model="gemini-x"} 10`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\n%s", want, body)
		}
	}

	snap := GetSnapshot()
	if snap.TokensInputAudio != 5 || snap.TokensInputImage != 6 || snap.TokensInputText != 89 ||
		snap.TokensOutputAudio != 2 || snap.TokensOutputText != 38 ||
		snap.TokensAcceptedPrediction != 7 || snap.TokensRejectedPrediction != 3 ||
		snap.TokensToolUsePrompt != 4 || snap.TokensCacheByModality["TEXT"] != 50 ||
		snap.TokensCacheByModality["IMAGE"] != 10 || snap.TokensReasoningByModality["TEXT"] != 10 {
		t.Errorf("unexpected fine-grained snapshot: %+v", snap)
	}
}
