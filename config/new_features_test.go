package config

import (
	"strings"
	"testing"
)

func TestParseAndValidateNewFeatureConfig(t *testing.T) {
	yamlDoc := `
server:
  port: 8080
  stream_idle_timeout: 30s
channels:
  - name: primary
    api_key: key-a
    api_keys: [key-b, key-c]
    key_cooldown: 45s
    base_url: https://example.com
    format: openai
    models: [gpt-4o]
default_channel: primary
fallback_models:
  gpt-4o: [gpt-4o-mini]
header_policy:
  enabled: true
  default_action: allow
  remove_headers: ["X-Internal-*"]
  set_headers:
    X-Env: prod
  replace_headers:
    - header: User-Agent
      pattern: "foo"
      replacement: bar
  rules:
    - name: block-old
      agent: claude-cli
      max_version: 1.9.9
      action: deny
      status: 418
      message: upgrade
    - name: codex
      agent: codex_cli_rs
      min_version: 0.90
      action: allow
      set_headers:
        X-Rule: codex
`
	cfg, err := Parse([]byte(yamlDoc))
	if err != nil {
		t.Fatalf("Parse valid config: %v", err)
	}
	if cfg.Server.StreamIdleTimeout != "30s" || len(cfg.Channels[0].APIKeys) != 2 ||
		cfg.Channels[0].KeyCooldown != "45s" || cfg.FallbackModels["gpt-4o"][0] != "gpt-4o-mini" ||
		!cfg.HeaderPolicy.Enabled || len(cfg.HeaderPolicy.Rules) != 2 {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	if cfg.ModelAliases == nil {
		t.Fatal("ModelAliases should be initialized")
	}
}

func TestConfigValidateRejectsInvalidNewFields(t *testing.T) {
	base := func() *Config {
		return &Config{
			DefaultChannel: "c",
			Channels: []ChannelConfig{{
				Name: "c", BaseURL: "https://example.com", Format: "openai", Models: []string{"m"},
			}},
		}
	}
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"bad stream idle timeout", func(c *Config) { c.Server.StreamIdleTimeout = "bad" }, "stream_idle_timeout"},
		{"negative stream idle timeout", func(c *Config) { c.Server.StreamIdleTimeout = "-1s" }, "stream_idle_timeout"},
		{"empty pooled key", func(c *Config) { c.Channels[0].APIKeys = []string{"ok", " "} }, "api_keys"},
		{"bad key cooldown", func(c *Config) { c.Channels[0].KeyCooldown = "nope" }, "key_cooldown"},
		{"fallback empty target", func(c *Config) { c.FallbackModels = map[string][]string{"m": {""}} }, "fallback_models"},
		{"fallback self reference", func(c *Config) { c.FallbackModels = map[string][]string{"m": {"m"}} }, "self"},
		{"fallback empty list", func(c *Config) { c.FallbackModels = map[string][]string{"m": {}} }, "at least one"},
		{"bad default action", func(c *Config) { c.HeaderPolicy.Enabled = true; c.HeaderPolicy.DefaultAction = "block" }, "default_action"},
		{"bad rule action", func(c *Config) {
			c.HeaderPolicy.Enabled = true
			c.HeaderPolicy.Rules = []HeaderRuleConfig{{Agent: "x", Action: "drop"}}
		}, "action"},
		{"bad rule status", func(c *Config) {
			c.HeaderPolicy.Enabled = true
			c.HeaderPolicy.Rules = []HeaderRuleConfig{{Agent: "x", Action: "deny", Status: 200}}
		}, "status"},
		{"bad version bound", func(c *Config) {
			c.HeaderPolicy.Enabled = true
			c.HeaderPolicy.Rules = []HeaderRuleConfig{{Agent: "x", MinVersion: "abc"}}
		}, "min_version"},
		{"bad replace regex", func(c *Config) {
			c.HeaderPolicy.Enabled = true
			c.HeaderPolicy.ReplaceHeaders = []HeaderReplaceConfig{{Header: "User-Agent", Pattern: "("}}
		}, "invalid pattern"},
		{"bad replace header name", func(c *Config) {
			c.HeaderPolicy.Enabled = true
			c.HeaderPolicy.ReplaceHeaders = []HeaderReplaceConfig{{Header: "Bad Header", Pattern: "x"}}
		}, "invalid header name"},
		{"bad set header name", func(c *Config) {
			c.HeaderPolicy.Enabled = true
			c.HeaderPolicy.SetHeaders = map[string]string{"Bad Header": "x"}
		}, "invalid header name"},
		{"bad remove glob", func(c *Config) {
			c.HeaderPolicy.Enabled = true
			c.HeaderPolicy.RemoveHeaders = []string{"Bad Header"}
		}, "remove_headers"},
		{"empty remove header", func(c *Config) {
			c.HeaderPolicy.Enabled = true
			c.HeaderPolicy.RemoveHeaders = []string{""}
		}, "remove_headers"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("expected validation error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}
