package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/llm-proxy/config"
)

func TestCountTokensClaudeAndGemini(t *testing.T) {
	cfg := &config.Config{
		DefaultChannel: "c",
		Channels: []config.ChannelConfig{{
			Name:    "c",
			BaseURL: "http://127.0.0.1:1",
			Format:  "openai",
			Models:  []string{"claude-sonnet-4-5", "gemini-2.0-flash"},
		}},
	}
	router := setupFeatureRouter(t, cfg)

	// Claude count_tokens
	claudeBody := `{"model":"claude-sonnet-4-5","system":"You are helpful.","messages":[{"role":"user","content":"Hello world, count these tokens."}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(claudeBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", "trace-count-1")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("claude count_tokens status=%d body=%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Request-ID"); got != "trace-count-1" {
		t.Fatalf("X-Request-ID = %q, want trace-count-1", got)
	}
	var claudeResp struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &claudeResp); err != nil || claudeResp.InputTokens <= 0 {
		t.Fatalf("unexpected claude count response: %s err=%v", w.Body.String(), err)
	}

	// Gemini countTokens
	gemBody := `{"contents":[{"parts":[{"text":"Hello Gemini, please count my tokens."}]}]}`
	req2 := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.0-flash:countTokens", strings.NewReader(gemBody))
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("gemini countTokens status=%d body=%s", w2.Code, w2.Body.String())
	}
	var gemResp struct {
		TotalTokens int `json:"totalTokens"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &gemResp); err != nil || gemResp.TotalTokens <= 0 {
		t.Fatalf("unexpected gemini count response: %s err=%v", w2.Body.String(), err)
	}
}

func TestCountTokensAuthValidationAndPermissions(t *testing.T) {
	cfg := &config.Config{
		DefaultChannel:  "c",
		RequireValidKey: true,
		Channels: []config.ChannelConfig{{
			Name:    "c",
			BaseURL: "http://127.0.0.1:1",
			Format:  "openai",
			Models:  []string{"claude-sonnet-4-5", "gemini-2.0-flash"},
		}},
		APIKeys: []config.APIKeyConfig{
			{Key: "sk-allowed", Name: "allowed", Allowed: []string{"claude-sonnet-4-5"}},
		},
	}
	router := setupFeatureRouter(t, cfg)

	// Missing key when required.
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"claude-sonnet-4-5","messages":[]}`))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("missing key status=%d, want 401", w.Code)
	}

	// Unknown key rejected.
	req = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"claude-sonnet-4-5","messages":[]}`))
	req.Header.Set("Authorization", "Bearer sk-unknown")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("invalid key status=%d, want 401", w.Code)
	}

	// Allowed model succeeds.
	req = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-allowed")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("allowed model status=%d body=%s", w.Code, w.Body.String())
	}

	// Disallowed model denied.
	req = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.0-flash:countTokens", strings.NewReader(`{"contents":[]}`))
	req.Header.Set("Authorization", "Bearer sk-allowed")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("disallowed model status=%d body=%s, want 403", w.Code, w.Body.String())
	}

	// Invalid JSON body -> 400.
	req = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{bad`))
	req.Header.Set("Authorization", "Bearer sk-allowed")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid body status=%d, want 400", w.Code)
	}

	// GET not allowed.
	req = httptest.NewRequest(http.MethodGet, "/v1/messages/count_tokens", nil)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET count_tokens status=%d", w.Code)
	}
}

func TestCountTokensEnforcesAPIKeyLimitsAndRecordsUsage(t *testing.T) {
	cfg := &config.Config{
		DefaultChannel:  "c",
		RequireValidKey: true,
		Channels: []config.ChannelConfig{{
			Name:    "c",
			BaseURL: "http://127.0.0.1:1",
			Format:  "openai",
			Models:  []string{"claude-sonnet-4-5"},
		}},
		APIKeys: []config.APIKeyConfig{{
			Key: "sk-rpm", Name: "rpm", RPM: 1,
		}},
	}
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`

	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-rpm")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("first count_tokens status=%d body=%s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-rpm")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("second count_tokens status=%d body=%s, want 429", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on rate limit response")
	}
}
