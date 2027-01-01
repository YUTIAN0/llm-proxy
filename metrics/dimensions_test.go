package metrics

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDimensionMetricsExpositionAndReset(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	ObserveModelRequest("gpt-4o", "primary", 200, 150*time.Millisecond, "hit")
	ObserveModelRequest("gpt-4o", "primary", 500, 2*time.Second, "miss")
	ObserveModelRequest("claude-x", "secondary", 200, 10*time.Millisecond, "")
	RecordModelRetry("gpt-4o", "primary", "429")

	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	Handler().ServeHTTP(w, req)
	body := w.Body.String()
	for _, want := range []string{
		`llm_proxy_model_requests_total{model="gpt-4o",channel="primary",status="200"} 1`,
		`llm_proxy_model_requests_total{model="gpt-4o",channel="primary",status="500"} 1`,
		`llm_proxy_model_requests_total{model="claude-x",channel="secondary",status="200"} 1`,
		`llm_proxy_model_request_duration_seconds_count{model="gpt-4o",channel="primary"} 2`,
		`llm_proxy_model_request_duration_seconds_sum{model="gpt-4o",channel="primary"} 2.150000`,
		`llm_proxy_model_cache_requests_total{model="gpt-4o",channel="primary",result="hit"} 1`,
		`llm_proxy_model_cache_requests_total{model="gpt-4o",channel="primary",result="miss"} 1`,
		`llm_proxy_model_retries_total{model="gpt-4o",channel="primary",reason="429"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, `llm_proxy_model_cache_requests_total{model="claude-x"`) {
		t.Errorf("empty cache result should not be counted:\n%s", body)
	}

	Reset()
	w2 := httptest.NewRecorder()
	Handler().ServeHTTP(w2, httptest.NewRequest("GET", "/metrics", nil))
	if strings.Contains(w2.Body.String(), `llm_proxy_model_requests_total{model="gpt-4o"`) {
		t.Fatalf("dimension metrics not reset:\n%s", w2.Body.String())
	}
}

func TestDimensionMetricsConcurrentScrape(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 4000; i++ {
				ObserveModelRequest("gpt-4o", "primary", 200, time.Duration(i)*time.Microsecond, "")
			}
		}()
	}
	for i := 0; i < 100; i++ {
		w := httptest.NewRecorder()
		Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	}
	wg.Wait()
}
