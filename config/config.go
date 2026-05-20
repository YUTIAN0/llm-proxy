package config

import (
	"os"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server         ServerConfig    `yaml:"server"`
	Channels       []ChannelConfig `yaml:"channels"`
	DefaultChannel string          `yaml:"default_channel"`
	ModelAliases   map[string]string `yaml:"model_aliases"`
	APIKeys        []APIKeyConfig  `yaml:"api_keys"`
	Proxy          ProxyConfig     `yaml:"proxy"`
	RequireValidKey bool          `yaml:"require_valid_key"` // if true, reject requests with unconfigured API keys
	Stats          StatsConfig     `yaml:"stats"`
	Retry          RetryConfig     `yaml:"retry"`
	ParamOverride  []ParamOverrideRule `yaml:"param_override"`
	HealthCheck    HealthCheckConfig `yaml:"health_check"`
	CircuitBreaker CircuitBreakerConfig `yaml:"circuit_breaker"`
	Log            LogConfig       `yaml:"log"`
}

type ServerConfig struct {
	Port      int         `yaml:"port"`
	TLS       TLSConfig   `yaml:"tls"`
	Timeout   string      `yaml:"timeout"`    // request timeout for upstream, e.g. "30s", "0" to disable
	VerifySSL *bool       `yaml:"verify_ssl"` // verify upstream TLS certificate, default true
}

type TLSConfig struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

type ChannelConfig struct {
	Name       string            `yaml:"name"`
	APIKey     string            `yaml:"api_key"`
	BaseURL    string            `yaml:"base_url"`
	Format     string            `yaml:"format"` // "openai", "claude", "gemini"
	Models     []string          `yaml:"models"`
	Headers    map[string]string `yaml:"headers"` // custom request headers forwarded to upstream
	Passthrough string          `yaml:"passthrough"` // "auto", "always", "never"
}

type APIKeyConfig struct {
	Key      string              `yaml:"key"`
	Name     string              `yaml:"name"`     // human-readable name for logging
	Allowed  []string            `yaml:"allowed"`  // allowed models (empty = all allowed)
	Denied   []string            `yaml:"denied"`   // denied models
	Channels map[string][]string `yaml:"channels"` // model pattern -> channel name mapping (optional, all channels by default)
}

type ProxyConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Type     string `yaml:"type"`     // "socks5"
	Addr     string `yaml:"addr"`     // "host:port"
	Username string `yaml:"username"` // optional
	Password string `yaml:"password"` // optional
}

type StatsConfig struct {
	Enabled       bool   `yaml:"enabled"`
	Interval      string `yaml:"interval"`      // time interval, e.g. "5m", "1h"
	RequestCount  int    `yaml:"request_count"` // trigger after N requests (0=disabled)
}

type RetryConfig struct {
	Enabled     bool     `yaml:"enabled"`
	MaxAttempts int      `yaml:"max_attempts"`
	StatusCodes []int    `yaml:"status_codes"`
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

type LogConfig struct {
	Level      string `yaml:"level"`       // "debug", "info", "warn", "error"
	File       string `yaml:"file"`        // "" = stdout only
	MaxSize    string `yaml:"max_size"`    // e.g. "100MB"
	MaxFiles   int    `yaml:"max_files"`   // rotation count, default 3
	AuditFile  string `yaml:"audit_file"`  // JSONL consumption audit, "" = disabled
	Format     string `yaml:"format"`      // "text" or "json", default "text"
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}

	if cfg.ModelAliases == nil {
		cfg.ModelAliases = make(map[string]string)
	}

	return &cfg, nil
}