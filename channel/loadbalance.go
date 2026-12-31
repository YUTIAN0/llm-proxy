package channel

import (
	"math/rand"
	"sort"
	"strings"
	"sync"

	"github.com/llm-proxy/config"
)

type concurrencyState struct {
	mu     sync.Mutex
	active map[string]int
	limits map[string]int
}

var channelConcurrency = &concurrencyState{
	active: make(map[string]int),
	limits: make(map[string]int),
}

func initChannelConcurrency(channels []config.ChannelConfig) {
	st := channelConcurrency
	st.mu.Lock()
	limits := make(map[string]int, len(channels))
	for _, ch := range channels {
		limits[ch.Name] = ch.MaxConcurrent
	}
	// Preserve active counters for channels that still exist so hot reload
	// does not lose in-flight accounting.
	for name := range st.active {
		if _, ok := limits[name]; !ok {
			delete(st.active, name)
		}
	}
	st.limits = limits
	st.mu.Unlock()
}

// TryAcquireChannel reserves a concurrency slot for a channel. Returns false
// when the channel has reached max_concurrent.
func TryAcquireChannel(name string) bool {
	st := channelConcurrency
	st.mu.Lock()
	defer st.mu.Unlock()
	if limit := st.limits[name]; limit > 0 && st.active[name] >= limit {
		return false
	}
	st.active[name]++
	return true
}

// ReleaseChannel releases a concurrency slot acquired by TryAcquireChannel.
func ReleaseChannel(name string) {
	st := channelConcurrency
	st.mu.Lock()
	if st.active[name] > 0 {
		st.active[name]--
	}
	st.mu.Unlock()
}

// ChannelActive returns the current number of in-flight requests for a channel.
func ChannelActive(name string) int {
	st := channelConcurrency
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.active[name]
}

// ChannelConcurrencySnapshot returns active and limit values per channel.
func ChannelConcurrencySnapshot() map[string]map[string]int {
	st := channelConcurrency
	st.mu.Lock()
	defer st.mu.Unlock()
	result := make(map[string]map[string]int, len(st.limits))
	for name, limit := range st.limits {
		result[name] = map[string]int{"active": st.active[name], "limit": limit}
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
		sort.SliceStable(group, func(i, j int) bool {
			wi, wj := channelWeight(group[i]), channelWeight(group[j])
			ai, aj := ChannelActive(group[i].Name), ChannelActive(group[j].Name)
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
