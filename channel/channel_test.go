package channel

import (
	"testing"

	"github.com/llm-proxy/config"
)

func setupTestConfig() *config.Config {
	cfg := &config.Config{
		DefaultChannel: "gn02",
		Channels: []config.ChannelConfig{
			{
				Name:    "gn01",
				BaseURL: "http://gn01:8000",
				Models:  []string{"/models/MiMo-V2.5"},
			},
			{
				Name:    "gn02",
				BaseURL: "http://gn02:8001",
				Models:  []string{"qwen3.6-27b"},
			},
		},
		ModelAliases: map[string]string{
			"claude-sonnet-4-6": "/models/MiMo-V2.5",
		},
		APIKeys: []config.APIKeyConfig{
			{
				Key:  "sk-user-1",
				Name: "user-1",
			},
		},
	}
	return cfg
}

func TestResolveAPIKey_AliasToCorrectChannel(t *testing.T) {
	cfg := setupTestConfig()
	Init(cfg)

	// Test: model "claude-sonnet-4-6" should be aliased to "/models/MiMo-V2.5"
	// and routed to gn01 (which has /models/MiMo-V2.5)
	ch, ak, _ := ResolveAPIKey("sk-user-1", "claude-sonnet-4-6")
	if ch == nil {
		t.Fatal("expected channel to be non-nil")
	}
	if ch.Name != "gn01" {
		t.Errorf("expected channel gn01 for alias claude-sonnet-4-6, got %s", ch.Name)
	}
	if ak == nil {
		t.Error("expected API key config to be non-nil")
	}
}

func TestResolveAPIKey_DirectModelWithoutAlias(t *testing.T) {
	cfg := setupTestConfig()
	Init(cfg)

	// Test: model "qwen3.6-27b" should go to default channel gn02
	ch, ak, _ := ResolveAPIKey("sk-user-1", "qwen3.6-27b")
	if ch == nil {
		t.Fatal("expected channel to be non-nil")
	}
	if ch.Name != "gn02" {
		t.Errorf("expected channel gn02 for qwen3.6-27b, got %s", ch.Name)
	}
	if ak == nil {
		t.Error("expected API key config to be non-nil")
	}
}

func TestResolveAPIKey_WithRoutingRule(t *testing.T) {
	cfg := &config.Config{
		DefaultChannel: "gn02",
		Channels: []config.ChannelConfig{
			{
				Name:    "gn01",
				BaseURL: "http://gn01:8000",
				Models:  []string{"/models/MiMo-V2.5"},
			},
			{
				Name:    "gn02",
				BaseURL: "http://gn02:8001",
				Models:  []string{"qwen3.6-27b"},
			},
		},
		ModelAliases: map[string]string{
			"claude-sonnet-4-6": "/models/MiMo-V2.5",
		},
		APIKeys: []config.APIKeyConfig{
			{
				Key:  "sk-user-1",
				Name: "user-1",
				Channels: map[string][]string{
					"claude-*": {"gn01"},
				},
			},
		},
	}
	Init(cfg)

	// Test: model "claude-sonnet-4-6" with routing rule should go to gn01
	ch, ak, _ := ResolveAPIKey("sk-user-1", "claude-sonnet-4-6")
	if ch == nil {
		t.Fatal("expected channel to be non-nil")
	}
	if ch.Name != "gn01" {
		t.Errorf("expected channel gn01 for claude-sonnet-4-6, got %s", ch.Name)
	}
	if ak == nil {
		t.Error("expected API key config to be non-nil")
	}
}

func TestResolveAPIKey_UnmatchedModelUsesDefault(t *testing.T) {
	cfg := setupTestConfig()
	Init(cfg)

	// Test: model not in any channel, not aliased, should use default
	ch, ak, _ := ResolveAPIKey("sk-user-1", "unknown-model")
	if ch == nil {
		t.Fatal("expected channel to be non-nil")
	}
	if ch.Name != "gn02" {
		t.Errorf("expected channel gn02 for unknown-model, got %s", ch.Name)
	}
	if ak == nil {
		t.Error("expected API key config to be non-nil")
	}
}

func TestGetChannelForModel(t *testing.T) {
	cfg := setupTestConfig()
	Init(cfg)

	ch := getChannelForModel("/models/MiMo-V2.5")
	if ch == nil {
		t.Fatal("expected channel to be found")
	}
	if ch.Name != "gn01" {
		t.Errorf("expected gn01, got %s", ch.Name)
	}

	ch = getChannelForModel("qwen3.6-27b")
	if ch == nil {
		t.Fatal("expected channel to be found")
	}
	if ch.Name != "gn02" {
		t.Errorf("expected gn02, got %s", ch.Name)
	}
}

func TestCheckAPIKeyModelPermission_AliasAndDenied(t *testing.T) {
	cfg := setupTestConfig()
	cfg.APIKeys = []config.APIKeyConfig{
		{
			Key:     "sk-user-1",
			Name:    "user-1",
			Allowed: []string{"claude-sonnet-4-6"},
			Denied:  []string{"/models/MiMo-V2.5"},
		},
	}
	Init(cfg)
	ak := GetAPIKeyConfig("sk-user-1")
	if err := CheckAPIKeyModelPermission(ak, "claude-sonnet-4-6"); err == nil {
		t.Error("expected alias resolving to denied model to be rejected")
	}

	cfg.APIKeys[0].Denied = nil
	Init(cfg)
	ak = GetAPIKeyConfig("sk-user-1")
	if err := CheckAPIKeyModelPermission(ak, "claude-sonnet-4-6"); err != nil {
		t.Errorf("expected allowed alias to pass, got %v", err)
	}

	// Full-access key with denied model must not list the denied model or its alias.
	cfg.APIKeys[0].Allowed = nil
	cfg.APIKeys[0].Denied = []string{"/models/MiMo-V2.5"}
	Init(cfg)
	ak = GetAPIKeyConfig("sk-user-1")
	for _, m := range GetAllowedModelsWithAliases(ak) {
		if m == "/models/MiMo-V2.5" || m == "claude-sonnet-4-6" {
			t.Errorf("denied model/alias %q should not be listed", m)
		}
	}
}

func TestStatsInitResetAndStop(t *testing.T) {
	t.Cleanup(func() { InitStats(config.StatsConfig{}) })

	InitStats(config.StatsConfig{Enabled: true, Interval: "1h"})
	sm := getStatsManager()
	if sm == nil {
		t.Fatal("expected stats manager to be initialized")
	}
	RecordStats("user-1", "model-a", 10, 20)

	sm.mu.Lock()
	stat := sm.keyStats["user-1"]
	sm.mu.Unlock()
	if stat == nil || stat.Requests != 1 || stat.InputTokens != 10 || stat.OutputTokens != 20 {
		t.Fatalf("unexpected stats: %+v", stat)
	}

	// Re-initializing as disabled must stop the old ticker and clear the manager.
	InitStats(config.StatsConfig{Enabled: false})
	if getStatsManager() != nil {
		t.Error("expected stats manager to be cleared when disabled")
	}
	select {
	case <-sm.stopCh:
	default:
		t.Error("expected previous stats ticker to be stopped")
	}
}
