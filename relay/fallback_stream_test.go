package relay

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
)

func TestModelFallbackMapping(t *testing.T) {
	var primaryModel, secondaryModel atomic.Value
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if v, ok := m["model"].(string); ok {
			primaryModel.Store(v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"primary down","type":"server_error"}}`))
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if v, ok := m["model"].(string); ok {
			secondaryModel.Store(v)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatResponse("fallback-ok")))
	}))
	defer secondary.Close()

	auditFile := filepath.Join(t.TempDir(), "audit.jsonl")
	cfg := &config.Config{
		DefaultChannel: "primary",
		Channels: []config.ChannelConfig{
			{Name: "primary", BaseURL: primary.URL, Format: "openai", Models: []string{"primary-model"}, Priority: 10},
			{Name: "secondary", BaseURL: secondary.URL, Format: "openai", Models: []string{"fallback-model"}, Priority: 1},
		},
		FallbackModels: map[string][]string{"primary-model": {"fallback-model"}},
		Retry:          config.RetryConfig{Enabled: false},
		Log:            config.LogConfig{AuditFile: auditFile},
	}
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"primary-model","messages":[{"role":"user","content":"hi"}]}`
	w := doFeatureRequest(router, http.MethodPost, "/v1/chat/completions", body, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "fallback-ok") {
		t.Fatalf("fallback request failed: status=%d body=%s", w.Code, w.Body.String())
	}
	if got, _ := primaryModel.Load().(string); got != "primary-model" {
		t.Fatalf("primary received model %q, want primary-model", got)
	}
	if got, _ := secondaryModel.Load().(string); got != "fallback-model" {
		t.Fatalf("secondary received model %q, want fallback-model", got)
	}
	entries, err := logger.ReadAuditFile(auditFile)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("no audit entries")
	}
	last := entries[len(entries)-1]
	if last.Model != "primary-model" || last.UpstreamModel != "fallback-model" || last.StatusCode != http.StatusOK {
		t.Fatalf("unexpected fallback audit entry: %+v", last)
	}
	if len(last.AttemptedChannels) != 2 || last.AttemptedChannels[0] != "primary" || last.AttemptedChannels[1] != "secondary" {
		t.Fatalf("attempted channels = %v", last.AttemptedChannels)
	}
}

func TestFallbackModelRespectsAPIKeyPermissions(t *testing.T) {
	var fallbackCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"primary down","type":"server_error"}}`))
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatResponse("fallback-should-not-run")))
	}))
	defer secondary.Close()

	cfg := &config.Config{
		DefaultChannel: "primary",
		Channels: []config.ChannelConfig{
			{Name: "primary", BaseURL: primary.URL, Format: "openai", Models: []string{"primary-model"}, Priority: 10},
			{Name: "secondary", BaseURL: secondary.URL, Format: "openai", Models: []string{"fallback-model"}, Priority: 1},
		},
		FallbackModels: map[string][]string{"primary-model": {"fallback-model"}},
		APIKeys: []config.APIKeyConfig{
			{Key: "sk-allowed", Name: "allowed", Allowed: []string{"primary-model"}},
			{Key: "sk-denied", Name: "denied", Denied: []string{"fallback-model"}},
		},
		Retry: config.RetryConfig{Enabled: false},
	}
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"primary-model","messages":[{"role":"user","content":"hi"}]}`
	for _, key := range []string{"sk-allowed", "sk-denied"} {
		fallbackCalls.Store(0)
		w := doFeatureRequest(router, http.MethodPost, "/v1/chat/completions", body, key)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("key %s: status=%d body=%s, want forwarded 500", key, w.Code, w.Body.String())
		}
		if fallbackCalls.Load() != 0 {
			t.Fatalf("key %s reached denied fallback model %d times", key, fallbackCalls.Load())
		}
	}
}

func TestPassthroughFallbackRespectsAPIKeyPermissions(t *testing.T) {
	var fallbackCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"primary embed down"}}`))
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[],"model":"fallback-embed"}`))
	}))
	defer secondary.Close()

	cfg := &config.Config{
		DefaultChannel: "primary",
		Channels: []config.ChannelConfig{
			{Name: "primary", BaseURL: primary.URL, Format: "openai", Models: []string{"primary-embed"}, Priority: 10},
			{Name: "secondary", BaseURL: secondary.URL, Format: "openai", Models: []string{"fallback-embed"}, Priority: 1},
		},
		FallbackModels: map[string][]string{"primary-embed": {"fallback-embed"}},
		APIKeys:        []config.APIKeyConfig{{Key: "sk-embed", Name: "embed", Allowed: []string{"primary-embed"}}},
		Retry:          config.RetryConfig{Enabled: false},
	}
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"primary-embed","input":"hi"}`
	w := doFeatureRequest(router, http.MethodPost, "/v1/embeddings", body, "sk-embed")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s, want forwarded 503", w.Code, w.Body.String())
	}
	if fallbackCalls.Load() != 0 {
		t.Fatalf("passthrough request reached denied fallback model %d times", fallbackCalls.Load())
	}
}

func TestStreamFirstByteFailover(t *testing.T) {
	var primaryHits, secondaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Non-data SSE comment before the stream dies: must not commit client output.
		_, _ = w.Write([]byte(": keepalive\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-s\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"secondary-stream\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer secondary.Close()

	cfg := &config.Config{
		DefaultChannel: "primary",
		Channels: []config.ChannelConfig{
			{Name: "primary", BaseURL: primary.URL, Format: "openai", Models: []string{"m"}, Priority: 10},
			{Name: "secondary", BaseURL: secondary.URL, Format: "openai", Models: []string{"m"}, Priority: 1},
		},
		Retry: config.RetryConfig{
			Enabled:        true,
			MaxAttempts:    2,
			InitialBackoff: "1ms",
			MaxBackoff:     "1ms",
			Jitter:         0,
		},
	}
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	w := doFeatureRequest(router, http.MethodPost, "/v1/chat/completions", body, "")
	if w.Code != http.StatusOK {
		t.Fatalf("stream failover status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "secondary-stream") {
		t.Fatalf("expected secondary stream body, got %q", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "keepalive") {
		t.Fatalf("primary failed stream leaked into response: %q", w.Body.String())
	}
	if primaryHits.Load() != 1 || secondaryHits.Load() != 1 {
		t.Fatalf("hits primary=%d secondary=%d", primaryHits.Load(), secondaryHits.Load())
	}
}

func TestStreamIdleTimeoutFailover(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	var primaryHits, secondaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-release:
		case <-time.After(2 * time.Second):
		}
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-t\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"after-idle\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer secondary.Close()

	cfg := &config.Config{
		DefaultChannel: "primary",
		Server:         config.ServerConfig{StreamIdleTimeout: "60ms"},
		Channels: []config.ChannelConfig{
			{Name: "primary", BaseURL: primary.URL, Format: "openai", Models: []string{"m"}, Priority: 10},
			{Name: "secondary", BaseURL: secondary.URL, Format: "openai", Models: []string{"m"}, Priority: 1},
		},
		Retry: config.RetryConfig{
			Enabled:        true,
			MaxAttempts:    2,
			InitialBackoff: "1ms",
			MaxBackoff:     "1ms",
			Jitter:         0,
		},
	}
	router := setupFeatureRouter(t, cfg)
	start := time.Now()
	body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	w := doFeatureRequest(router, http.MethodPost, "/v1/chat/completions", body, "")
	elapsed := time.Since(start)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "after-idle") {
		t.Fatalf("idle timeout failover failed: status=%d body=%s", w.Code, w.Body.String())
	}
	if elapsed > 700*time.Millisecond {
		t.Fatalf("idle timeout failover took too long: %s", elapsed)
	}
	if primaryHits.Load() != 1 || secondaryHits.Load() != 1 {
		t.Fatalf("hits primary=%d secondary=%d", primaryHits.Load(), secondaryHits.Load())
	}
}
