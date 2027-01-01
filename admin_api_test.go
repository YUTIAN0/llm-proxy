package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/relay"
)

func newAdminTestRouter(t *testing.T, cfg *config.Config) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	channel.Init(cfg)
	relay.SetConfig(cfg)
	t.Cleanup(func() {
		channel.Init(&config.Config{})
		relay.SetConfig(nil)
	})
	store := &configStore{cfg: cfg}
	var ready atomic.Bool
	ready.Store(true)
	return buildRouter(store, &ready, nil)
}

func TestAdminConfigGetRedactsSecrets(t *testing.T) {
	cfg := &config.Config{
		Server:         config.ServerConfig{AdminKey: "admin-secret-key", StreamIdleTimeout: "30s"},
		DefaultChannel: "primary",
		Channels: []config.ChannelConfig{{
			Name:    "primary",
			APIKey:  "upstream-key-secret",
			APIKeys: []string{"pool-key-secret-1", "pool-key-secret-2"},
			BaseURL: "https://example.com",
			Format:  "openai",
			Models:  []string{"gpt-4o"},
			Headers: map[string]string{
				"Authorization": "Bearer header-secret",
				"X-Custom":      "visible-value",
			},
		}},
		APIKeys: []config.APIKeyConfig{{Key: "client-key-secret", Name: "client"}},
		Proxy: config.ProxyConfig{Enabled: true, Type: "socks5", Addr: "127.0.0.1:1080",
			Username: "user", Password: "proxy-pass-secret"},
		Storage: config.StorageConfig{
			Driver: "postgres",
			DSN:    "postgres://dbuser:dbpass-secret@localhost/db?sslmode=disable",
		},
		ResponseCache: config.ResponseCacheConfig{
			Enabled: true,
			Backend: "postgres",
			DSN:     "postgres://cacheuser:cachepass-secret@localhost/cache",
		},
		HeaderPolicy: config.HeaderPolicyConfig{
			Enabled: true,
			SetHeaders: map[string]string{
				"Authorization": "Bearer policy-secret",
				"X-Plain":       "ok",
			},
		},
	}
	router := newAdminTestRouter(t, cfg)

	// Missing admin key is rejected.
	req := httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d", w.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/admin/config", nil)
	req.Header.Set("Authorization", "Bearer admin-secret-key")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("config get status=%d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, secret := range []string{
		"admin-secret-key", "upstream-key-secret", "pool-key-secret-1", "pool-key-secret-2",
		"header-secret", "client-key-secret", "proxy-pass-secret", "dbpass-secret", "cachepass-secret",
		"policy-secret",
	} {
		if strings.Contains(body, secret) {
			t.Errorf("redacted config leaks secret %q: %s", secret, body)
		}
	}
	for _, want := range []string{redactedValue, "visible-value", "X-Plain", "primary", "stream_idle_timeout"} {
		if !strings.Contains(body, want) {
			t.Errorf("redacted config missing %q: %s", want, body)
		}
	}
	// Live config must not be mutated by redaction.
	if cfg.Server.AdminKey != "admin-secret-key" || cfg.Channels[0].APIKey != "upstream-key-secret" {
		t.Fatalf("redaction mutated live config: %+v", cfg)
	}
}

func TestAdminConfigValidateEndpoint(t *testing.T) {
	cfg := &config.Config{
		Server:         config.ServerConfig{AdminKey: "admin-key"},
		DefaultChannel: "primary",
		Channels: []config.ChannelConfig{{
			Name: "primary", BaseURL: "https://example.com", Format: "openai", Models: []string{"m"},
		}},
	}
	router := newAdminTestRouter(t, cfg)

	req := httptest.NewRequest(http.MethodPost, "/admin/config/validate", strings.NewReader("server:\n  port: 8080\n"))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized validate status=%d", w.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/admin/config/validate", strings.NewReader("server:\n  port: 8080\n"))
	req.Header.Set("Authorization", "Bearer admin-key")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid config status=%d body=%s", w.Code, w.Body.String())
	}
	var okResp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &okResp); err != nil || okResp["valid"] != true {
		t.Fatalf("valid response = %s", w.Body.String())
	}

	bad := "retry:\n  jitter: 2\nheader_policy:\n  enabled: true\n  rules:\n    - action: deny\n      status: 200\n"
	req = httptest.NewRequest(http.MethodPost, "/admin/config/validate", strings.NewReader(bad))
	req.Header.Set("Authorization", "Bearer admin-key")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid config status=%d body=%s", w.Code, w.Body.String())
	}
	var badResp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &badResp); err != nil || badResp["valid"] != false || badResp["error"] == "" {
		t.Fatalf("invalid response = %s", w.Body.String())
	}
	// Running config remains unchanged.
	if len(cfg.Channels) != 1 || cfg.Server.Port != 0 {
		t.Fatalf("validate endpoint modified running config: %+v", cfg)
	}
}

func TestAdminCacheStatsEndpoint(t *testing.T) {
	cfg := &config.Config{
		Server:         config.ServerConfig{AdminKey: "admin-key"},
		DefaultChannel: "primary",
		Channels: []config.ChannelConfig{{
			Name: "primary", APIKey: "k1", APIKeys: []string{"k2"}, BaseURL: "https://example.com",
			Format: "openai", Models: []string{"m"},
		}},
		ResponseCache: config.ResponseCacheConfig{Enabled: true, TTL: "1m", Backend: "memory"},
		PromptCache:   config.PromptCacheConfig{Enabled: true, TTL: "5m"},
	}
	router := newAdminTestRouter(t, cfg)

	req := httptest.NewRequest(http.MethodGet, "/admin/cache/stats", nil)
	req.Header.Set("Authorization", "Bearer admin-key")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("cache stats status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		ResponseCache map[string]any `json:"response_cache"`
		PromptCache   map[string]any `json:"prompt_cache"`
		KeyPools      map[string]struct {
			Keys      int `json:"keys"`
			Available int `json:"available"`
			Cooled    int `json:"cooled"`
		} `json:"key_pools"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode cache stats: %v body=%s", err, w.Body.String())
	}
	if resp.ResponseCache == nil || resp.PromptCache == nil || resp.KeyPools == nil {
		t.Fatalf("missing cache stats sections: %s", w.Body.String())
	}
	if resp.PromptCache["enabled"] != true || resp.PromptCache["ttl"] != "5m" {
		t.Fatalf("unexpected prompt cache stats: %+v", resp.PromptCache)
	}
	pool := resp.KeyPools["primary"]
	if pool.Keys != 2 || pool.Available != 2 || pool.Cooled != 0 {
		t.Fatalf("unexpected key pool stats: %+v", resp.KeyPools)
	}
}
