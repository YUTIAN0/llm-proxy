package config

import (
	"fmt"
	"strings"
	"time"
)

// ResponseCacheConfig controls exact-match caching of non-streaming model
// responses on the proxy side.
type ResponseCacheConfig struct {
	Enabled       bool   `yaml:"enabled"`
	TTL           string `yaml:"ttl"`             // entry lifetime, default "5m"
	MaxEntries    int    `yaml:"max_entries"`     // max cached responses, default 1000
	MaxEntryBytes int    `yaml:"max_entry_bytes"` // max response body size to cache, default 4 MiB
	MaxTotalBytes int    `yaml:"max_total_bytes"` // max total cached body bytes, default 64 MiB
	Backend       string `yaml:"backend"`         // "memory" (default), "sqlite", or "postgres"
	DSN           string `yaml:"dsn"`             // sqlite file path or postgres DSN
}

const (
	DefaultResponseCacheTTL           = 5 * time.Minute
	DefaultResponseCacheMaxEntries    = 1000
	DefaultResponseCacheMaxEntryBytes = 4 << 20
	DefaultResponseCacheMaxTotalBytes = 64 << 20
)

// ResponseCacheResolved is ResponseCacheConfig with defaults applied.
type ResponseCacheResolved struct {
	Enabled       bool
	TTL           time.Duration
	MaxEntries    int
	MaxEntryBytes int
	MaxTotalBytes int
	Backend       string
	DSN           string
}

// Resolved applies defaults to the response cache configuration.
func (c ResponseCacheConfig) Resolved() ResponseCacheResolved {
	r := ResponseCacheResolved{
		Enabled:       c.Enabled,
		TTL:           DefaultResponseCacheTTL,
		MaxEntries:    c.MaxEntries,
		MaxEntryBytes: c.MaxEntryBytes,
		MaxTotalBytes: c.MaxTotalBytes,
		Backend:       strings.ToLower(strings.TrimSpace(c.Backend)),
		DSN:           strings.TrimSpace(c.DSN),
	}
	if r.Backend == "" {
		r.Backend = "memory"
	}
	if r.MaxEntries <= 0 {
		r.MaxEntries = DefaultResponseCacheMaxEntries
	}
	if r.MaxEntryBytes <= 0 {
		r.MaxEntryBytes = DefaultResponseCacheMaxEntryBytes
	}
	if r.MaxTotalBytes <= 0 {
		r.MaxTotalBytes = DefaultResponseCacheMaxTotalBytes
	}
	if c.TTL != "" {
		if d, err := time.ParseDuration(c.TTL); err == nil && d > 0 {
			r.TTL = d
		}
	}
	return r
}

// Validate checks response cache configuration values.
func (c *ResponseCacheConfig) Validate() error {
	backend := strings.ToLower(strings.TrimSpace(c.Backend))
	if backend == "" {
		backend = "memory"
	}
	switch backend {
	case "memory", "sqlite", "postgres":
	default:
		return fmt.Errorf("response_cache.backend %q is not supported (use memory, sqlite, or postgres)", c.Backend)
	}
	dsn := strings.TrimSpace(c.DSN)
	if dsn != "" && backend == "memory" {
		return fmt.Errorf("response_cache.dsn is not used with memory backend")
	}
	if (backend == "sqlite" || backend == "postgres") && dsn == "" {
		return fmt.Errorf("response_cache.dsn is required when response_cache.backend is %q", backend)
	}
	if c.TTL != "" {
		d, err := time.ParseDuration(c.TTL)
		if err != nil {
			return fmt.Errorf("response_cache.ttl: invalid duration %q: %w", c.TTL, err)
		}
		if d <= 0 {
			return fmt.Errorf("response_cache.ttl must be positive")
		}
	}
	if c.MaxEntries < 0 {
		return fmt.Errorf("response_cache.max_entries must not be negative")
	}
	if c.MaxEntryBytes < 0 {
		return fmt.Errorf("response_cache.max_entry_bytes must not be negative")
	}
	if c.MaxTotalBytes < 0 {
		return fmt.Errorf("response_cache.max_total_bytes must not be negative")
	}
	return nil
}

// PromptCacheConfig controls upstream prompt caching hints (Anthropic
// cache_control breakpoints) injected into converted Claude requests.
type PromptCacheConfig struct {
	Enabled        bool   `yaml:"enabled"`
	TTL            string `yaml:"ttl"`             // "5m" (default) or "1h"
	MaxBreakpoints int    `yaml:"max_breakpoints"` // max cache_control breakpoints, default 4
	InjectSystem   *bool  `yaml:"inject_system"`   // default true
	InjectTools    *bool  `yaml:"inject_tools"`    // default true
	InjectMessages *bool  `yaml:"inject_messages"` // default true
}

const (
	DefaultPromptCacheMaxBreakpoints = 4
	MaxPromptCacheBreakpoints        = 4
)

// PromptCacheResolved is PromptCacheConfig with defaults applied.
type PromptCacheResolved struct {
	Enabled        bool
	TTL            string
	MaxBreakpoints int
	InjectSystem   bool
	InjectTools    bool
	InjectMessages bool
}

// Resolved applies defaults to the prompt cache configuration.
func (c PromptCacheConfig) Resolved() PromptCacheResolved {
	ttl := strings.ToLower(strings.TrimSpace(c.TTL))
	if ttl == "" {
		ttl = "5m"
	}
	maxBP := c.MaxBreakpoints
	if maxBP <= 0 {
		maxBP = DefaultPromptCacheMaxBreakpoints
	}
	return PromptCacheResolved{
		Enabled:        c.Enabled,
		TTL:            ttl,
		MaxBreakpoints: maxBP,
		InjectSystem:   boolDefault(c.InjectSystem, true),
		InjectTools:    boolDefault(c.InjectTools, true),
		InjectMessages: boolDefault(c.InjectMessages, true),
	}
}

// Validate checks prompt cache configuration values.
func (c *PromptCacheConfig) Validate() error {
	ttl := strings.ToLower(strings.TrimSpace(c.TTL))
	switch ttl {
	case "", "5m", "1h":
	default:
		return fmt.Errorf("prompt_cache.ttl %q is not supported (use 5m or 1h)", c.TTL)
	}
	if c.MaxBreakpoints < 0 {
		return fmt.Errorf("prompt_cache.max_breakpoints must not be negative")
	}
	if c.MaxBreakpoints > MaxPromptCacheBreakpoints {
		return fmt.Errorf("prompt_cache.max_breakpoints must not exceed %d", MaxPromptCacheBreakpoints)
	}
	return nil
}
