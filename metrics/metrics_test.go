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
