package config

import (
	"strings"
	"testing"
	"time"
)

func TestResponseCacheConfigResolvedAndValidate(t *testing.T) {
	resolved := (ResponseCacheConfig{}).Resolved()
	if resolved.Backend != "memory" || resolved.TTL != DefaultResponseCacheTTL ||
		resolved.MaxEntries != DefaultResponseCacheMaxEntries ||
		resolved.MaxEntryBytes != DefaultResponseCacheMaxEntryBytes ||
		resolved.MaxTotalBytes != DefaultResponseCacheMaxTotalBytes {
		t.Fatalf("unexpected defaults: %+v", resolved)
	}
	custom := ResponseCacheConfig{
		Enabled:       true,
		TTL:           "30s",
		MaxEntries:    5,
		MaxEntryBytes: 1024,
		MaxTotalBytes: 2048,
		Backend:       " SQLite ",
		DSN:           " /tmp/cache.db ",
	}.Resolved()
	if !custom.Enabled || custom.TTL != 30*time.Second || custom.MaxEntries != 5 ||
		custom.MaxEntryBytes != 1024 || custom.MaxTotalBytes != 2048 ||
		custom.Backend != "sqlite" || custom.DSN != "/tmp/cache.db" {
		t.Fatalf("unexpected resolved config: %+v", custom)
	}

	valid := []ResponseCacheConfig{
		{},
		{Enabled: true, Backend: "memory", TTL: "1m"},
		{Enabled: true, Backend: "sqlite", DSN: "/tmp/a.db"},
		{Enabled: true, Backend: "postgres", DSN: "postgres://localhost/db"},
	}
	for _, cfg := range valid {
		if err := cfg.Validate(); err != nil {
			t.Errorf("expected valid %+v, got %v", cfg, err)
		}
	}
	invalid := []ResponseCacheConfig{
		{Backend: "redis"},
		{Backend: "memory", DSN: "/tmp/a.db"},
		{Backend: "", DSN: "/tmp/a.db"},
		{Backend: "sqlite"},
		{Backend: "postgres"},
		{TTL: "not-a-duration"},
		{TTL: "-1s"},
		{MaxEntries: -1},
		{MaxEntryBytes: -1},
		{MaxTotalBytes: -1},
	}
	for _, cfg := range invalid {
		if err := cfg.Validate(); err == nil {
			t.Errorf("expected invalid %+v", cfg)
		}
	}
}

func TestPromptCacheConfigResolvedAndValidate(t *testing.T) {
	resolved := (PromptCacheConfig{}).Resolved()
	if resolved.TTL != "5m" || resolved.MaxBreakpoints != DefaultPromptCacheMaxBreakpoints ||
		!resolved.InjectSystem || !resolved.InjectTools || !resolved.InjectMessages {
		t.Fatalf("unexpected defaults: %+v", resolved)
	}
	off := false
	resolved = (PromptCacheConfig{
		Enabled:        true,
		TTL:            " 1H ",
		MaxBreakpoints: 2,
		InjectSystem:   &off,
		InjectMessages: &off,
	}).Resolved()
	if !resolved.Enabled || resolved.TTL != "1h" || resolved.MaxBreakpoints != 2 ||
		resolved.InjectSystem || !resolved.InjectTools || resolved.InjectMessages {
		t.Fatalf("unexpected resolved config: %+v", resolved)
	}
	for _, cfg := range []PromptCacheConfig{{}, {TTL: "5m"}, {TTL: "1h"}, {MaxBreakpoints: 4}} {
		if err := cfg.Validate(); err != nil {
			t.Errorf("expected valid %+v, got %v", cfg, err)
		}
	}
	for _, cfg := range []PromptCacheConfig{{TTL: "2h"}, {TTL: "invalid"}, {MaxBreakpoints: -1}, {MaxBreakpoints: 5}} {
		if err := cfg.Validate(); err == nil {
			t.Errorf("expected invalid %+v", cfg)
		}
	}
}

func TestConfigValidateCacheSections(t *testing.T) {
	base := func() *Config {
		return &Config{
			Channels:       []ChannelConfig{{Name: "a", BaseURL: "http://x", Format: "openai"}},
			DefaultChannel: "a",
		}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("baseline config should be valid: %v", err)
	}
	bad := base()
	bad.ResponseCache.Backend = "unknown"
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "response_cache") {
		t.Fatalf("expected response_cache validation error, got %v", err)
	}
	bad = base()
	bad.PromptCache.TTL = "3h"
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "prompt_cache") {
		t.Fatalf("expected prompt_cache validation error, got %v", err)
	}
}
