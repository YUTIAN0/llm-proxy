package main

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/relay"
	"gopkg.in/yaml.v3"
)

const redactedValue = "***REDACTED***"

var (
	dsnCredentialPattern = regexp.MustCompile(`(?i)(password|passwd|pwd)=([^&\s]+)`)
	sensitiveHeaderName  = regexp.MustCompile(`(?i)(authorization|api[-_]?key|token|secret|cookie|password|credential)`)
)

func adminConfigGet(c *gin.Context, cfg *config.Config) {
	if cfg == nil {
		c.JSON(http.StatusOK, gin.H{})
		return
	}
	c.JSON(http.StatusOK, configDocumentMap(redactConfig(cfg)))
}

func adminConfigValidate(c *gin.Context) {
	const maxConfigBytes = 4 << 20
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxConfigBytes+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"valid": false, "error": "failed to read request body"})
		return
	}
	if len(body) > maxConfigBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"valid": false, "error": "config document too large"})
		return
	}
	if _, err := config.Parse(body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"valid": false, "error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"valid": true})
}

func adminCacheStats(c *gin.Context, cfg *config.Config, persist *persistenceHandle) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	statsSnapshot := channel.StatsSnapshot()
	if st := storeFrom(persist); st != nil && cfg != nil && cfg.Stats.Enabled {
		if snap, err := st.StatsSnapshot(ctx, int64(time.Since(processStart).Seconds())); err == nil {
			statsSnapshot = snap
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"response_cache":         relay.ResponseCacheSnapshot(ctx),
		"prompt_cache":           buildPromptCacheStats(cfg, statsSnapshot),
		"key_pools":              channel.ChannelKeyPoolSnapshot(),
		"singleflight_in_flight": relay.ResponseCacheInFlight(),
	})
}

func configDocumentMap(cfg *config.Config) map[string]any {
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	var out map[string]any
	if err := yaml.Unmarshal(raw, &out); err != nil {
		return map[string]any{"error": err.Error()}
	}
	if out == nil {
		out = map[string]any{}
	}
	return out
}

// redactConfig returns a copy of cfg with secret material replaced so the
// document is safe to expose through the admin API.
func redactConfig(cfg *config.Config) *config.Config {
	if cfg == nil {
		return nil
	}
	out := *cfg
	out.Server.AdminKey = maskSecret(out.Server.AdminKey)
	out.Proxy.Password = maskSecret(out.Proxy.Password)
	out.Storage.DSN = redactDSN(out.Storage.DSN)
	out.ResponseCache.DSN = redactDSN(out.ResponseCache.DSN)

	if cfg.Channels != nil {
		out.Channels = make([]config.ChannelConfig, len(cfg.Channels))
		for i, ch := range cfg.Channels {
			copyCh := ch
			copyCh.APIKey = maskSecret(copyCh.APIKey)
			if len(ch.APIKeys) > 0 {
				copyCh.APIKeys = make([]string, len(ch.APIKeys))
				for j, k := range ch.APIKeys {
					copyCh.APIKeys[j] = maskSecret(k)
				}
			}
			if ch.Headers != nil {
				copyCh.Headers = make(map[string]string, len(ch.Headers))
				for k, v := range ch.Headers {
					if sensitiveHeaderName.MatchString(k) {
						v = maskSecret(v)
					}
					copyCh.Headers[k] = v
				}
			}
			out.Channels[i] = copyCh
		}
	}
	if cfg.APIKeys != nil {
		out.APIKeys = make([]config.APIKeyConfig, len(cfg.APIKeys))
		for i, ak := range cfg.APIKeys {
			copyAK := ak
			copyAK.Key = maskSecret(copyAK.Key)
			out.APIKeys[i] = copyAK
		}
	}
	if cfg.FallbackModels != nil {
		out.FallbackModels = make(map[string][]string, len(cfg.FallbackModels))
		for k, v := range cfg.FallbackModels {
			out.FallbackModels[k] = append([]string(nil), v...)
		}
	}
	out.HeaderPolicy = redactHeaderPolicy(cfg.HeaderPolicy)
	return &out
}

func redactHeaderPolicy(hp config.HeaderPolicyConfig) config.HeaderPolicyConfig {
	out := hp
	if hp.SetHeaders != nil {
		out.SetHeaders = redactHeaderMap(hp.SetHeaders)
	}
	if hp.ReplaceHeaders != nil {
		out.ReplaceHeaders = append([]config.HeaderReplaceConfig(nil), hp.ReplaceHeaders...)
	}
	if hp.Rules != nil {
		out.Rules = make([]config.HeaderRuleConfig, len(hp.Rules))
		for i, rule := range hp.Rules {
			copyRule := rule
			if rule.SetHeaders != nil {
				copyRule.SetHeaders = redactHeaderMap(rule.SetHeaders)
			}
			if rule.RemoveHeaders != nil {
				copyRule.RemoveHeaders = append([]string(nil), rule.RemoveHeaders...)
			}
			if rule.ReplaceHeaders != nil {
				copyRule.ReplaceHeaders = append([]config.HeaderReplaceConfig(nil), rule.ReplaceHeaders...)
			}
			out.Rules[i] = copyRule
		}
	}
	if hp.RemoveHeaders != nil {
		out.RemoveHeaders = append([]string(nil), hp.RemoveHeaders...)
	}
	return out
}

func redactHeaderMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		if sensitiveHeaderName.MatchString(k) {
			v = maskSecret(v)
		}
		out[k] = v
	}
	return out
}

func maskSecret(v string) string {
	if strings.TrimSpace(v) == "" {
		return v
	}
	return redactedValue
}

func redactDSN(dsn string) string {
	if strings.TrimSpace(dsn) == "" {
		return dsn
	}
	if strings.Contains(dsn, "://") {
		if u, err := url.Parse(dsn); err == nil {
			if u.User != nil {
				if _, hasPass := u.User.Password(); hasPass {
					u.User = url.UserPassword(u.User.Username(), redactedValue)
				}
			}
			if q := u.Query(); q.Get("password") != "" {
				q.Set("password", redactedValue)
				u.RawQuery = q.Encode()
			}
			return u.String()
		}
	}
	return dsnCredentialPattern.ReplaceAllString(dsn, "${1}="+redactedValue)
}
