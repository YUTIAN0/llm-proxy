package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/config"
)

func TestResponseCacheSingleflightCoalescesMisses(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if n == 1 {
			enteredOnce.Do(func() { close(entered) })
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatResponse("coalesced")))
	}))
	defer upstream.Close()

	setupCacheRelay(t, upstream.URL, func(cfg *config.Config) {
		cfg.ResponseCache = config.ResponseCacheConfig{
			Enabled:       true,
			TTL:           "1m",
			MaxEntries:    10,
			MaxEntryBytes: 1 << 20,
			Backend:       "memory",
		}
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"same"}]}`

	const total = 5
	results := make([]*httptest.ResponseRecorder, total)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0] = postRelay(router, "/v1/chat/completions", body, nil)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("leader never reached upstream")
	}
	for i := 1; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = postRelay(router, "/v1/chat/completions", body, nil)
		}(i)
	}
	// Give followers time to miss the cache and join the in-flight fill.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ResponseCacheInFlight() >= 1 {
			time.Sleep(40 * time.Millisecond)
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 coalesced fill", calls.Load())
	}
	hits := 0
	for i, w := range results {
		if w == nil || w.Code != http.StatusOK {
			t.Fatalf("request %d failed: %+v", i, w)
		}
		if w.Body.String() != results[0].Body.String() {
			t.Fatalf("request %d body mismatch: %q vs %q", i, w.Body.String(), results[0].Body.String())
		}
		if w.Header().Get("X-Response-Cache") == "HIT" {
			hits++
		}
	}
	if hits != total-1 {
		t.Fatalf("cache HIT followers = %d, want %d", hits, total-1)
	}
	if ResponseCacheInFlight() != 0 {
		t.Fatalf("in-flight flights = %d after completion", ResponseCacheInFlight())
	}
}

func TestResponseCacheSingleflightDoesNotShareFailures(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			enteredOnce.Do(func() { close(entered) })
			<-release
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"temporary failure"}}`))
			return
		}
		_, _ = w.Write([]byte(openAIChatResponse("recovered")))
	}))
	defer upstream.Close()

	setupCacheRelay(t, upstream.URL, func(cfg *config.Config) {
		cfg.ResponseCache = config.ResponseCacheConfig{
			Enabled:       true,
			TTL:           "1m",
			MaxEntries:    10,
			MaxEntryBytes: 1 << 20,
			Backend:       "memory",
		}
	})
	router := gin.New()
	router.POST("/v1/*path", RelayHandler)
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"failure"}]}`

	resultCh := make(chan *httptest.ResponseRecorder, 2)
	go func() {
		resultCh <- postRelay(router, "/v1/chat/completions", body, nil)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("leader never reached upstream")
	}
	go func() {
		resultCh <- postRelay(router, "/v1/chat/completions", body, nil)
	}()
	time.Sleep(40 * time.Millisecond)
	close(release)

	var first, second *httptest.ResponseRecorder
	for i := 0; i < 2; i++ {
		select {
		case w := <-resultCh:
			if i == 0 {
				first = w
			} else {
				second = w
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for responses")
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2 (failure not shared)", calls.Load())
	}
	codes := map[int]int{first.Code: 0, second.Code: 0}
	codes[first.Code]++
	codes[second.Code]++
	if codes[http.StatusInternalServerError] != 1 || codes[http.StatusOK] != 1 {
		t.Fatalf("expected one 500 and one 200, got %d and %d (%q / %q)",
			first.Code, second.Code, first.Body.String(), second.Body.String())
	}
	for _, w := range []*httptest.ResponseRecorder{first, second} {
		if w.Code == http.StatusOK && !strings.Contains(w.Body.String(), "recovered") {
			t.Fatalf("successful retry body = %q", w.Body.String())
		}
	}
}
