package relay

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
)

func TestChannelKeyPoolRotationOnAuthAndRateLimit(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, auth)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch auth {
		case "Bearer key-1":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
		case "Bearer key-2":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
		default:
			_, _ = w.Write([]byte(openAIChatResponse("pool-ok")))
		}
	}))
	defer upstream.Close()

	cfg := &config.Config{
		DefaultChannel: "pool",
		Channels: []config.ChannelConfig{{
			Name:    "pool",
			APIKey:  "key-1",
			APIKeys: []string{"key-2", "key-3"},
			BaseURL: upstream.URL,
			Format:  "openai",
			Models:  []string{"m"},
		}},
	}
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	w := doFeatureRequest(router, http.MethodPost, "/v1/chat/completions", body, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "pool-ok") {
		t.Fatalf("request failed: status=%d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	got := append([]string(nil), seen...)
	mu.Unlock()
	want := []string{"Bearer key-1", "Bearer key-2", "Bearer key-3"}
	if len(got) != len(want) {
		t.Fatalf("upstream auth headers = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("upstream auth[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	snap := channel.ChannelKeyPoolSnapshot()["pool"]
	if snap["keys"] != 3 || snap["cooled"] != 2 || snap["available"] != 1 {
		t.Fatalf("unexpected key pool snapshot: %+v", snap)
	}

	// Subsequent request should prefer the healthy key rather than cooled ones.
	w2 := doFeatureRequest(router, http.MethodPost, "/v1/chat/completions", body, "")
	if w2.Code != http.StatusOK {
		t.Fatalf("second request failed: %d %s", w2.Code, w2.Body.String())
	}
	mu.Lock()
	last := seen[len(seen)-1]
	mu.Unlock()
	if last != "Bearer key-3" {
		t.Fatalf("second request used %q, want key-3", last)
	}
}

func TestChannelKeyPoolAllKeysFailPreservesUpstreamError(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		body       string
		status     int
		retryAfter string
	}{
		{
			name:       "chat 429",
			path:       "/v1/chat/completions",
			body:       `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			status:     http.StatusTooManyRequests,
			retryAfter: "17",
		},
		{
			name:   "chat 401",
			path:   "/v1/chat/completions",
			body:   `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			status: http.StatusUnauthorized,
		},
		{
			name:       "embeddings 429",
			path:       "/v1/embeddings",
			body:       `{"model":"m","input":"hi"}`,
			status:     http.StatusTooManyRequests,
			retryAfter: "9",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":{"message":"all keys exhausted"}}`))
			}))
			defer upstream.Close()

			cfg := &config.Config{
				DefaultChannel: "pool",
				Channels: []config.ChannelConfig{{
					Name:    "pool",
					APIKey:  "key-1",
					APIKeys: []string{"key-2"},
					BaseURL: upstream.URL,
					Format:  "openai",
					Models:  []string{"m"},
				}},
				Retry: config.RetryConfig{Enabled: false},
			}
			router := setupFeatureRouter(t, cfg)
			w := doFeatureRequest(router, http.MethodPost, tc.path, tc.body, "")
			if w.Code != tc.status {
				t.Fatalf("status=%d body=%s, want %d", w.Code, w.Body.String(), tc.status)
			}
			if tc.retryAfter != "" && w.Header().Get("Retry-After") != tc.retryAfter {
				t.Fatalf("Retry-After=%q, want %q", w.Header().Get("Retry-After"), tc.retryAfter)
			}
			if calls.Load() != 2 {
				t.Fatalf("upstream calls=%d, want 2 keys tried", calls.Load())
			}
		})
	}
}

func TestHeaderPolicyAgentDetectionUnit(t *testing.T) {
	h := http.Header{}
	h.Set("User-Agent", "claude-cli/2.1.0 (external, cli)")
	typ, ver := detectAgentIdentity(h)
	if typ != "claude-cli" || ver != "2.1.0" {
		t.Fatalf("UA detection = %q/%q", typ, ver)
	}
	h2 := http.Header{}
	h2.Set("User-Agent", "curl/8.5.0")
	h2.Set("X-Client-Version", "9.9.9")
	typ, ver = detectAgentIdentity(h2)
	if typ != "curl" || ver != "8.5.0" {
		t.Fatalf("explicit version precedence failed: %q/%q", typ, ver)
	}
	h3 := http.Header{}
	h3.Set("X-Agent-Type", "MyAgent")
	h3.Set("X-Agent-Version", "v1.2.3-beta")
	typ, ver = detectAgentIdentity(h3)
	if typ != "MyAgent" || ver != "v1.2.3-beta" {
		t.Fatalf("explicit header detection = %q/%q", typ, ver)
	}
	if compareVersions(mustVersion(t, "1.2.3"), mustVersion(t, "1.2")) != 1 {
		t.Fatal("expected 1.2.3 > 1.2")
	}
	if compareVersions(mustVersion(t, "v2.1.0"), mustVersion(t, "2.1.0-beta")) != 0 {
		t.Fatal("expected v2.1.0 == 2.1.0-beta")
	}
}

func mustVersion(t *testing.T, s string) []int {
	t.Helper()
	v, ok := parseAgentVersion(s)
	if !ok {
		t.Fatalf("failed to parse version %q", s)
	}
	return v
}

func TestHeaderPolicyAllowDenyFilterAndReplace(t *testing.T) {
	cfg := &config.Config{
		DefaultChannel: "c",
		Channels: []config.ChannelConfig{{
			Name:    "c",
			BaseURL: "http://127.0.0.1:1",
			Format:  "openai",
			Models:  []string{"m"},
		}},
		HeaderPolicy: config.HeaderPolicyConfig{
			Enabled:       true,
			DefaultAction: "allow",
			RemoveHeaders: []string{"X-Internal-*", "X-Secret-Key"},
			SetHeaders:    map[string]string{"X-Policy-Set": "global", "X-Env": "prod"},
			ReplaceHeaders: []config.HeaderReplaceConfig{
				{Header: "User-Agent", Pattern: `\([^)]*\)`, Replacement: "(redacted)"},
				{Header: "X-Client-Name", Pattern: "codex", Replacement: "renamed"},
			},
			Rules: []config.HeaderRuleConfig{
				{
					Name:       "block-old-claude",
					Agent:      "claude-cli",
					MaxVersion: "1.9.9",
					Action:     "deny",
					Status:     http.StatusTeapot,
					Message:    "upgrade claude cli",
				},
				{
					Name:       "codex-rule",
					Agent:      "codex_cli_rs",
					MinVersion: "0.90",
					Action:     "allow",
					SetHeaders: map[string]string{"X-Env": "codex", "X-Rule": "codex"},
				},
				{
					Name:       "new-claude",
					Agent:      "claude-cli",
					MinVersion: "2.0.0",
					Action:     "allow",
					ReplaceHeaders: []config.HeaderReplaceConfig{
						{Header: "X-Agent-Type", Pattern: "^claude-cli$", Replacement: "claude-rewritten"},
					},
				},
			},
		},
	}

	var mu sync.Mutex
	var captured http.Header
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		captured = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(openAIChatResponse("policy-ok")))
	}))
	defer upstream.Close()
	cfg.Channels[0].BaseURL = upstream.URL
	router := setupFeatureRouter(t, cfg)
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

	// Denied old claude version.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agent-Type", "claude-cli")
	req.Header.Set("X-Agent-Version", "1.2.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusTeapot {
		t.Fatalf("deny status=%d body=%s", w.Code, w.Body.String())
	}
	var errBody struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil || errBody.Error.Code != "agent_blocked" || errBody.Error.Type != "header_policy_error" {
		t.Fatalf("unexpected deny body: %s err=%v", w.Body.String(), err)
	}
	if calls.Load() != 0 {
		t.Fatalf("denied request reached upstream %d times", calls.Load())
	}

	// Allowed newer claude with remove/replace/set headers.
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "claude-cli/2.1.0 (external, cli)")
	req.Header.Set("X-Agent-Type", "claude-cli")
	req.Header.Set("X-Agent-Version", "2.1.0")
	req.Header.Set("X-Client-Name", "claude-code")
	req.Header.Set("X-Internal-Token", "internal-secret")
	req.Header.Set("X-Secret-Key", "secret-value")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("allow status=%d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	h := captured
	mu.Unlock()
	if h.Get("X-Policy-Set") != "global" || h.Get("X-Env") != "prod" {
		t.Fatalf("set headers missing: policy=%q env=%q", h.Get("X-Policy-Set"), h.Get("X-Env"))
	}
	if h.Get("X-Internal-Token") != "" || h.Get("X-Secret-Key") != "" {
		t.Fatalf("remove headers leaked: internal=%q secret=%q", h.Get("X-Internal-Token"), h.Get("X-Secret-Key"))
	}
	if h.Get("User-Agent") != "claude-cli/2.1.0 (redacted)" {
		t.Fatalf("User-Agent replace = %q", h.Get("User-Agent"))
	}
	if h.Get("X-Agent-Type") != "claude-rewritten" {
		t.Fatalf("X-Agent-Type replace = %q", h.Get("X-Agent-Type"))
	}

	// Rule-level set headers override global headers and UA detection matches codex.
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "codex_cli_rs/0.98.0 (linux)")
	req.Header.Set("X-Client-Name", "codex-cli")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("codex allow status=%d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	h = captured
	mu.Unlock()
	if h.Get("X-Env") != "codex" || h.Get("X-Rule") != "codex" {
		t.Fatalf("rule set override failed: env=%q rule=%q", h.Get("X-Env"), h.Get("X-Rule"))
	}
	if h.Get("X-Client-Name") != "renamed-cli" {
		t.Fatalf("X-Client-Name replace = %q", h.Get("X-Client-Name"))
	}

	// Agent just below min_version does not match the rule and gets default allow.
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "codex_cli_rs/0.80.0")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("low version status=%d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	h = captured
	mu.Unlock()
	if h.Get("X-Env") != "prod" || h.Get("X-Rule") != "" {
		t.Fatalf("low version should use default rule: env=%q rule=%q", h.Get("X-Env"), h.Get("X-Rule"))
	}
}

func TestHeaderPolicyDenyOnCountAndPassthrough(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"embedding":[0.1],"index":0}],"model":"text-embedding-3-small","usage":{"prompt_tokens":2,"total_tokens":2}}`))
	}))
	defer upstream.Close()

	cfg := &config.Config{
		DefaultChannel: "c",
		Channels: []config.ChannelConfig{{
			Name:    "c",
			BaseURL: upstream.URL,
			Format:  "openai",
			Models:  []string{"claude-sonnet-4-5", "text-embedding-3-small"},
		}},
		HeaderPolicy: config.HeaderPolicyConfig{
			Enabled:       true,
			DefaultAction: "deny",
			Rules: []config.HeaderRuleConfig{{
				Name:       "allow-codex",
				Agent:      "codex_cli_rs",
				Action:     "allow",
				SetHeaders: map[string]string{"X-Codex-Policy": "allowed"},
			}},
		},
	}
	router := setupFeatureRouter(t, cfg)

	// Unknown agent denied on passthrough endpoint.
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "curl/8.5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("passthrough deny status=%d body=%s", w.Code, w.Body.String())
	}
	if calls.Load() != 0 {
		t.Fatalf("denied passthrough reached upstream")
	}

	// Denied on count_tokens too.
	req = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "curl/8.5.0")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("count deny status=%d body=%s", w.Code, w.Body.String())
	}

	// Allowed agent on passthrough succeeds.
	req = httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "codex_cli_rs/0.98.0")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("passthrough allow status=%d body=%s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("passthrough allowed calls=%d, want 1", calls.Load())
	}
}

func TestRequestIDPropagationAndUpstreamIsolation(t *testing.T) {
	var mu sync.Mutex
	var upstreamReqID string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamReqID = r.Header.Get("X-Request-ID")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			w.Header().Set("X-Request-Id", "upstream-777")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"embedding":[0.1],"index":0}],"usage":{"prompt_tokens":2,"total_tokens":2}}`))
			return
		}
		_, _ = w.Write([]byte(openAIChatResponse("trace-ok")))
	}))
	defer upstream.Close()

	cfg := &config.Config{
		DefaultChannel: "c",
		Channels: []config.ChannelConfig{{
			Name:    "c",
			BaseURL: upstream.URL,
			Format:  "openai",
			Models:  []string{"gpt-4o", "text-embedding-3-small"},
		}},
	}
	router := setupFeatureRouter(t, cfg)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", "client-trace-42")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Request-ID") != "client-trace-42" {
		t.Fatalf("response X-Request-ID = %q", w.Header().Get("X-Request-ID"))
	}
	mu.Lock()
	if upstreamReqID != "client-trace-42" {
		t.Fatalf("upstream X-Request-ID = %q", upstreamReqID)
	}
	mu.Unlock()

	req = httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", "client-trace-99")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("passthrough status=%d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Request-ID") != "client-trace-99" {
		t.Fatalf("passthrough response X-Request-ID = %q", w.Header().Get("X-Request-ID"))
	}
	if w.Header().Get("X-Upstream-Request-ID") != "upstream-777" {
		t.Fatalf("X-Upstream-Request-ID = %q", w.Header().Get("X-Upstream-Request-ID"))
	}
	mu.Lock()
	if upstreamReqID != "client-trace-99" {
		t.Fatalf("passthrough upstream X-Request-ID = %q", upstreamReqID)
	}
	mu.Unlock()

	// Invalid client request ID is replaced by a generated 32-hex ID.
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", "bad id with spaces")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	gotID := w.Header().Get("X-Request-ID")
	if len(gotID) != 32 || strings.ContainsAny(gotID, " ") {
		t.Fatalf("generated request ID invalid: %q", gotID)
	}
}
