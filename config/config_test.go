package config

import (
	"strings"
	"testing"
)

func TestSensitiveFilterResolvedDefaults(t *testing.T) {
	cfg := SensitiveFilterConfig{Enabled: true}.Resolved()
	if !cfg.RequestEnabled || !cfg.RestoreResponse || !cfg.FilterResponse || !cfg.RedactLogs {
		t.Fatalf("request sub-switches should default to true: %+v", cfg)
	}
	if !cfg.Password || !cfg.Secrets || !cfg.PII || cfg.HighEntropy {
		t.Fatalf("unexpected rule defaults: %+v", cfg)
	}
	if cfg.MaxTokens != DefaultSensitiveMaxTokens || cfg.MaxBytes != DefaultSensitiveMaxBytes ||
		cfg.StreamWindowBytes != DefaultSensitiveStreamWindowBytes {
		t.Fatalf("unexpected limit defaults: %+v", cfg)
	}
	off := false
	cfg = SensitiveFilterConfig{
		Enabled: true,
		Request: SensitiveRequestConfig{Enabled: &off, FilterResponse: &off},
		Rules: SensitiveRulesConfig{
			Password:    &off,
			HighEntropy: &off,
			Custom: []SensitiveCustomRuleConfig{
				{Name: "FOO", Pattern: "foo+", Enabled: &off},
				{Name: "BAR", Pattern: "bar+"},
			},
		},
		Limits: SensitiveLimitsConfig{MaxTokens: 3, MaxBytes: 4, StreamWindowBytes: 32},
	}.Resolved()
	if cfg.RequestEnabled || cfg.FilterResponse || cfg.Password || cfg.HighEntropy {
		t.Fatalf("explicit false switches not honored: %+v", cfg)
	}
	if len(cfg.Custom) != 1 || cfg.Custom[0].Name != "BAR" || cfg.Custom[0].Replace != "token" {
		t.Fatalf("unexpected custom resolution: %+v", cfg.Custom)
	}
	if cfg.MaxTokens != 3 || cfg.MaxBytes != 4 || cfg.StreamWindowBytes != 32 {
		t.Fatalf("custom limits not honored: %+v", cfg)
	}
}

func TestSensitiveFilterValidate(t *testing.T) {
	base := func() *Config {
		return &Config{Channels: []ChannelConfig{{Name: "a", BaseURL: "http://x", Format: "openai"}}, DefaultChannel: "a"}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("baseline config should be valid: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*SensitiveFilterConfig)
		want   string
	}{
		{"invalid regex", func(s *SensitiveFilterConfig) {
			s.Rules.Custom = []SensitiveCustomRuleConfig{{Name: "X", Pattern: "("}}
		}, "invalid pattern"},
		{"empty name", func(s *SensitiveFilterConfig) {
			s.Rules.Custom = []SensitiveCustomRuleConfig{{Name: " ", Pattern: "a"}}
		}, "name is required"},
		{"bad name", func(s *SensitiveFilterConfig) {
			s.Rules.Custom = []SensitiveCustomRuleConfig{{Name: "bad name", Pattern: "a"}}
		}, "invalid name"},
		{"duplicate name", func(s *SensitiveFilterConfig) {
			s.Rules.Custom = []SensitiveCustomRuleConfig{{Name: "Dup", Pattern: "a"}, {Name: "dup", Pattern: "b"}}
		}, "duplicate rule name"},
		{"duplicate sanitized name", func(s *SensitiveFilterConfig) {
			s.Rules.Custom = []SensitiveCustomRuleConfig{{Name: "corp-id", Pattern: "a"}, {Name: "corp_id", Pattern: "b"}}
		}, "duplicate rule name"},
		{"bad replace", func(s *SensitiveFilterConfig) {
			s.Rules.Custom = []SensitiveCustomRuleConfig{{Name: "X", Pattern: "a", Replace: "hash"}}
		}, "unsupported replace mode"},
		{"negative max tokens", func(s *SensitiveFilterConfig) {
			s.Limits.MaxTokens = -1
		}, "max_tokens"},
		{"negative max bytes", func(s *SensitiveFilterConfig) {
			s.Limits.MaxBytes = -1
		}, "max_bytes"},
		{"small window", func(s *SensitiveFilterConfig) {
			s.Limits.StreamWindowBytes = 4
		}, "stream_window_bytes"},
	}
	for _, tc := range cases {
		cfg := base()
		tc.mutate(&cfg.SensitiveFilter)
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err=%v, want containing %q", tc.name, err, tc.want)
		}
	}
	valid := base()
	valid.SensitiveFilter = SensitiveFilterConfig{
		Enabled: true,
		Rules: SensitiveRulesConfig{Custom: []SensitiveCustomRuleConfig{
			{Name: "CORP", Pattern: `corp_[a-z]+`, Replace: "redact"},
		}},
		Limits: SensitiveLimitsConfig{MaxTokens: 5, MaxBytes: 100, StreamWindowBytes: 64},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid sensitive config rejected: %v", err)
	}
}
