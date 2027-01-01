package channel

import (
	"math/rand"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/llm-proxy/config"
)

type concurrencyEntry struct {
	limit      atomic.Int64
	active     atomic.Int64
	configured bool
}

type concurrencyState struct {
	mu       sync.RWMutex
	channels map[string]*concurrencyEntry
}

var channelConcurrency = &concurrencyState{
	channels: make(map[string]*concurrencyEntry),
}

func initChannelConcurrency(channels []config.ChannelConfig) {
	st := channelConcurrency
	st.mu.Lock()
	next := make(map[string]*concurrencyEntry, len(channels))
	for _, ch := range channels {
		entry := st.channels[ch.Name]
		if entry == nil {
			entry = &concurrencyEntry{}
		}
		entry.limit.Store(int64(ch.MaxConcurrent))
		entry.configured = true
		next[ch.Name] = entry
	}
	// Preserve active counters for channels that still exist so hot reload
	// does not lose in-flight accounting.
	st.channels = next
	st.mu.Unlock()
}

func concurrencyEntryFor(name string) *concurrencyEntry {
	st := channelConcurrency
	st.mu.RLock()
	entry := st.channels[name]
	st.mu.RUnlock()
	if entry != nil {
		return entry
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if entry = st.channels[name]; entry == nil {
		entry = &concurrencyEntry{}
		st.channels[name] = entry
	}
	return entry
}

// TryAcquireChannel reserves a concurrency slot for a channel. Returns false
// when the channel has reached max_concurrent.
func TryAcquireChannel(name string) bool {
	entry := concurrencyEntryFor(name)
	for {
		limit := entry.limit.Load()
		cur := entry.active.Load()
		if limit > 0 && cur >= limit {
			return false
		}
		if entry.active.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// ReleaseChannel releases a concurrency slot acquired by TryAcquireChannel.
func ReleaseChannel(name string) {
	st := channelConcurrency
	st.mu.RLock()
	entry := st.channels[name]
	st.mu.RUnlock()
	if entry == nil {
		return
	}
	for {
		cur := entry.active.Load()
		if cur <= 0 {
			return
		}
		if entry.active.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

// ChannelActive returns the current number of in-flight requests for a channel.
func ChannelActive(name string) int {
	st := channelConcurrency
	st.mu.RLock()
	entry := st.channels[name]
	st.mu.RUnlock()
	if entry == nil {
		return 0
	}
	return int(entry.active.Load())
}

// ChannelConcurrencySnapshot returns active and limit values per channel.
func ChannelConcurrencySnapshot() map[string]map[string]int {
	st := channelConcurrency
	st.mu.RLock()
	defer st.mu.RUnlock()
	result := make(map[string]map[string]int, len(st.channels))
	for name, entry := range st.channels {
		if !entry.configured {
			continue
		}
		result[name] = map[string]int{
			"active": int(entry.active.Load()),
			"limit":  int(entry.limit.Load()),
		}
	}
	return result
}

var loadBalancer = struct {
	mu   sync.Mutex
	rr   map[string]uint64
	swrr map[string]map[string]int64
}{
	rr:   make(map[string]uint64),
	swrr: make(map[string]map[string]int64),
}

func resetLoadBalancerState() {
	loadBalancer.mu.Lock()
	loadBalancer.rr = make(map[string]uint64)
	loadBalancer.swrr = make(map[string]map[string]int64)
	loadBalancer.mu.Unlock()
}

func channelWeight(ch *config.ChannelConfig) int {
	if ch == nil || ch.Weight <= 0 {
		return 1
	}
	return ch.Weight
}

// LoadBalanceStrategy returns the configured routing strategy.
func LoadBalanceStrategy() string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	if manager.cfg != nil && manager.cfg.Routing.Strategy != "" {
		return manager.cfg.Routing.Strategy
	}
	return "priority"
}

// OrderChannels orders candidate channels according to health, priority and
// the configured load-balancing strategy. Unhealthy channels are placed last
// so they only serve as a last-resort fallback.
func OrderChannels(candidates []*config.ChannelConfig, model, strategy string) []*config.ChannelConfig {
	if len(candidates) == 0 {
		return nil
	}
	if strategy == "" {
		strategy = LoadBalanceStrategy()
	}

	// Deduplicate by name, preserving the caller's order for ties.
	seen := make(map[string]bool, len(candidates))
	unique := make([]*config.ChannelConfig, 0, len(candidates))
	for _, ch := range candidates {
		if ch == nil || seen[ch.Name] {
			continue
		}
		seen[ch.Name] = true
		unique = append(unique, ch)
	}
	if len(unique) <= 1 {
		return unique
	}

	active := make([]*config.ChannelConfig, 0, len(unique))
	unhealthy := make([]*config.ChannelConfig, 0)
	for _, ch := range unique {
		if GetHealthStatus(ch.Name) == Unhealthy {
			unhealthy = append(unhealthy, ch)
		} else {
			active = append(active, ch)
		}
	}
	if len(active) == 0 {
		active = unhealthy
		unhealthy = nil
	}

	ordered := orderActiveChannels(active, model, strategy)
	if len(unhealthy) > 0 {
		ordered = append(ordered, orderActiveChannels(unhealthy, model, strategy)...)
	}
	return ordered
}

func orderActiveChannels(channels []*config.ChannelConfig, model, strategy string) []*config.ChannelConfig {
	// Priority is always the primary grouping; load balancing applies within
	// channels that share the highest priority tier.
	sorted := append([]*config.ChannelConfig(nil), channels...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Priority != sorted[j].Priority {
			return sorted[i].Priority > sorted[j].Priority
		}
		return sorted[i].Name < sorted[j].Name
	})

	var result []*config.ChannelConfig
	for start := 0; start < len(sorted); {
		end := start + 1
		for end < len(sorted) && sorted[end].Priority == sorted[start].Priority {
			end++
		}
		group := append([]*config.ChannelConfig(nil), sorted[start:end]...)
		result = append(result, orderGroup(group, model, strategy)...)
		start = end
	}
	return result
}

func orderGroup(group []*config.ChannelConfig, model, strategy string) []*config.ChannelConfig {
	if len(group) <= 1 {
		return group
	}
	switch strategy {
	case "weighted":
		return orderWeighted(group, model)
	case "round_robin":
		return orderRoundRobin(group, model)
	case "least_connections":
		activeByChannel := make(map[string]int, len(group))
		for _, ch := range group {
			activeByChannel[ch.Name] = ChannelActive(ch.Name)
		}
		sort.SliceStable(group, func(i, j int) bool {
			wi, wj := channelWeight(group[i]), channelWeight(group[j])
			ai, aj := activeByChannel[group[i].Name], activeByChannel[group[j].Name]
			li, lj := float64(ai)/float64(wi), float64(aj)/float64(wj)
			if li != lj {
				return li < lj
			}
			if ai != aj {
				return ai < aj
			}
			return group[i].Name < group[j].Name
		})
		return group
	case "random":
		rand.Shuffle(len(group), func(i, j int) {
			group[i], group[j] = group[j], group[i]
		})
		return group
	case "priority":
		sort.SliceStable(group, func(i, j int) bool {
			if group[i].Weight != group[j].Weight {
				return group[i].Weight > group[j].Weight
			}
			return group[i].Name < group[j].Name
		})
		return group
	default:
		return group
	}
}

func loadBalanceKey(model string, group []*config.ChannelConfig) string {
	names := make([]string, 0, len(group))
	for _, ch := range group {
		names = append(names, ch.Name)
	}
	return model + "|" + strings.Join(names, ",")
}

func orderRoundRobin(group []*config.ChannelConfig, model string) []*config.ChannelConfig {
	key := loadBalanceKey(model, group)
	loadBalancer.mu.Lock()
	idx := loadBalancer.rr[key] % uint64(len(group))
	loadBalancer.rr[key]++
	loadBalancer.mu.Unlock()

	result := make([]*config.ChannelConfig, 0, len(group))
	result = append(result, group[idx])
	for i, ch := range group {
		if uint64(i) != idx {
			result = append(result, ch)
		}
	}
	return result
}

func orderWeighted(group []*config.ChannelConfig, model string) []*config.ChannelConfig {
	key := loadBalanceKey(model, group)
	loadBalancer.mu.Lock()
	defer loadBalancer.mu.Unlock()
	current := loadBalancer.swrr[key]
	if current == nil {
		current = make(map[string]int64, len(group))
		loadBalancer.swrr[key] = current
	}
	totalWeight := int64(0)
	winner := group[0]
	var winnerWeight int64 = -1
	for _, ch := range group {
		w := int64(channelWeight(ch))
		totalWeight += w
		current[ch.Name] += w
		if current[ch.Name] > winnerWeight {
			winnerWeight = current[ch.Name]
			winner = ch
		}
	}
	current[winner.Name] -= totalWeight

	rest := make([]*config.ChannelConfig, 0, len(group)-1)
	for _, ch := range group {
		if ch.Name != winner.Name {
			rest = append(rest, ch)
		}
	}
	sort.SliceStable(rest, func(i, j int) bool {
		ci, cj := current[rest[i].Name], current[rest[j].Name]
		if ci != cj {
			return ci > cj
		}
		return rest[i].Name < rest[j].Name
	})
	result := make([]*config.ChannelConfig, 0, len(group))
	result = append(result, winner)
	result = append(result, rest...)
	return result
}
