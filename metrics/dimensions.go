package metrics

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

type dimRequestKey struct {
	model   string
	channel string
	status  int
}

type dimDurationKey struct {
	model   string
	channel string
}

type dimCacheKey struct {
	model   string
	channel string
	result  string
}

type dimRetryKey struct {
	model   string
	channel string
	reason  string
}

var dimState = struct {
	mu        sync.RWMutex
	requests  map[dimRequestKey]uint64
	durations map[dimDurationKey]*histogram
	cache     map[dimCacheKey]uint64
	retries   map[dimRetryKey]uint64
}{
	requests:  make(map[dimRequestKey]uint64),
	durations: make(map[dimDurationKey]*histogram),
	cache:     make(map[dimCacheKey]uint64),
	retries:   make(map[dimRetryKey]uint64),
}

func resetDimensionMetrics() {
	dimState.mu.Lock()
	dimState.requests = make(map[dimRequestKey]uint64)
	dimState.durations = make(map[dimDurationKey]*histogram)
	dimState.cache = make(map[dimCacheKey]uint64)
	dimState.retries = make(map[dimRetryKey]uint64)
	dimState.mu.Unlock()
}

// ObserveModelRequest records a completed request attributed to a model and
// channel, along with its latency and response-cache outcome.
func ObserveModelRequest(model, channel string, status int, duration time.Duration, cache string) {
	key := dimRequestKey{model: model, channel: channel, status: status}
	dkey := dimDurationKey{model: model, channel: channel}
	dimState.mu.Lock()
	dimState.requests[key]++
	h := dimState.durations[dkey]
	if h == nil {
		h = newHistogram()
		dimState.durations[dkey] = h
	}
	h.observe(duration.Seconds())
	result := strings.ToLower(strings.TrimSpace(cache))
	if result != "" {
		dimState.cache[dimCacheKey{model: model, channel: channel, result: result}]++
	}
	dimState.mu.Unlock()
}

// RecordModelRetry records a retry attributed to a model and channel.
func RecordModelRetry(model, channel, reason string) {
	dimState.mu.Lock()
	dimState.retries[dimRetryKey{model: model, channel: channel, reason: reason}]++
	dimState.mu.Unlock()
}

func writeDimensionMetrics(w io.Writer) error {
	dimState.mu.RLock()
	requests := make(map[dimRequestKey]uint64, len(dimState.requests))
	for k, v := range dimState.requests {
		requests[k] = v
	}
	durations := make(map[dimDurationKey]histogram, len(dimState.durations))
	for k, h := range dimState.durations {
		cp := *h
		cp.counts = append([]uint64(nil), h.counts...)
		durations[k] = cp
	}
	cache := make(map[dimCacheKey]uint64, len(dimState.cache))
	for k, v := range dimState.cache {
		cache[k] = v
	}
	retries := make(map[dimRetryKey]uint64, len(dimState.retries))
	for k, v := range dimState.retries {
		retries[k] = v
	}
	dimState.mu.RUnlock()

	var b strings.Builder
	b.WriteString("# HELP llm_proxy_model_requests_total Total requests by model, channel and status.\n")
	b.WriteString("# TYPE llm_proxy_model_requests_total counter\n")
	rkeys := make([]dimRequestKey, 0, len(requests))
	for k := range requests {
		rkeys = append(rkeys, k)
	}
	sort.Slice(rkeys, func(i, j int) bool {
		if rkeys[i].model != rkeys[j].model {
			return rkeys[i].model < rkeys[j].model
		}
		if rkeys[i].channel != rkeys[j].channel {
			return rkeys[i].channel < rkeys[j].channel
		}
		return rkeys[i].status < rkeys[j].status
	})
	for _, k := range rkeys {
		fmt.Fprintf(&b, "llm_proxy_model_requests_total{model=%s,channel=%s,status=%s} %d\n",
			quote(k.model), quote(k.channel), quote(fmt.Sprintf("%d", k.status)), requests[k])
	}

	if len(durations) > 0 {
		b.WriteString("# HELP llm_proxy_model_request_duration_seconds Request duration by model and channel.\n")
		b.WriteString("# TYPE llm_proxy_model_request_duration_seconds histogram\n")
		dkeys := make([]dimDurationKey, 0, len(durations))
		for k := range durations {
			dkeys = append(dkeys, k)
		}
		sort.Slice(dkeys, func(i, j int) bool {
			if dkeys[i].model != dkeys[j].model {
				return dkeys[i].model < dkeys[j].model
			}
			return dkeys[i].channel < dkeys[j].channel
		})
		for _, k := range dkeys {
			labels := "model=" + quote(k.model) + ",channel=" + quote(k.channel)
			writeHistogram(&b, "llm_proxy_model_request_duration_seconds", labels, durations[k])
		}
	}

	b.WriteString("# HELP llm_proxy_model_cache_requests_total Requests by model, channel and response-cache result.\n")
	b.WriteString("# TYPE llm_proxy_model_cache_requests_total counter\n")
	ckeys := make([]dimCacheKey, 0, len(cache))
	for k := range cache {
		ckeys = append(ckeys, k)
	}
	sort.Slice(ckeys, func(i, j int) bool {
		if ckeys[i].model != ckeys[j].model {
			return ckeys[i].model < ckeys[j].model
		}
		if ckeys[i].channel != ckeys[j].channel {
			return ckeys[i].channel < ckeys[j].channel
		}
		return ckeys[i].result < ckeys[j].result
	})
	for _, k := range ckeys {
		fmt.Fprintf(&b, "llm_proxy_model_cache_requests_total{model=%s,channel=%s,result=%s} %d\n",
			quote(k.model), quote(k.channel), quote(k.result), cache[k])
	}

	b.WriteString("# HELP llm_proxy_model_retries_total Total retries by model, channel and reason.\n")
	b.WriteString("# TYPE llm_proxy_model_retries_total counter\n")
	tkeys := make([]dimRetryKey, 0, len(retries))
	for k := range retries {
		tkeys = append(tkeys, k)
	}
	sort.Slice(tkeys, func(i, j int) bool {
		if tkeys[i].model != tkeys[j].model {
			return tkeys[i].model < tkeys[j].model
		}
		if tkeys[i].channel != tkeys[j].channel {
			return tkeys[i].channel < tkeys[j].channel
		}
		return tkeys[i].reason < tkeys[j].reason
	})
	for _, k := range tkeys {
		fmt.Fprintf(&b, "llm_proxy_model_retries_total{model=%s,channel=%s,reason=%s} %d\n",
			quote(k.model), quote(k.channel), quote(k.reason), retries[k])
	}

	_, err := io.WriteString(w, b.String())
	return err
}
