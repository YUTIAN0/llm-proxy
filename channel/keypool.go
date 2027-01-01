package channel

import (
	"strings"
	"sync"
	"time"

	"github.com/llm-proxy/config"
)

const defaultKeyCooldown = 60 * time.Second

type keyPool struct {
	keys     []string
	cooldown time.Duration
	next     uint64
	failed   map[string]time.Time
}

var keyPoolState = struct {
	mu    sync.Mutex
	pools map[string]*keyPool
}{
	pools: make(map[string]*keyPool),
}

// EffectiveChannelKeys returns the deduplicated upstream key pool for a channel.
// A channel with no configured keys still yields a single empty key so callers
// can run the normal request path without auth.
func EffectiveChannelKeys(ch *config.ChannelConfig) []string {
	if ch == nil {
		return nil
	}
	keys := make([]string, 0, 1+len(ch.APIKeys))
	seen := make(map[string]bool, 1+len(ch.APIKeys))
	add := func(k string) {
		k = strings.TrimSpace(k)
		if seen[k] {
			return
		}
		seen[k] = true
		keys = append(keys, k)
	}
	if strings.TrimSpace(ch.APIKey) != "" {
		add(ch.APIKey)
	}
	for _, k := range ch.APIKeys {
		if strings.TrimSpace(k) != "" {
			add(k)
		}
	}
	if len(keys) == 0 {
		keys = append(keys, "")
	}
	return keys
}

// FirstChannelKey returns the first configured upstream key for health checks
// and diagnostics.
func FirstChannelKey(ch *config.ChannelConfig) string {
	keys := EffectiveChannelKeys(ch)
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

func channelKeyCooldown(ch *config.ChannelConfig) time.Duration {
	if ch != nil && ch.KeyCooldown != "" {
		if d, err := time.ParseDuration(ch.KeyCooldown); err == nil && d >= 0 {
			return d
		}
	}
	return defaultKeyCooldown
}

func initChannelKeyPools(channels []config.ChannelConfig) {
	keyPoolState.mu.Lock()
	defer keyPoolState.mu.Unlock()
	prev := keyPoolState.pools
	next := make(map[string]*keyPool, len(channels))
	for i := range channels {
		ch := &channels[i]
		keys := EffectiveChannelKeys(ch)
		pool := &keyPool{
			keys:     keys,
			cooldown: channelKeyCooldown(ch),
			failed:   make(map[string]time.Time),
		}
		if old := prev[ch.Name]; old != nil {
			pool.next = old.next
			valid := make(map[string]bool, len(keys))
			for _, k := range keys {
				valid[k] = true
			}
			for k, until := range old.failed {
				if valid[k] {
					pool.failed[k] = until
				}
			}
		}
		next[ch.Name] = pool
	}
	keyPoolState.pools = next
}

func keyPoolFor(channelName string) *keyPool {
	keyPoolState.mu.Lock()
	defer keyPoolState.mu.Unlock()
	pool := keyPoolState.pools[channelName]
	if pool == nil {
		// Fall back to the manager's channel configuration so callers that run
		// before Init (or for dynamically added channels) still work.
		manager.mu.RLock()
		ch := manager.channels[channelName]
		manager.mu.RUnlock()
		if ch == nil {
			return nil
		}
		pool = &keyPool{
			keys:     EffectiveChannelKeys(ch),
			cooldown: channelKeyCooldown(ch),
			failed:   make(map[string]time.Time),
		}
		keyPoolState.pools[channelName] = pool
	}
	return pool
}

// AcquireChannelKey selects the next non-cooled key for a channel using
// round-robin rotation. When all keys are cooled it returns the key whose
// cooldown ends soonest together with ok=true and the remaining wait; callers
// may choose to skip the channel when wait > 0.
func AcquireChannelKey(channelName string) (key string, wait time.Duration, ok bool) {
	return AcquireChannelKeyExcluding(channelName, nil)
}

// AcquireChannelKeyExcluding selects the next available key not present in
// excluded. It returns ok=false only when the channel has no keys at all.
func AcquireChannelKeyExcluding(channelName string, excluded map[string]bool) (string, time.Duration, bool) {
	pool := keyPoolFor(channelName)
	if pool == nil || len(pool.keys) == 0 {
		return "", 0, false
	}
	keyPoolState.mu.Lock()
	defer keyPoolState.mu.Unlock()
	now := time.Now()
	n := len(pool.keys)
	start := int(pool.next % uint64(n))
	// First pass: pick a non-excluded, non-cooled key.
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		k := pool.keys[idx]
		if excluded != nil && excluded[k] {
			continue
		}
		if until, cooled := pool.failed[k]; cooled && now.Before(until) {
			continue
		}
		pool.next = uint64(idx + 1)
		return k, 0, true
	}
	// Nothing immediately available. Find the excluded key whose cooldown ends
	// soonest so the caller can report a useful wait or try it as last resort.
	bestIdx := -1
	var bestUntil time.Time
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		k := pool.keys[idx]
		if excluded != nil && excluded[k] {
			continue
		}
		until, cooled := pool.failed[k]
		if !cooled {
			until = now
		}
		if bestIdx == -1 || until.Before(bestUntil) {
			bestIdx = idx
			bestUntil = until
		}
	}
	if bestIdx == -1 {
		return "", 0, false
	}
	wait := bestUntil.Sub(now)
	if wait < 0 {
		wait = 0
	}
	pool.next = uint64(bestIdx + 1)
	return pool.keys[bestIdx], wait, true
}

// MarkChannelKeyFailure cools down a key after an auth/rate-limit failure.
// A non-positive cooldown uses the channel's configured key_cooldown.
func MarkChannelKeyFailure(channelName, key string, cooldown time.Duration) {
	pool := keyPoolFor(channelName)
	if pool == nil {
		return
	}
	keyPoolState.mu.Lock()
	defer keyPoolState.mu.Unlock()
	if cooldown <= 0 {
		cooldown = pool.cooldown
	}
	if cooldown <= 0 {
		cooldown = defaultKeyCooldown
	}
	pool.failed[key] = time.Now().Add(cooldown)
}

// MarkChannelKeySuccess clears a key's cooldown after a successful request.
func MarkChannelKeySuccess(channelName, key string) {
	pool := keyPoolFor(channelName)
	if pool == nil {
		return
	}
	keyPoolState.mu.Lock()
	defer keyPoolState.mu.Unlock()
	delete(pool.failed, key)
}

// ChannelKeyPoolSnapshot returns per-channel pool counts without exposing key
// material. Useful for admin stats.
func ChannelKeyPoolSnapshot() map[string]map[string]any {
	keyPoolState.mu.Lock()
	defer keyPoolState.mu.Unlock()
	now := time.Now()
	result := make(map[string]map[string]any, len(keyPoolState.pools))
	for name, pool := range keyPoolState.pools {
		cooled := 0
		var nextExpiry time.Time
		for _, k := range pool.keys {
			if until, ok := pool.failed[k]; ok && now.Before(until) {
				cooled++
				if nextExpiry.IsZero() || until.Before(nextExpiry) {
					nextExpiry = until
				}
			}
		}
		entry := map[string]any{
			"keys":      len(pool.keys),
			"available": len(pool.keys) - cooled,
			"cooled":    cooled,
		}
		if cooled > 0 {
			entry["cooldown_remaining_ms"] = nextExpiry.Sub(now).Milliseconds()
		}
		result[name] = entry
	}
	return result
}

// ShouldCoolDownKey reports whether an upstream status should take a key out of
// rotation.
func ShouldCoolDownKey(status int) bool {
	switch status {
	case 401, 402, 403, 429:
		return true
	}
	return false
}
