package channel

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/llm-proxy/config"
	"github.com/llm-proxy/metrics"
)

type Manager struct {
	channels       map[string]*config.ChannelConfig
	defaultChannel string
	apiKeys        map[string]*config.APIKeyConfig
	cfg            *config.Config
	mu             sync.RWMutex

	sortedChannelNames []string
	channelsByModel    map[string][]*config.ChannelConfig
	channelByAPIKey    map[string]*config.ChannelConfig
	channelByFormat    map[string]*config.ChannelConfig
	apiKeyPatterns     map[*config.APIKeyConfig][]string
}

var manager = &Manager{
	channels: make(map[string]*config.ChannelConfig),
	apiKeys:  make(map[string]*config.APIKeyConfig),
}

func Init(cfg *config.Config) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	manager.mu.Lock()
	manager.channels = make(map[string]*config.ChannelConfig, len(cfg.Channels))
	manager.apiKeys = make(map[string]*config.APIKeyConfig, len(cfg.APIKeys))
	manager.defaultChannel = cfg.DefaultChannel
	manager.cfg = cfg
	names := make([]string, 0, len(cfg.Channels))
	for i := range cfg.Channels {
		ch := &cfg.Channels[i]
		manager.channels[ch.Name] = ch
		names = append(names, ch.Name)
		metrics.SetChannelHealth(ch.Name, string(GetHealthStatus(ch.Name)))
	}
	sort.Strings(names)
	manager.sortedChannelNames = names
	channelsByModel := make(map[string][]*config.ChannelConfig)
	channelByAPIKey := make(map[string]*config.ChannelConfig)
	channelByFormat := make(map[string]*config.ChannelConfig)
	for _, name := range names {
		ch := manager.channels[name]
		seenModels := make(map[string]bool, len(ch.Models))
		for _, m := range ch.Models {
			if seenModels[m] {
				continue
			}
			seenModels[m] = true
			channelsByModel[m] = append(channelsByModel[m], ch)
		}
		for _, key := range EffectiveChannelKeys(ch) {
			if key == "" {
				continue
			}
			if _, exists := channelByAPIKey[key]; !exists {
				channelByAPIKey[key] = ch
			}
		}
		if _, exists := channelByFormat[ch.Format]; !exists {
			channelByFormat[ch.Format] = ch
		}
	}
	manager.channelsByModel = channelsByModel
	manager.channelByAPIKey = channelByAPIKey
	manager.channelByFormat = channelByFormat
	apiKeyPatterns := make(map[*config.APIKeyConfig][]string, len(cfg.APIKeys))
	for i := range cfg.APIKeys {
		k := &cfg.APIKeys[i]
		manager.apiKeys[k.Key] = k
		patterns := make([]string, 0, len(k.Channels))
		for p := range k.Channels {
			patterns = append(patterns, p)
		}
		sort.Slice(patterns, func(a, b int) bool {
			if len(patterns[a]) != len(patterns[b]) {
				return len(patterns[a]) > len(patterns[b])
			}
			return patterns[a] < patterns[b]
		})
		apiKeyPatterns[k] = patterns
	}
	manager.apiKeyPatterns = apiKeyPatterns
	initChannelConcurrency(cfg.Channels)
	initChannelKeyPools(cfg.Channels)
	resetLoadBalancerState()
	manager.mu.Unlock()
}

// ResolveAPIKey returns the channel config for a given API key and model
// Supports model-based routing: different models can go to different channels
// If no API key config matches, falls back to channel lookup or default
// Model aliases are resolved before channel selection to ensure correct routing
func ResolveAPIKey(apiKey, model string) (*config.ChannelConfig, *config.APIKeyConfig, string) {
	candidates, ak, name := ResolveChannelCandidates(apiKey, model)
	if len(candidates) > 0 {
		return candidates[0], ak, name
	}
	return nil, ak, name
}

// ResolveChannelCandidates returns all channels eligible for an API key and
// model, in configuration order. The caller can then apply health checks,
// priority and load-balancing strategy before trying channels in order.
func ResolveChannelCandidates(apiKey, model string) ([]*config.ChannelConfig, *config.APIKeyConfig, string) {
	manager.mu.RLock()
	defer manager.mu.RUnlock()

	// Check if this is a configured API key
	if ak, ok := manager.apiKeys[apiKey]; ok {
		resolvedModel := resolveModelAliasLocked(model)
		// Explicit model -> channel mapping wins. Check the raw model first,
		// then the alias-resolved model.
		if names := resolveChannelNamesForModel(ak, manager.apiKeyPatterns[ak], model); len(names) > 0 {
			if chs := channelsByNamesLocked(names); len(chs) > 0 {
				return chs, ak, ak.Name
			}
		}
		if resolvedModel != model {
			if names := resolveChannelNamesForModel(ak, manager.apiKeyPatterns[ak], resolvedModel); len(names) > 0 {
				if chs := channelsByNamesLocked(names); len(chs) > 0 {
					return chs, ak, ak.Name
				}
			}
		}
		if chs := channelsForModelLocked(resolvedModel); len(chs) > 0 {
			return chs, ak, ak.Name
		}
		if ch := manager.channels[manager.defaultChannel]; ch != nil {
			return []*config.ChannelConfig{ch}, ak, ak.Name
		}
		return nil, ak, ak.Name
	}

	// Check if it matches a channel's API key (pass-through mode). An empty
	// client key must not match channels that have no upstream API key,
	// otherwise model routing and load balancing would always pick one.
	if apiKey != "" {
		if ch := manager.channelByAPIKey[apiKey]; ch != nil {
			return []*config.ChannelConfig{ch}, nil, ch.Name
		}
	}

	// No match - route by model if possible, otherwise default channel.
	resolvedModel := resolveModelAliasLocked(model)
	if chs := channelsForModelLocked(resolvedModel); len(chs) > 0 {
		return chs, nil, ""
	}
	if ch := manager.channels[manager.defaultChannel]; ch != nil {
		return []*config.ChannelConfig{ch}, nil, ""
	}
	return nil, nil, ""
}

// resolveChannelNamesForModel returns all channels mapped to the first matching
// model pattern, preserving the configured slice order.
func resolveChannelNamesForModel(ak *config.APIKeyConfig, patterns []string, model string) []string {
	if ak == nil || len(ak.Channels) == 0 {
		return nil
	}
	if patterns == nil {
		patterns = make([]string, 0, len(ak.Channels))
		for k := range ak.Channels {
			patterns = append(patterns, k)
		}
		sort.Slice(patterns, func(i, j int) bool {
			if len(patterns[i]) != len(patterns[j]) {
				return len(patterns[i]) > len(patterns[j])
			}
			return patterns[i] < patterns[j]
		})
	}
	for _, pattern := range patterns {
		if modelMatch(pattern, model) && len(ak.Channels[pattern]) > 0 {
			return ak.Channels[pattern]
		}
	}
	return nil
}

func channelsByNamesLocked(names []string) []*config.ChannelConfig {
	result := make([]*config.ChannelConfig, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if seen[name] {
			continue
		}
		if ch := manager.channels[name]; ch != nil {
			seen[name] = true
			result = append(result, ch)
		}
	}
	return result
}

// channelsForModelLocked returns every channel that lists model, sorted by
// channel name for deterministic priority ties.
func channelsForModelLocked(model string) []*config.ChannelConfig {
	if model == "" {
		return nil
	}
	chs := manager.channelsByModel[model]
	if len(chs) == 0 {
		return nil
	}
	return append([]*config.ChannelConfig(nil), chs...)
}

// resolveChannelForModel determines which channel to use based on model
// If no model->channel mapping matches, uses default channel
func resolveChannelForModel(ak *config.APIKeyConfig, model string) string {
	// First check explicit model->channel mappings
	if len(ak.Channels) > 0 {
		// Sort keys by length (descending) to match longest prefix first
		keys := make([]string, 0, len(ak.Channels))
		for k := range ak.Channels {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			return len(keys[i]) > len(keys[j])
		})
		for _, pattern := range keys {
			if modelMatch(pattern, model) {
				channelNames := ak.Channels[pattern]
				if len(channelNames) > 0 {
					return channelNames[0]
				}
			}
		}
	}

	// No model-based routing - return empty to let caller use default
	return ""
}

// modelMatch checks if a pattern matches a model name
// Supports wildcard with * suffix, e.g. "claude-*" matches "claude-haiku-4-5"
func modelMatch(pattern, model string) bool {
	if pattern == model {
		return true
	}
	if strings.HasSuffix(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(model, prefix)
	}
	return false
}

// GetAPIKeyConfig returns the API key config for a given API key
func GetAPIKeyConfig(apiKey string) *config.APIKeyConfig {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.apiKeys[apiKey]
}

// CheckAPIKeyModelPermission returns error if the model is not allowed for this API key.
// Both the requested model name and its resolved alias are checked so denied
// aliases cannot bypass restrictions and allowed aliases are honored.
func CheckAPIKeyModelPermission(ak *config.APIKeyConfig, model string) error {
	resolved := ResolveModelAlias(model)
	candidates := []string{model}
	if resolved != model {
		candidates = append(candidates, resolved)
	}
	if len(ak.Denied) > 0 {
		for _, denied := range ak.Denied {
			for _, m := range candidates {
				if denied == m {
					return fmt.Errorf("model %s is not allowed for API key %s", model, ak.Name)
				}
			}
		}
	}
	if len(ak.Allowed) > 0 {
		for _, allowed := range ak.Allowed {
			for _, m := range candidates {
				if allowed == m {
					return nil
				}
			}
		}
		return fmt.Errorf("model %s is not in the allowed list for API key %s", model, ak.Name)
	}
	return nil
}

// isModelDenied reports whether model or its resolved alias is in ak.Denied.
// Caller must not hold manager.mu (it uses the config map directly).
func isModelDenied(ak *config.APIKeyConfig, model string) bool {
	if len(ak.Denied) == 0 {
		return false
	}
	resolved := model
	if manager.cfg != nil && manager.cfg.ModelAliases != nil {
		if alias, ok := manager.cfg.ModelAliases[model]; ok && alias != "" {
			resolved = alias
		}
	}
	for _, denied := range ak.Denied {
		if denied == model || denied == resolved {
			return true
		}
	}
	return false
}

func GetByAPIKey(apiKey string) *config.ChannelConfig {
	manager.mu.RLock()
	defer manager.mu.RUnlock()

	if apiKey != "" {
		if ch := manager.channelByAPIKey[apiKey]; ch != nil {
			return ch
		}
	}
	return manager.channels[manager.defaultChannel]
}

func GetByName(name string) *config.ChannelConfig {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.channels[name]
}

func GetByFormat(format string) *config.ChannelConfig {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.channelByFormat[format]
}

func GetDefault() *config.ChannelConfig {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.channels[manager.defaultChannel]
}

func GetAllChannels() map[string]*config.ChannelConfig {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	result := make(map[string]*config.ChannelConfig)
	for k, v := range manager.channels {
		result[k] = v
	}
	return result
}

// getChannelForModel returns the first channel that has the given model in its models list.
// If no channel has the model, returns nil.
func getChannelForModel(model string) *config.ChannelConfig {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return getChannelForModelLocked(model)
}

// getChannelForModelLocked is the lock-free implementation of getChannelForModel.
// Caller must hold manager.mu.
func getChannelForModelLocked(model string) *config.ChannelConfig {
	if chs := channelsForModelLocked(model); len(chs) > 0 {
		return chs[0]
	}
	return nil
}

// ResolveModelAlias resolves a model name using global aliases
func ResolveModelAlias(model string) string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return resolveModelAliasLocked(model)
}

// resolveModelAliasLocked is the lock-free implementation of ResolveModelAlias.
// Caller must hold manager.mu.
func resolveModelAliasLocked(model string) string {
	if manager.cfg == nil || manager.cfg.ModelAliases == nil {
		return model
	}
	if alias, ok := manager.cfg.ModelAliases[model]; ok && alias != "" {
		return alias
	}
	return model
}

// IsKeyRecognized returns true if the API key matches either a configured
// api_keys entry or any channel's upstream API key (pass-through mode).
// Empty keys are not recognized.
func IsKeyRecognized(apiKey string) bool {
	if apiKey == "" {
		return false
	}
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	if _, ok := manager.apiKeys[apiKey]; ok {
		return true
	}
	_, ok := manager.channelByAPIKey[apiKey]
	return ok
}

// ValidateAPIKey returns true if the API key is configured in api_keys section.
func ValidateAPIKey(apiKey string) (*config.APIKeyConfig, bool) {
	if apiKey == "" {
		return nil, false
	}
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	ak, ok := manager.apiKeys[apiKey]
	if !ok {
		return nil, false
	}
	return ak, true
}

// GetAllowedModels returns the list of model names an API key is allowed to use.
// If allowed list is empty (full-access), returns all alias + channel models.
// Also includes aliases that resolve to allowed channel models.
func GetAllowedModels(ak *config.APIKeyConfig) []string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()

	// If no allowed list, return all known models (excluding denied ones)
	if len(ak.Allowed) == 0 {
		all := make(map[string]bool)
		// Add all alias keys
		if manager.cfg.ModelAliases != nil {
			for k, v := range manager.cfg.ModelAliases {
				if isModelDenied(ak, k) || (v != "" && isModelDenied(ak, v)) {
					continue
				}
				all[k] = true
			}
		}
		// Add all channel models
		for _, ch := range manager.channels {
			for _, m := range ch.Models {
				if !isModelDenied(ak, m) {
					all[m] = true
				}
			}
		}
		result := make([]string, 0, len(all))
		for k := range all {
			result = append(result, k)
		}
		sort.Strings(result)
		return result
	}

	// Return explicitly allowed models, excluding denied ones
	result := make([]string, 0, len(ak.Allowed))
	for _, m := range ak.Allowed {
		if isModelDenied(ak, m) {
			continue
		}
		result = append(result, m)
	}
	return result
}

// GetAllowedModelsWithAliases returns allowed models plus any aliases that resolve to upstream models in allowed channels.
func GetAllowedModelsWithAliases(ak *config.APIKeyConfig) []string {
	allowed := GetAllowedModels(ak)
	if len(allowed) == 0 {
		return allowed
	}

	allowedSet := make(map[string]bool)
	for _, m := range allowed {
		allowedSet[m] = true
	}

	manager.mu.RLock()
	defer manager.mu.RUnlock()

	// Add any alias that resolves to an allowed model
	if manager.cfg.ModelAliases != nil {
		for aliasKey, aliasVal := range manager.cfg.ModelAliases {
			if aliasVal == "" {
				continue
			}
			if isModelDenied(ak, aliasKey) || isModelDenied(ak, aliasVal) {
				continue
			}
			// If the alias name itself is not in allowed but resolves to a channel model that IS in allowed
			if !allowedSet[aliasKey] {
				// Check if the resolved value is in allowed set or matches a channel model
				if allowedSet[aliasVal] {
					allowedSet[aliasKey] = true
				}
			}
		}
	}

	result := make([]string, 0, len(allowedSet))
	for k := range allowedSet {
		result = append(result, k)
	}
	sort.Strings(result)
	return result
}

// GetAllChannelModels returns all models across all channels.
func GetAllChannelModels() []string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	all := make(map[string]bool)
	for _, ch := range manager.channels {
		for _, m := range ch.Models {
			all[m] = true
		}
	}
	// Add aliases
	if manager.cfg.ModelAliases != nil {
		for k := range manager.cfg.ModelAliases {
			all[k] = true
		}
	}
	result := make([]string, 0, len(all))
	for k := range all {
		result = append(result, k)
	}
	sort.Strings(result)
	return result
}

// GetAllAPIKeys returns all configured API key strings.
func GetAllAPIKeys() []string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	keys := make([]string, 0, len(manager.apiKeys))
	for k := range manager.apiKeys {
		keys = append(keys, k)
	}
	return keys
}

// GetOrderedChannels returns all channels ordered by health status (healthy first),
// excluding channels that are unhealthy when excludeUnhealthy is true.
func GetOrderedChannels(excludeUnhealthy bool) []*config.ChannelConfig {
	manager.mu.RLock()
	names := manager.sortedChannelNames
	channels := make([]*config.ChannelConfig, 0, len(names))
	for _, name := range names {
		if ch := manager.channels[name]; ch != nil {
			channels = append(channels, ch)
		}
	}
	manager.mu.RUnlock()

	if len(channels) == 0 {
		return channels
	}
	statuses := make([]HealthStatus, len(channels))
	for i, ch := range channels {
		statuses[i] = GetHealthStatus(ch.Name)
	}
	rank := func(s HealthStatus) int {
		switch s {
		case Healthy:
			return 2
		case Unknown:
			return 1
		case Unhealthy:
			return 0
		default:
			return 1
		}
	}
	order := make([]int, len(channels))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := order[i], order[j]
		ra, rb := rank(statuses[a]), rank(statuses[b])
		if ra != rb {
			return ra > rb
		}
		return channels[a].Name < channels[b].Name
	})
	ordered := make([]*config.ChannelConfig, len(channels))
	for i, idx := range order {
		ordered[i] = channels[idx]
	}

	if !excludeUnhealthy {
		return ordered
	}

	result := make([]*config.ChannelConfig, 0, len(ordered))
	for i, ch := range ordered {
		if statuses[order[i]] != Unhealthy {
			result = append(result, ch)
		}
	}
	if len(result) == 0 {
		return ordered
	}
	return result
}
