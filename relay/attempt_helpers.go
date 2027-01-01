package relay

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/metrics"
)

func resolveExplicitChannel(c *gin.Context) *config.ChannelConfig {
	if name := c.GetHeader("X-Channel"); name != "" {
		if found := channel.GetByName(name); found != nil {
			return found
		}
	}
	if targetFormat := c.GetHeader("X-Target-Format"); targetFormat != "" {
		if found := channel.GetByFormat(targetFormat); found != nil {
			return found
		}
	}
	return nil
}

// buildRelayCandidates orders candidate channels for a model, honoring explicit
// routing headers, defaults, retry failover and non-retry single-channel mode.
func buildRelayCandidates(c *gin.Context, cfg *config.Config, model string, defaultCh, explicitCh *config.ChannelConfig, resolved []*config.ChannelConfig) []*config.ChannelConfig {
	var candidates []*config.ChannelConfig
	if explicitCh != nil {
		candidates = []*config.ChannelConfig{explicitCh}
		if cfg.Retry.Enabled {
			fallback := resolved
			if len(fallback) == 0 {
				fallback = channel.GetOrderedChannels(true)
			}
			for _, rc := range channel.OrderChannels(fallback, model, cfg.Routing.Strategy) {
				if rc.Name != explicitCh.Name {
					candidates = append(candidates, rc)
				}
			}
		}
	} else {
		candidates = resolved
		if len(candidates) == 0 && defaultCh != nil {
			candidates = []*config.ChannelConfig{defaultCh}
		}
		if len(candidates) > 0 {
			candidates = channel.OrderChannels(candidates, model, cfg.Routing.Strategy)
		}
	}
	if cfg.Retry.Enabled && len(candidates) > 0 {
		seen := make(map[string]bool, len(candidates))
		for _, ch := range candidates {
			seen[ch.Name] = true
		}
		var extras []*config.ChannelConfig
		for _, ch := range channel.GetOrderedChannels(true) {
			if !seen[ch.Name] {
				extras = append(extras, ch)
			}
		}
		candidates = append(candidates, channel.OrderChannels(extras, model, cfg.Routing.Strategy)...)
	}
	if !cfg.Retry.Enabled && len(candidates) > 1 {
		candidates = candidates[:1]
	}
	return candidates
}

func buildPassthroughCandidates(c *gin.Context, cfg *config.Config, clientAPIKey, model string, explicitCh *config.ChannelConfig) []*config.ChannelConfig {
	candidates, _, _ := channel.ResolveChannelCandidates(clientAPIKey, model)
	if explicitCh != nil {
		rest := make([]*config.ChannelConfig, 0, len(candidates))
		for _, ch := range candidates {
			if ch.Name != explicitCh.Name {
				rest = append(rest, ch)
			}
		}
		candidates = append([]*config.ChannelConfig{explicitCh}, channel.OrderChannels(rest, model, cfg.Routing.Strategy)...)
	} else {
		if len(candidates) == 0 {
			if def := channel.GetDefault(); def != nil {
				candidates = []*config.ChannelConfig{def}
			}
		}
		candidates = channel.OrderChannels(candidates, model, cfg.Routing.Strategy)
	}
	if !cfg.Retry.Enabled && len(candidates) > 1 {
		candidates = candidates[:1]
	}
	return candidates
}

func fallbackModelsFor(cfg *config.Config, model string) []string {
	if cfg == nil || len(cfg.FallbackModels) == 0 || model == "" {
		return nil
	}
	targets := cfg.FallbackModels[model]
	if len(targets) == 0 {
		if resolved := channel.ResolveModelAlias(model); resolved != model {
			targets = cfg.FallbackModels[resolved]
		}
	}
	if len(targets) == 0 {
		return nil
	}
	out := make([]string, 0, len(targets))
	for _, target := range targets {
		target = strings.TrimSpace(target)
		if target != "" {
			out = append(out, target)
		}
	}
	return out
}

// buildAttemptModels returns the primary model followed by configured fallback
// models allowed for the API key. Denied fallback models are skipped so a
// fallback attempt can never bypass API key model restrictions.
func buildAttemptModels(cfg *config.Config, ak *config.APIKeyConfig, originModel, requestID string) []string {
	attemptModels := []string{originModel}
	seenModels := map[string]bool{originModel: true}
	for _, fm := range fallbackModelsFor(cfg, originModel) {
		fm = strings.TrimSpace(fm)
		if fm == "" || seenModels[fm] {
			continue
		}
		seenModels[fm] = true
		if ak != nil {
			if err := channel.CheckAPIKeyModelPermission(ak, fm); err != nil {
				logger.Request(requestID).Warn("fallback model rejected by API key policy",
					logger.Fields{"model": originModel, "fallback_model": fm, "error": err.Error()})
				continue
			}
		}
		attemptModels = append(attemptModels, fm)
	}
	return attemptModels
}

func shouldRotateUpstreamKey(info *RelayInfo, ch *config.ChannelConfig, status int) bool {
	if ch == nil || len(channel.EffectiveChannelKeys(ch)) <= 1 || !channel.ShouldCoolDownKey(status) {
		return false
	}
	if info != nil && info.keyPoolRotationChecked && !info.keyPoolCanRotate {
		return false
	}
	return true
}

// runChannelAttemptWithKeys executes fn for a channel, rotating through the
// channel's upstream key pool on auth/quota/rate-limit failures.
func runChannelAttemptWithKeys(c *gin.Context, info *RelayInfo, ch *config.ChannelConfig, fn func() error) error {
	totalKeys := len(channel.EffectiveChannelKeys(ch))
	excluded := make(map[string]bool)
	var lastErr error
	for {
		key, wait, ok := channel.AcquireChannelKeyExcluding(ch.Name, excluded)
		if !ok {
			if lastErr != nil {
				return lastErr
			}
			return fmt.Errorf("no upstream key available for channel %s", ch.Name)
		}
		if wait > 0 && len(excluded) > 0 {
			if lastErr != nil {
				return lastErr
			}
			return fmt.Errorf("all upstream keys cooling down for channel %s (%s remaining)", ch.Name, wait.Round(time.Millisecond))
		}
		info.APIKey = key
		info.LastUpstreamStatusCode = 0
		info.keyPoolRotationChecked = true
		info.keyPoolCanRotate = totalKeys > 1 && channel.AvailableKeyCountExcluding(ch.Name, excluded) > 1
		err := fn()
		status := info.LastUpstreamStatusCode
		if err != nil && status > 0 && channel.ShouldCoolDownKey(status) {
			channel.MarkChannelKeyFailure(ch.Name, key, 0)
			if info.keyPoolCanRotate && totalKeys > 1 && len(excluded) < totalKeys && !c.Writer.Written() {
				excluded[key] = true
				if len(excluded) < totalKeys {
					info.RetryCount++
					reason := "key_" + strconv.Itoa(status)
					metrics.RecordRetry(ch.Name, reason)
					metrics.RecordModelRetry(info.OriginModel, ch.Name, reason)
					logger.Request(info.RequestID).Warn("upstream key failure, rotating key",
						logger.Fields{"channel": ch.Name, "status": status, "tried": len(excluded)})
					lastErr = err
					continue
				}
			}
			return err
		}
		if err == nil && status < 400 {
			channel.MarkChannelKeySuccess(ch.Name, key)
		} else if channel.ShouldCoolDownKey(status) {
			channel.MarkChannelKeyFailure(ch.Name, key, 0)
		}
		return err
	}
}

// rewritePassthroughFallbackBody rewrites the model field of a JSON passthrough
// body when a fallback model is active.
func rewritePassthroughFallbackBody(body []byte, info *RelayInfo, model string) []byte {
	if info == nil || info.UpstreamModelOverride == "" {
		return body
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return body
	}
	obj["model"] = resolveUpstreamModel(info, model)
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}
