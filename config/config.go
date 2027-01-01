package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server          ServerConfig          `yaml:"server"`
	Channels        []ChannelConfig       `yaml:"channels"`
	DefaultChannel  string                `yaml:"default_channel"`
	ModelAliases    map[string]string     `yaml:"model_aliases"`
	APIKeys         []APIKeyConfig        `yaml:"api_keys"`
	Proxy           ProxyConfig           `yaml:"proxy"`
	RequireValidKey bool                  `yaml:"require_valid_key"` // if true, reject requests with unconfigured API keys
	Stats           StatsConfig           `yaml:"stats"`
	Retry           RetryConfig           `yaml:"retry"`
	ParamOverride   []ParamOverrideRule   `yaml:"param_override"`
	HealthCheck     HealthCheckConfig     `yaml:"health_check"`
	CircuitBreaker  CircuitBreakerConfig  `yaml:"circuit_breaker"`
	Routing         RoutingConfig         `yaml:"routing"`
	Log             LogConfig             `yaml:"log"`
	SensitiveFilter SensitiveFilterConfig `yaml:"sensitive_filter"`
	Storage         StorageConfig         `yaml:"storage"`
	ResponseCache   ResponseCacheConfig   `yaml:"response_cache"`
	PromptCache     PromptCacheConfig     `yaml:"prompt_cache"`
	FallbackModels  map[string][]string   `yaml:"fallback_models"`
	HeaderPolicy    HeaderPolicyConfig    `yaml:"header_policy"`
}

type ServerConfig struct {
	Port              int       `yaml:"port"`
	TLS               TLSConfig `yaml:"tls"`
	Timeout           string    `yaml:"timeout"`             // request timeout for upstream, e.g. "30s", "0" to disable
	VerifySSL         *bool     `yaml:"verify_ssl"`          // verify upstream TLS certificate, default true
	AdminKey          string    `yaml:"admin_key"`           // if set, protects admin and metrics endpoints where required
	ShutdownTimeout   string    `yaml:"shutdown_timeout"`    // graceful shutdown wait, default "30s"
	WatchConfig       *bool     `yaml:"watch_config"`        // poll config file and reload on change (default true; SIGHUP always reloads)
	WatchInterval     string    `yaml:"watch_interval"`      // config file poll interval, default "5s"
	StreamIdleTimeout string    `yaml:"stream_idle_timeout"` // abort streaming upstream reads idle longer than this (0/empty = disabled)
}

type TLSConfig struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

type ChannelConfig struct {
	Name          string            `yaml:"name"`
	APIKey        string            `yaml:"api_key"`
	BaseURL       string            `yaml:"base_url"`
	Format        string            `yaml:"format"` // "openai", "claude", "gemini"
	Models        []string          `yaml:"models"`
	Headers       map[string]string `yaml:"headers"`        // custom request headers forwarded to upstream
	Passthrough   string            `yaml:"passthrough"`    // "auto", "always", "never"
	Weight        int               `yaml:"weight"`         // load-balancing weight, default 1
	Priority      int               `yaml:"priority"`       // higher priority channels are tried first
	MaxConcurrent int               `yaml:"max_concurrent"` // max in-flight requests, 0 = unlimited
	APIKeys       []string          `yaml:"api_keys"`       // optional upstream key pool (rotated with APIKey)
	KeyCooldown   string            `yaml:"key_cooldown"`   // cooldown for a failed pool key, default "60s"
}

// HeaderPolicyConfig controls agent-aware request filtering, blocking and
// header rewriting before requests are sent upstream.
type HeaderPolicyConfig struct {
	Enabled        bool                  `yaml:"enabled"`
	DefaultAction  string                `yaml:"default_action"` // allow (default) or deny
	RemoveHeaders  []string              `yaml:"remove_headers"` // exact names or glob patterns with *
	SetHeaders     map[string]string     `yaml:"set_headers"`
	ReplaceHeaders []HeaderReplaceConfig `yaml:"replace_headers"`
	Rules          []HeaderRuleConfig    `yaml:"rules"`
}

type HeaderRuleConfig struct {
	Name           string                `yaml:"name"`
	Agent          string                `yaml:"agent"`       // agent type match (case-insensitive, supports glob); empty matches any
	MinVersion     string                `yaml:"min_version"` // inclusive minimum agent version
	MaxVersion     string                `yaml:"max_version"` // inclusive maximum agent version
	Action         string                `yaml:"action"`      // allow (default) or deny
	Status         int                   `yaml:"status"`      // denial HTTP status, default 403
	Message        string                `yaml:"message"`
	RemoveHeaders  []string              `yaml:"remove_headers"`
	SetHeaders     map[string]string     `yaml:"set_headers"`
	ReplaceHeaders []HeaderReplaceConfig `yaml:"replace_headers"`
}

type HeaderReplaceConfig struct {
	Header      string `yaml:"header"`
	Pattern     string `yaml:"pattern"`     // RE2 regular expression
	Replacement string `yaml:"replacement"` // regexp.ReplaceAllString replacement
}

type APIKeyConfig struct {
	Key               string              `yaml:"key"`
	Name              string              `yaml:"name"`                // human-readable name for logging
	Allowed           []string            `yaml:"allowed"`             // allowed models (empty = all allowed)
	Denied            []string            `yaml:"denied"`              // denied models
	Channels          map[string][]string `yaml:"channels"`            // model pattern -> channel name mapping (optional, all channels by default)
	RPM               int                 `yaml:"rpm"`                 // max requests per minute, 0 = unlimited
	TPM               int                 `yaml:"tpm"`                 // max tokens per minute, 0 = unlimited
	DailyTokenQuota   int                 `yaml:"daily_token_quota"`   // max tokens per calendar day, 0 = unlimited
	MonthlyTokenQuota int                 `yaml:"monthly_token_quota"` // max tokens per calendar month, 0 = unlimited
}

type ProxyConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Type     string `yaml:"type"`     // "socks5"
	Addr     string `yaml:"addr"`     // "host:port"
	Username string `yaml:"username"` // optional
	Password string `yaml:"password"` // optional
}

type StatsConfig struct {
	Enabled      bool   `yaml:"enabled"`
	Interval     string `yaml:"interval"`      // time interval, e.g. "5m", "1h"
	RequestCount int    `yaml:"request_count"` // trigger after N requests (0=disabled)
}

type RetryConfig struct {
	Enabled           bool    `yaml:"enabled"`
	MaxAttempts       int     `yaml:"max_attempts"`
	StatusCodes       []int   `yaml:"status_codes"`
	InitialBackoff    string  `yaml:"initial_backoff"`     // default "500ms"
	MaxBackoff        string  `yaml:"max_backoff"`         // default "10s"
	Multiplier        float64 `yaml:"multiplier"`          // default 2
	Jitter            float64 `yaml:"jitter"`              // 0..1 fraction of delay, default 0.2
	RespectRetryAfter *bool   `yaml:"respect_retry_after"` // honor Retry-After header, default true
}

type ParamOverrideRule struct {
	Path  string `yaml:"path"`  // JSON path, e.g. "model", "temperature", "messages.0.content"
	Mode  string `yaml:"mode"`  // set, delete, prepend, append
	Value any    `yaml:"value"` // value to set/prepend/append
}

type HealthCheckConfig struct {
	Enabled            bool   `yaml:"enabled"`
	Interval           string `yaml:"interval"`            // check interval, e.g. "30s"
	Timeout            string `yaml:"timeout"`             // request timeout, e.g. "5s"
	UnhealthyThreshold int    `yaml:"unhealthy_threshold"` // consecutive failures to mark unhealthy
	HealthyThreshold   int    `yaml:"healthy_threshold"`   // consecutive successes to mark healthy
}

type CircuitBreakerConfig struct {
	Enabled       bool   `yaml:"enabled"`
	FailThreshold int    `yaml:"fail_threshold"` // consecutive failures to trip, default 5
	Timeout       string `yaml:"timeout"`        // how long to stay open, e.g. "30s"
	HalfOpenMax   int    `yaml:"half_open_max"`  // requests allowed in half-open state, default 1
}

type RoutingConfig struct {
	Strategy string `yaml:"strategy"` // priority, weighted, round_robin, least_connections, random
}

type LogConfig struct {
	Level     string `yaml:"level"`      // "debug", "info", "warn", "error"
	File      string `yaml:"file"`       // "" = stdout only
	MaxSize   string `yaml:"max_size"`   // e.g. "100MB"
	MaxFiles  int    `yaml:"max_files"`  // rotation count, default 3
	AuditFile string `yaml:"audit_file"` // JSONL consumption audit, "" = disabled
	Format    string `yaml:"format"`     // "text" or "json", default "text"
}

// StorageConfig controls optional durable runtime-data persistence.
type StorageConfig struct {
	Driver        string `yaml:"driver"`          // "" (disabled), "sqlite", or "postgres"
	DSN           string `yaml:"dsn"`             // sqlite file path or postgres DSN
	AutoMigrate   *bool  `yaml:"auto_migrate"`    // default true
	RetentionDays int    `yaml:"retention_days"`  // audit retention in days, 0 = keep forever
	BatchSize     int    `yaml:"batch_size"`      // audit batch size, default 200
	FlushInterval string `yaml:"flush_interval"`  // audit flush interval, default 200ms
	QueueSize     int    `yaml:"queue_size"`      // audit queue capacity, default 4096
	QuotaFailMode string `yaml:"quota_fail_mode"` // "closed" (default) or "open"
}

const (
	DefaultStorageBatchSize     = 200
	DefaultStorageFlushInterval = 200 * time.Millisecond
	DefaultStorageQueueSize     = 4096
)

// StorageResolved is StorageConfig with defaults applied.
type StorageResolved struct {
	Driver        string
	DSN           string
	AutoMigrate   bool
	RetentionDays int
	BatchSize     int
	FlushInterval time.Duration
	QueueSize     int
	QuotaFailMode string
}

// Resolved applies defaults to the storage configuration.
func (s StorageConfig) Resolved() StorageResolved {
	r := StorageResolved{
		Driver:        strings.ToLower(strings.TrimSpace(s.Driver)),
		DSN:           strings.TrimSpace(s.DSN),
		AutoMigrate:   boolDefault(s.AutoMigrate, true),
		RetentionDays: s.RetentionDays,
		BatchSize:     s.BatchSize,
		FlushInterval: DefaultStorageFlushInterval,
		QueueSize:     s.QueueSize,
		QuotaFailMode: strings.ToLower(strings.TrimSpace(s.QuotaFailMode)),
	}
	if r.BatchSize <= 0 {
		r.BatchSize = DefaultStorageBatchSize
	}
	if r.QueueSize <= 0 {
		r.QueueSize = DefaultStorageQueueSize
	}
	if r.QuotaFailMode == "" {
		r.QuotaFailMode = "closed"
	}
	if s.FlushInterval != "" {
		if d, err := time.ParseDuration(s.FlushInterval); err == nil && d > 0 {
			r.FlushInterval = d
		}
	}
	return r
}

// Enabled reports whether a storage backend is configured.
func (s StorageConfig) Enabled() bool {
	return strings.TrimSpace(s.Driver) != ""
}

func (s *StorageConfig) Validate() error {
	driver := strings.ToLower(strings.TrimSpace(s.Driver))
	switch driver {
	case "", "sqlite", "postgres":
	default:
		return fmt.Errorf("storage.driver %q is not supported (use sqlite or postgres)", s.Driver)
	}
	if driver == "" {
		if strings.TrimSpace(s.DSN) != "" {
			return fmt.Errorf("storage.dsn set but storage.driver is empty")
		}
	} else if strings.TrimSpace(s.DSN) == "" {
		return fmt.Errorf("storage.dsn is required when storage.driver is %q", driver)
	}
	if s.RetentionDays < 0 {
		return fmt.Errorf("storage.retention_days must not be negative")
	}
	if s.BatchSize < 0 {
		return fmt.Errorf("storage.batch_size must not be negative")
	}
	if s.QueueSize < 0 {
		return fmt.Errorf("storage.queue_size must not be negative")
	}
	if s.FlushInterval != "" {
		d, err := time.ParseDuration(s.FlushInterval)
		if err != nil {
			return fmt.Errorf("storage.flush_interval: invalid duration %q: %w", s.FlushInterval, err)
		}
		if d <= 0 {
			return fmt.Errorf("storage.flush_interval must be positive")
		}
	}
	switch strings.ToLower(strings.TrimSpace(s.QuotaFailMode)) {
	case "", "closed", "open":
	default:
		return fmt.Errorf("storage.quota_fail_mode %q is not supported (use closed or open)", s.QuotaFailMode)
	}
	return nil
}

// SensitiveFilterConfig controls reversible sensitive-data redaction for
// requests/responses plus one-way redaction for logs.
type SensitiveFilterConfig struct {
	Enabled bool                   `yaml:"enabled"`
	Request SensitiveRequestConfig `yaml:"request"`
	Rules   SensitiveRulesConfig   `yaml:"rules"`
	Limits  SensitiveLimitsConfig  `yaml:"limits"`
}

type SensitiveRequestConfig struct {
	Enabled         *bool `yaml:"enabled"`          // default true when master enabled
	RestoreResponse *bool `yaml:"restore_response"` // default true
	FilterResponse  *bool `yaml:"filter_response"`  // default true
	RedactLogs      *bool `yaml:"redact_logs"`      // default true
}

type SensitiveRulesConfig struct {
	Password    *bool                       `yaml:"password"`     // default true
	Secrets     *bool                       `yaml:"secrets"`      // default true
	PII         *bool                       `yaml:"pii"`          // default true
	HighEntropy *bool                       `yaml:"high_entropy"` // default false
	Custom      []SensitiveCustomRuleConfig `yaml:"custom"`
}

type SensitiveCustomRuleConfig struct {
	Name    string `yaml:"name"`
	Enabled *bool  `yaml:"enabled"` // default true
	Pattern string `yaml:"pattern"`
	Replace string `yaml:"replace"` // token (default, reversible) or redact
}

type SensitiveLimitsConfig struct {
	MaxTokens         int `yaml:"max_tokens"`          // max distinct request vault entries, default 10000
	MaxBytes          int `yaml:"max_bytes"`           // max original bytes stored in vault, default 1MiB
	StreamWindowBytes int `yaml:"stream_window_bytes"` // cross-chunk detection window, default 256
}

const (
	DefaultSensitiveMaxTokens         = 10000
	DefaultSensitiveMaxBytes          = 1 << 20
	DefaultSensitiveStreamWindowBytes = 256
	MinSensitiveStreamWindowBytes     = 16
)

type SensitiveCustomRuleResolved struct {
	Name    string
	Pattern string
	Replace string
}

type SensitiveFilterResolved struct {
	Enabled           bool
	RequestEnabled    bool
	RestoreResponse   bool
	FilterResponse    bool
	RedactLogs        bool
	Password          bool
	Secrets           bool
	PII               bool
	HighEntropy       bool
	Custom            []SensitiveCustomRuleResolved
	MaxTokens         int
	MaxBytes          int
	StreamWindowBytes int
}

func boolDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

// Resolved applies defaults to the raw sensitive filter configuration.
func (s SensitiveFilterConfig) Resolved() SensitiveFilterResolved {
	r := SensitiveFilterResolved{
		Enabled:           s.Enabled,
		RequestEnabled:    boolDefault(s.Request.Enabled, true),
		RestoreResponse:   boolDefault(s.Request.RestoreResponse, true),
		FilterResponse:    boolDefault(s.Request.FilterResponse, true),
		RedactLogs:        boolDefault(s.Request.RedactLogs, true),
		Password:          boolDefault(s.Rules.Password, true),
		Secrets:           boolDefault(s.Rules.Secrets, true),
		PII:               boolDefault(s.Rules.PII, true),
		HighEntropy:       boolDefault(s.Rules.HighEntropy, false),
		MaxTokens:         s.Limits.MaxTokens,
		MaxBytes:          s.Limits.MaxBytes,
		StreamWindowBytes: s.Limits.StreamWindowBytes,
	}
	if r.MaxTokens <= 0 {
		r.MaxTokens = DefaultSensitiveMaxTokens
	}
	if r.MaxBytes <= 0 {
		r.MaxBytes = DefaultSensitiveMaxBytes
	}
	if r.StreamWindowBytes <= 0 {
		r.StreamWindowBytes = DefaultSensitiveStreamWindowBytes
	}
	for _, cr := range s.Rules.Custom {
		if !boolDefault(cr.Enabled, true) {
			continue
		}
		replace := cr.Replace
		if replace == "" {
			replace = "token"
		}
		r.Custom = append(r.Custom, SensitiveCustomRuleResolved{
			Name:    cr.Name,
			Pattern: cr.Pattern,
			Replace: replace,
		})
	}
	return r
}

var (
	sensitiveCustomNamePattern        = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
	sensitiveCustomNumericSuffixRegex = regexp.MustCompile(`_[0-9]+$`)
)

// normalizeSensitiveRuleName mirrors sensitive.sanitizeTypeName so config
// validation catches names that compile to the same entity type.
func normalizeSensitiveRuleName(name string) string {
	var b strings.Builder
	prevUnderscore := false
	for _, r := range strings.ToUpper(strings.TrimSpace(name)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevUnderscore = false
		} else if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		out = "RULE"
	}
	return out
}

// Validate checks custom rules and limits for the sensitive filter.
func (s *SensitiveFilterConfig) Validate() error {
	if s.Limits.MaxTokens < 0 {
		return fmt.Errorf("sensitive_filter.limits.max_tokens must not be negative")
	}
	if s.Limits.MaxBytes < 0 {
		return fmt.Errorf("sensitive_filter.limits.max_bytes must not be negative")
	}
	if s.Limits.StreamWindowBytes < 0 {
		return fmt.Errorf("sensitive_filter.limits.stream_window_bytes must not be negative")
	}
	if s.Limits.StreamWindowBytes > 0 && s.Limits.StreamWindowBytes < MinSensitiveStreamWindowBytes {
		return fmt.Errorf("sensitive_filter.limits.stream_window_bytes must be at least %d", MinSensitiveStreamWindowBytes)
	}
	seen := make(map[string]bool, len(s.Rules.Custom))
	for i, rule := range s.Rules.Custom {
		name := strings.TrimSpace(rule.Name)
		if name == "" {
			return fmt.Errorf("sensitive_filter.rules.custom[%d]: name is required", i)
		}
		if !sensitiveCustomNamePattern.MatchString(name) {
			return fmt.Errorf("sensitive_filter.rules.custom[%d]: invalid name %q (use letters, digits, '_' or '-')", i, rule.Name)
		}
		key := normalizeSensitiveRuleName(name)
		if seen[key] {
			return fmt.Errorf("sensitive_filter.rules.custom[%d]: duplicate rule name %q", i, name)
		}
		seen[key] = true
		if sensitiveCustomNumericSuffixRegex.MatchString(key) {
			return fmt.Errorf("sensitive_filter.rules.custom[%d]: rule name %q must not end with _<digits> (conflicts with token format)", i, name)
		}
		if rule.Pattern == "" {
			return fmt.Errorf("sensitive_filter.rules.custom[%d]: pattern is required", i)
		}
		if _, err := regexp.Compile(rule.Pattern); err != nil {
			return fmt.Errorf("sensitive_filter.rules.custom[%d]: invalid pattern: %w", i, err)
		}
		switch rule.Replace {
		case "", "token", "redact":
		default:
			return fmt.Errorf("sensitive_filter.rules.custom[%d]: unsupported replace mode %q", i, rule.Replace)
		}
	}
	return nil
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse decodes and validates a YAML configuration document.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if cfg.ModelAliases == nil {
		cfg.ModelAliases = make(map[string]string)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks configuration values that would otherwise cause confusing
// runtime failures (missing default channel, duplicate or unknown formats,
// malformed durations, etc.).
func (cfg *Config) Validate() error {
	if cfg == nil {
		return fmt.Errorf("config is nil")
	}

	seen := make(map[string]bool, len(cfg.Channels))
	for i, ch := range cfg.Channels {
		if ch.Name == "" {
			return fmt.Errorf("channels[%d]: name is required", i)
		}
		if seen[ch.Name] {
			return fmt.Errorf("duplicate channel name %q", ch.Name)
		}
		seen[ch.Name] = true
		switch ch.Format {
		case "", "openai", "claude", "gemini", "gemini_to_openai", "openai_to_gemini",
			"claude_to_openai", "responses", "responses_compact", "responses_to_claude":
		default:
			return fmt.Errorf("channel %q: unsupported format %q", ch.Name, ch.Format)
		}
		switch ch.Passthrough {
		case "", "auto", "always", "never":
		default:
			return fmt.Errorf("channel %q: unsupported passthrough mode %q", ch.Name, ch.Passthrough)
		}
	}

	if len(cfg.Channels) > 0 {
		if cfg.DefaultChannel == "" {
			return fmt.Errorf("default_channel is required when channels are configured")
		}
		if !seen[cfg.DefaultChannel] {
			return fmt.Errorf("default_channel %q does not match any channel", cfg.DefaultChannel)
		}
	} else if cfg.DefaultChannel != "" {
		return fmt.Errorf("default_channel %q set but no channels are configured", cfg.DefaultChannel)
	}

	if err := validateDuration("server.timeout", cfg.Server.Timeout, true); err != nil {
		return err
	}
	if err := validateDuration("stats.interval", cfg.Stats.Interval, false); err != nil {
		return err
	}
	if cfg.HealthCheck.Enabled {
		if err := validateDuration("health_check.interval", cfg.HealthCheck.Interval, false); err != nil {
			return err
		}
		if err := validateDuration("health_check.timeout", cfg.HealthCheck.Timeout, false); err != nil {
			return err
		}
	}
	if err := validateDuration("circuit_breaker.timeout", cfg.CircuitBreaker.Timeout, false); err != nil {
		return err
	}
	if err := validateDuration("server.shutdown_timeout", cfg.Server.ShutdownTimeout, false); err != nil {
		return err
	}
	if err := validateDuration("server.watch_interval", cfg.Server.WatchInterval, false); err != nil {
		return err
	}
	if err := validateDuration("server.stream_idle_timeout", cfg.Server.StreamIdleTimeout, true); err != nil {
		return err
	}
	switch cfg.Routing.Strategy {
	case "", "priority", "weighted", "round_robin", "least_connections", "random":
	default:
		return fmt.Errorf("routing.strategy %q is not supported", cfg.Routing.Strategy)
	}
	for i := range cfg.Channels {
		ch := &cfg.Channels[i]
		if ch.Weight < 0 {
			return fmt.Errorf("channel %q: weight must not be negative", ch.Name)
		}
		if ch.MaxConcurrent < 0 {
			return fmt.Errorf("channel %q: max_concurrent must not be negative", ch.Name)
		}
		for j, key := range ch.APIKeys {
			if strings.TrimSpace(key) == "" {
				return fmt.Errorf("channel %q: api_keys[%d] must not be empty", ch.Name, j)
			}
		}
		if err := validateDuration(fmt.Sprintf("channel %q key_cooldown", ch.Name), ch.KeyCooldown, true); err != nil {
			return err
		}
	}
	if err := validateFallbackModels(cfg.FallbackModels); err != nil {
		return err
	}
	if err := cfg.HeaderPolicy.Validate(); err != nil {
		return err
	}
	for i := range cfg.APIKeys {
		ak := &cfg.APIKeys[i]
		if ak.RPM < 0 || ak.TPM < 0 || ak.DailyTokenQuota < 0 || ak.MonthlyTokenQuota < 0 {
			return fmt.Errorf("api_keys[%d]: rate limits and quotas must not be negative", i)
		}
	}
	if err := validateDuration("retry.initial_backoff", cfg.Retry.InitialBackoff, true); err != nil {
		return err
	}
	if err := validateDuration("retry.max_backoff", cfg.Retry.MaxBackoff, true); err != nil {
		return err
	}
	if cfg.Retry.Multiplier < 0 {
		return fmt.Errorf("retry.multiplier must not be negative")
	}
	if cfg.Retry.Jitter < 0 || cfg.Retry.Jitter > 1 {
		return fmt.Errorf("retry.jitter must be between 0 and 1")
	}
	if cfg.Proxy.Enabled {
		if cfg.Proxy.Type != "" && cfg.Proxy.Type != "socks5" {
			return fmt.Errorf("proxy.type %q is not supported", cfg.Proxy.Type)
		}
		if cfg.Proxy.Addr == "" {
			return fmt.Errorf("proxy.addr is required when proxy is enabled")
		}
	}
	if cfg.Retry.MaxAttempts < 0 {
		return fmt.Errorf("retry.max_attempts must not be negative")
	}
	if cfg.Stats.RequestCount < 0 {
		return fmt.Errorf("stats.request_count must not be negative")
	}
	if cfg.CircuitBreaker.FailThreshold < 0 || cfg.CircuitBreaker.HalfOpenMax < 0 {
		return fmt.Errorf("circuit_breaker thresholds must not be negative")
	}
	if cfg.HealthCheck.UnhealthyThreshold < 0 || cfg.HealthCheck.HealthyThreshold < 0 {
		return fmt.Errorf("health_check thresholds must not be negative")
	}
	if cfg.Log.MaxFiles < 0 {
		return fmt.Errorf("log.max_files must not be negative")
	}
	if err := cfg.SensitiveFilter.Validate(); err != nil {
		return err
	}
	if err := cfg.Storage.Validate(); err != nil {
		return err
	}
	if err := cfg.ResponseCache.Validate(); err != nil {
		return err
	}
	if err := cfg.PromptCache.Validate(); err != nil {
		return err
	}
	return nil
}

func validateDuration(name, value string, allowZero bool) error {
	if value == "" {
		return nil
	}
	if allowZero && value == "0" {
		return nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("%s: invalid duration %q: %w", name, value, err)
	}
	if d < 0 || (!allowZero && d == 0) {
		return fmt.Errorf("%s: duration must be positive", name)
	}
	return nil
}

var (
	headerNamePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	headerGlobPattern  = regexp.MustCompile(`^[A-Za-z0-9*][A-Za-z0-9_.*-]*$`)
	versionStringRegex = regexp.MustCompile(`^v?[0-9]+(\.[0-9]+)*$`)
)

func validateFallbackModels(m map[string][]string) error {
	for from, targets := range m {
		from = strings.TrimSpace(from)
		if from == "" {
			return fmt.Errorf("fallback_models: model key must not be empty")
		}
		if len(targets) == 0 {
			return fmt.Errorf("fallback_models[%q]: at least one fallback model is required", from)
		}
		for i, target := range targets {
			target = strings.TrimSpace(target)
			if target == "" {
				return fmt.Errorf("fallback_models[%q][%d]: model must not be empty", from, i)
			}
			if strings.EqualFold(target, from) {
				return fmt.Errorf("fallback_models[%q][%d]: model must not reference itself", from, i)
			}
		}
	}
	return nil
}

// Validate checks header policy rules, patterns and version bounds.
func (h *HeaderPolicyConfig) Validate() error {
	switch strings.ToLower(strings.TrimSpace(h.DefaultAction)) {
	case "", "allow", "deny":
	default:
		return fmt.Errorf("header_policy.default_action %q is not supported (use allow or deny)", h.DefaultAction)
	}
	if err := validateHeaderOps("header_policy", h.RemoveHeaders, h.SetHeaders, h.ReplaceHeaders, true); err != nil {
		return err
	}
	for i, rule := range h.Rules {
		prefix := fmt.Sprintf("header_policy.rules[%d]", i)
		if rule.Agent != "" {
			if _, err := globMatchPattern(rule.Agent); err != nil {
				return fmt.Errorf("%s: invalid agent pattern %q: %w", prefix, rule.Agent, err)
			}
		}
		switch strings.ToLower(strings.TrimSpace(rule.Action)) {
		case "", "allow", "deny":
		default:
			return fmt.Errorf("%s: action %q is not supported (use allow or deny)", prefix, rule.Action)
		}
		if rule.Status != 0 && (rule.Status < 400 || rule.Status > 599) {
			return fmt.Errorf("%s: status must be between 400 and 599", prefix)
		}
		for name, v := range map[string]string{"min_version": rule.MinVersion, "max_version": rule.MaxVersion} {
			if v != "" && !versionStringRegex.MatchString(strings.TrimSpace(v)) {
				return fmt.Errorf("%s: invalid %s %q", prefix, name, v)
			}
		}
		if err := validateHeaderOps(prefix, rule.RemoveHeaders, rule.SetHeaders, rule.ReplaceHeaders, false); err != nil {
			return err
		}
	}
	return nil
}

func validateHeaderOps(prefix string, remove []string, set map[string]string, replace []HeaderReplaceConfig, allowGlobRemove bool) error {
	for i, name := range remove {
		name = strings.TrimSpace(name)
		if name == "" {
			return fmt.Errorf("%s.remove_headers[%d]: header name is required", prefix, i)
		}
		if allowGlobRemove {
			if !headerGlobPattern.MatchString(name) {
				return fmt.Errorf("%s.remove_headers[%d]: invalid header pattern %q", prefix, i, name)
			}
		} else if !headerGlobPattern.MatchString(name) {
			return fmt.Errorf("%s.remove_headers[%d]: invalid header pattern %q", prefix, i, name)
		}
	}
	for name := range set {
		if !headerNamePattern.MatchString(strings.TrimSpace(name)) {
			return fmt.Errorf("%s.set_headers: invalid header name %q", prefix, name)
		}
	}
	for i, rep := range replace {
		if !headerNamePattern.MatchString(strings.TrimSpace(rep.Header)) {
			return fmt.Errorf("%s.replace_headers[%d]: invalid header name %q", prefix, i, rep.Header)
		}
		if rep.Pattern == "" {
			return fmt.Errorf("%s.replace_headers[%d]: pattern is required", prefix, i)
		}
		if _, err := regexp.Compile(rep.Pattern); err != nil {
			return fmt.Errorf("%s.replace_headers[%d]: invalid pattern: %w", prefix, i, err)
		}
	}
	return nil
}

func globMatchPattern(pattern string) (func(string) bool, error) {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if pattern == "" {
		return nil, fmt.Errorf("empty pattern")
	}
	expr := "^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$"
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	return func(s string) bool {
		return re.MatchString(strings.ToLower(strings.TrimSpace(s)))
	}, nil
}
