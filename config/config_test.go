package config

import (
	"strings"
	"testing"
	"time"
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
		{"duplicate sanitized trailing underscore", func(s *SensitiveFilterConfig) {
			s.Rules.Custom = []SensitiveCustomRuleConfig{{Name: "A", Pattern: "a"}, {Name: "A_", Pattern: "b"}}
		}, "duplicate rule name"},
		{"numeric suffix name", func(s *SensitiveFilterConfig) {
			s.Rules.Custom = []SensitiveCustomRuleConfig{{Name: "FOO_1", Pattern: "a"}}
		}, "must not end with _<digits>"},
		{"sanitized numeric suffix name", func(s *SensitiveFilterConfig) {
			s.Rules.Custom = []SensitiveCustomRuleConfig{{Name: "FOO-1", Pattern: "a"}}
		}, "must not end with _<digits>"},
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

func TestStorageConfigResolvedDefaults(t *testing.T) {
	if (StorageConfig{}).Enabled() {
		t.Fatal("empty storage config should be disabled")
	}
	r := StorageConfig{Driver: " SQLite ", DSN: " data/proxy.db "}.Resolved()
	if r.Driver != "sqlite" || r.DSN != "data/proxy.db" {
		t.Fatalf("driver/dsn not normalized: %+v", r)
	}
	if !r.AutoMigrate || r.RetentionDays != 0 {
		t.Fatalf("unexpected migration/retention defaults: %+v", r)
	}
	if r.BatchSize != DefaultStorageBatchSize || r.QueueSize != DefaultStorageQueueSize ||
		r.FlushInterval != DefaultStorageFlushInterval {
		t.Fatalf("unexpected batching defaults: %+v", r)
	}
	if r.QuotaFailMode != "closed" {
		t.Fatalf("quota fail mode default = %q, want closed", r.QuotaFailMode)
	}

	off := false
	custom := StorageConfig{
		Driver:        "Postgres",
		DSN:           "postgres://localhost/db",
		AutoMigrate:   &off,
		RetentionDays: 14,
		BatchSize:     50,
		FlushInterval: "2s",
		QueueSize:     128,
		QuotaFailMode: " OPEN ",
	}
	if !custom.Enabled() {
		t.Fatal("configured storage should be enabled")
	}
	r = custom.Resolved()
	if r.Driver != "postgres" || r.AutoMigrate || r.RetentionDays != 14 ||
		r.BatchSize != 50 || r.FlushInterval != 2*time.Second || r.QueueSize != 128 ||
		r.QuotaFailMode != "open" {
		t.Fatalf("custom storage config not resolved: %+v", r)
	}
}

func TestStorageConfigValidate(t *testing.T) {
	base := func() *Config {
		return &Config{Channels: []ChannelConfig{{Name: "a", BaseURL: "http://x", Format: "openai"}}, DefaultChannel: "a"}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("disabled storage should be valid: %v", err)
	}
	valid := base()
	valid.Storage = StorageConfig{Driver: "sqlite", DSN: "/tmp/test.db", BatchSize: 10, FlushInterval: "1s", QuotaFailMode: "open"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid sqlite storage rejected: %v", err)
	}
	valid.Storage = StorageConfig{Driver: "postgres", DSN: "postgres://localhost/db", RetentionDays: 7}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid postgres storage rejected: %v", err)
	}

	cases := []struct {
		name   string
		cfg    StorageConfig
		expect string
	}{
		{"unsupported driver", StorageConfig{Driver: "mysql", DSN: "x"}, "not supported"},
		{"missing dsn", StorageConfig{Driver: "sqlite"}, "dsn is required"},
		{"dsn without driver", StorageConfig{DSN: "/tmp/x.db"}, "driver is empty"},
		{"negative retention", StorageConfig{Driver: "sqlite", DSN: "x", RetentionDays: -1}, "retention_days"},
		{"negative batch", StorageConfig{Driver: "sqlite", DSN: "x", BatchSize: -1}, "batch_size"},
		{"negative queue", StorageConfig{Driver: "sqlite", DSN: "x", QueueSize: -1}, "queue_size"},
		{"bad flush interval", StorageConfig{Driver: "sqlite", DSN: "x", FlushInterval: "soon"}, "invalid duration"},
		{"zero flush interval", StorageConfig{Driver: "sqlite", DSN: "x", FlushInterval: "0s"}, "must be positive"},
		{"bad fail mode", StorageConfig{Driver: "sqlite", DSN: "x", QuotaFailMode: "half"}, "quota_fail_mode"},
	}
	for _, tc := range cases {
		cfg := base()
		cfg.Storage = tc.cfg
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.expect) {
			t.Fatalf("%s: err=%v, want containing %q", tc.name, err, tc.expect)
		}
	}
}
