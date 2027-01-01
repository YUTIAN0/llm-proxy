// Package metrics provides lightweight, dependency-free Prometheus exposition
// for the proxy runtime. Counters are kept in memory and exposed via /metrics.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var defaultBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

type requestKey struct {
	endpoint string
	status   int
}

type upstreamKey struct {
	channel string
	model   string
	status  int
}

type tokenKey struct {
	direction string
	channel   string
	model     string
}

type cacheTokenKey struct {
	kind    string
	channel string
	model   string
}

type modelTokenKey struct {
	channel string
	model   string
}

type modalityTokenKey struct {
	direction string
	modality  string
	channel   string
	model     string
}

type predictionTokenKey struct {
	kind    string
	channel string
	model   string
}

type modelModalityKey struct {
	modality string
	channel  string
	model    string
}

// TokenDetails carries fine-grained token breakdowns recorded alongside the
// normalized input/output totals.
type TokenDetails struct {
	InputAudioTokens         int
	InputImageTokens         int
	InputTextTokens          int
	OutputAudioTokens        int
	OutputTextTokens         int
	AcceptedPredictionTokens int
	RejectedPredictionTokens int
	ToolUsePromptTokens      int
	CacheTokensByModality    map[string]int
	ThoughtsTokensByModality map[string]int
}

type retryKey struct {
	channel string
	reason  string
}

type circuitKey struct {
	channel string
	model   string
}

type counterMap[K comparable] map[K]uint64

type histogram struct {
	buckets []float64
	counts  []uint64
	sum     float64
	count   uint64
}

func newHistogram() *histogram {
	return &histogram{
		buckets: defaultBuckets,
		counts:  make([]uint64, len(defaultBuckets)),
	}
}

func (h *histogram) observe(v float64) {
	if v < 0 {
		v = 0
	}
	h.sum += v
	h.count++
	for i, b := range h.buckets {
		if v <= b {
			h.counts[i]++
		}
	}
}

type Collectors struct {
	mu                sync.RWMutex
	start             time.Time
	inflight          atomic.Int64
	requests          counterMap[requestKey]
	requestDuration   *histogram
	upstreamRequests  counterMap[upstreamKey]
	upstreamDuration  *histogram
	firstTokenLatency *histogram
	tokens            counterMap[tokenKey]
	cacheTokens       counterMap[cacheTokenKey]
	reasoningTokens   counterMap[modelTokenKey]
	modalityTokens    counterMap[modalityTokenKey]
	predictionTokens  counterMap[predictionTokenKey]
	cacheModality     counterMap[modelModalityKey]
	reasoningModality counterMap[modelModalityKey]
	retries           counterMap[retryKey]
	rateLimited       map[string]uint64
	configReloads     map[string]uint64
	channelHealth     map[string]string
	circuitStates     map[circuitKey]string
}

var defaultCollectors = NewCollectors()

// NewCollectors creates an isolated set of collectors.
func NewCollectors() *Collectors {
	return &Collectors{
		start:             time.Now(),
		requests:          make(counterMap[requestKey]),
		requestDuration:   newHistogram(),
		upstreamRequests:  make(counterMap[upstreamKey]),
		upstreamDuration:  newHistogram(),
		firstTokenLatency: newHistogram(),
		tokens:            make(counterMap[tokenKey]),
		cacheTokens:       make(counterMap[cacheTokenKey]),
		reasoningTokens:   make(counterMap[modelTokenKey]),
		modalityTokens:    make(counterMap[modalityTokenKey]),
		predictionTokens:  make(counterMap[predictionTokenKey]),
		cacheModality:     make(counterMap[modelModalityKey]),
		reasoningModality: make(counterMap[modelModalityKey]),
		retries:           make(counterMap[retryKey]),
		rateLimited:       make(map[string]uint64),
		configReloads:     make(map[string]uint64),
		channelHealth:     make(map[string]string),
		circuitStates:     make(map[circuitKey]string),
	}
}

// Reset replaces the default collectors (primarily useful for tests).
func Reset() {
	defaultCollectors = NewCollectors()
	resetDimensionMetrics()
}

func IncInFlight() {
	defaultCollectors.inflight.Add(1)
}

func DecInFlight() {
	c := defaultCollectors
	for {
		n := c.inflight.Load()
		if n <= 0 {
			return
		}
		if c.inflight.CompareAndSwap(n, n-1) {
			return
		}
	}
}

func InFlight() int64 {
	return defaultCollectors.inflight.Load()
}

// ObserveRequest records a completed client request.
func ObserveRequest(endpoint string, status int, duration time.Duration) {
	if endpoint == "" {
		endpoint = "unknown"
	}
	c := defaultCollectors
	c.mu.Lock()
	c.requests[requestKey{endpoint: endpoint, status: status}]++
	c.requestDuration.observe(duration.Seconds())
	c.mu.Unlock()
}

// ObserveUpstream records a single upstream attempt.
func ObserveUpstream(channel, model string, status int, duration time.Duration) {
	c := defaultCollectors
	c.mu.Lock()
	c.upstreamRequests[upstreamKey{channel: channel, model: model, status: status}]++
	c.upstreamDuration.observe(duration.Seconds())
	c.mu.Unlock()
}

// ObserveFirstToken records time-to-first-token for a streaming request.
func ObserveFirstToken(duration time.Duration) {
	if duration <= 0 {
		return
	}
	c := defaultCollectors
	c.mu.Lock()
	c.firstTokenLatency.observe(duration.Seconds())
	c.mu.Unlock()
}

// AddTokens records input/output token usage.
func AddTokens(channel, model string, input, output int) {
	AddTokenUsage(channel, model, input, output, 0, 0, 0)
}

// AddTokenUsage records normalized token usage along with cache read/write and
// reasoning breakdowns. Cache tokens are subsets of input tokens and reasoning
// tokens are a subset of output tokens. Optional TokenDetails record
// fine-grained modality, prediction, tool-use and per-modality cache/reasoning
// counts.
func AddTokenUsage(channel, model string, input, output, cacheRead, cacheCreation, reasoning int, details ...TokenDetails) {
	if input <= 0 && output <= 0 && cacheRead <= 0 && cacheCreation <= 0 && reasoning <= 0 && len(details) == 0 {
		return
	}
	c := defaultCollectors
	c.mu.Lock()
	if input > 0 {
		c.tokens[tokenKey{direction: "input", channel: channel, model: model}] += uint64(input)
	}
	if output > 0 {
		c.tokens[tokenKey{direction: "output", channel: channel, model: model}] += uint64(output)
	}
	if cacheRead > 0 {
		c.cacheTokens[cacheTokenKey{kind: "read", channel: channel, model: model}] += uint64(cacheRead)
	}
	if cacheCreation > 0 {
		c.cacheTokens[cacheTokenKey{kind: "creation", channel: channel, model: model}] += uint64(cacheCreation)
	}
	if reasoning > 0 {
		c.reasoningTokens[modelTokenKey{channel: channel, model: model}] += uint64(reasoning)
	}
	for _, d := range details {
		addModality := func(direction, modality string, n int) {
			if n > 0 {
				c.modalityTokens[modalityTokenKey{direction: direction, modality: modality, channel: channel, model: model}] += uint64(n)
			}
		}
		addModality("input", "audio", d.InputAudioTokens)
		addModality("input", "image", d.InputImageTokens)
		addModality("input", "text", d.InputTextTokens)
		addModality("output", "audio", d.OutputAudioTokens)
		addModality("output", "text", d.OutputTextTokens)
		addModality("input", "tool_use", d.ToolUsePromptTokens)
		if d.AcceptedPredictionTokens > 0 {
			c.predictionTokens[predictionTokenKey{kind: "accepted", channel: channel, model: model}] += uint64(d.AcceptedPredictionTokens)
		}
		if d.RejectedPredictionTokens > 0 {
			c.predictionTokens[predictionTokenKey{kind: "rejected", channel: channel, model: model}] += uint64(d.RejectedPredictionTokens)
		}
		for modality, n := range d.CacheTokensByModality {
			if n > 0 {
				c.cacheModality[modelModalityKey{modality: strings.ToUpper(modality), channel: channel, model: model}] += uint64(n)
			}
		}
		for modality, n := range d.ThoughtsTokensByModality {
			if n > 0 {
				c.reasoningModality[modelModalityKey{modality: strings.ToUpper(modality), channel: channel, model: model}] += uint64(n)
			}
		}
	}
	c.mu.Unlock()
}

// RecordRetry increments the retry counter.
func RecordRetry(channel, reason string) {
	if reason == "" {
		reason = "unknown"
	}
	c := defaultCollectors
	c.mu.Lock()
	c.retries[retryKey{channel: channel, reason: reason}]++
	c.mu.Unlock()
}

// RecordRateLimit increments rate-limit/quota rejection counters.
func RecordRateLimit(scope string) {
	if scope == "" {
		scope = "api_key"
	}
	c := defaultCollectors
	c.mu.Lock()
	c.rateLimited[scope]++
	c.mu.Unlock()
}

// RecordConfigReload counts config reload outcomes ("success" or "error").
func RecordConfigReload(success bool) {
	result := "success"
	if !success {
		result = "error"
	}
	c := defaultCollectors
	c.mu.Lock()
	c.configReloads[result]++
	c.mu.Unlock()
}

// SetChannelHealth records the current health state of a channel.
func SetChannelHealth(channel, status string) {
	if channel == "" {
		return
	}
	c := defaultCollectors
	c.mu.RLock()
	unchanged := c.channelHealth[channel] == status
	c.mu.RUnlock()
	if unchanged {
		return
	}
	c.mu.Lock()
	c.channelHealth[channel] = status
	c.mu.Unlock()
}

// SetCircuitBreakerState records the current state of a circuit breaker.
func SetCircuitBreakerState(channel, model, state string) {
	if channel == "" {
		return
	}
	c := defaultCollectors
	key := circuitKey{channel: channel, model: model}
	c.mu.RLock()
	unchanged := c.circuitStates[key] == state
	c.mu.RUnlock()
	if unchanged {
		return
	}
	c.mu.Lock()
	c.circuitStates[key] = state
	c.mu.Unlock()
}

// Snapshot is a JSON-friendly summary used by the admin stats endpoint.
type Snapshot struct {
	InFlight                  int64             `json:"in_flight"`
	Requests                  uint64            `json:"requests"`
	Errors                    uint64            `json:"errors"`
	TokensIn                  uint64            `json:"tokens_in"`
	TokensOut                 uint64            `json:"tokens_out"`
	TokensCacheRead           uint64            `json:"tokens_cache_read"`
	TokensCacheCreation       uint64            `json:"tokens_cache_creation"`
	TokensReasoning           uint64            `json:"tokens_reasoning"`
	TokensInputAudio          uint64            `json:"tokens_input_audio"`
	TokensInputImage          uint64            `json:"tokens_input_image"`
	TokensInputText           uint64            `json:"tokens_input_text"`
	TokensOutputAudio         uint64            `json:"tokens_output_audio"`
	TokensOutputText          uint64            `json:"tokens_output_text"`
	TokensAcceptedPrediction  uint64            `json:"tokens_accepted_prediction"`
	TokensRejectedPrediction  uint64            `json:"tokens_rejected_prediction"`
	TokensToolUsePrompt       uint64            `json:"tokens_tool_use_prompt"`
	TokensCacheByModality     map[string]uint64 `json:"tokens_cache_by_modality,omitempty"`
	TokensReasoningByModality map[string]uint64 `json:"tokens_reasoning_by_modality,omitempty"`
	Retries                   uint64            `json:"retries"`
	RateLimited               uint64            `json:"rate_limited"`
	ChannelHealth             map[string]string `json:"channel_health"`
	CircuitStates             map[string]string `json:"circuit_states"`
	ConfigReloads             map[string]uint64 `json:"config_reloads"`
}

func GetSnapshot() Snapshot {
	c := defaultCollectors
	c.mu.RLock()
	defer c.mu.RUnlock()
	s := Snapshot{
		InFlight:      c.inflight.Load(),
		ChannelHealth: make(map[string]string, len(c.channelHealth)),
		CircuitStates: make(map[string]string, len(c.circuitStates)),
		ConfigReloads: make(map[string]uint64, len(c.configReloads)),
	}
	for k, v := range c.requests {
		s.Requests += v
		if k.status >= 400 {
			s.Errors += v
		}
	}
	for k, v := range c.tokens {
		if k.direction == "input" {
			s.TokensIn += v
		} else {
			s.TokensOut += v
		}
	}
	for k, v := range c.cacheTokens {
		if k.kind == "read" {
			s.TokensCacheRead += v
		} else {
			s.TokensCacheCreation += v
		}
	}
	for _, v := range c.reasoningTokens {
		s.TokensReasoning += v
	}
	for k, v := range c.modalityTokens {
		switch k.modality {
		case "audio":
			if k.direction == "input" {
				s.TokensInputAudio += v
			} else {
				s.TokensOutputAudio += v
			}
		case "image":
			if k.direction == "input" {
				s.TokensInputImage += v
			}
		case "text":
			if k.direction == "input" {
				s.TokensInputText += v
			} else {
				s.TokensOutputText += v
			}
		case "tool_use":
			s.TokensToolUsePrompt += v
		}
	}
	for k, v := range c.predictionTokens {
		if k.kind == "accepted" {
			s.TokensAcceptedPrediction += v
		} else {
			s.TokensRejectedPrediction += v
		}
	}
	for k, v := range c.cacheModality {
		if s.TokensCacheByModality == nil {
			s.TokensCacheByModality = make(map[string]uint64)
		}
		s.TokensCacheByModality[k.modality] += v
	}
	for k, v := range c.reasoningModality {
		if s.TokensReasoningByModality == nil {
			s.TokensReasoningByModality = make(map[string]uint64)
		}
		s.TokensReasoningByModality[k.modality] += v
	}
	for _, v := range c.retries {
		s.Retries += v
	}
	for _, v := range c.rateLimited {
		s.RateLimited += v
	}
	for k, v := range c.channelHealth {
		s.ChannelHealth[k] = v
	}
	for k, v := range c.circuitStates {
		key := k.channel
		if k.model != "" {
			key += ":" + k.model
		}
		s.CircuitStates[key] = v
	}
	for k, v := range c.configReloads {
		s.ConfigReloads[k] = v
	}
	return s
}

// Handler returns the Prometheus text exposition handler.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_ = defaultCollectors.Write(w)
		_ = writeDimensionMetrics(w)
	})
}

// Write renders all metrics in Prometheus text exposition format.
func (c *Collectors) Write(w io.Writer) error {
	c.mu.RLock()
	// Copy under lock so rendering does not hold the lock.
	start := c.start
	inflight := c.inflight.Load()
	requests := make(map[requestKey]uint64, len(c.requests))
	for k, v := range c.requests {
		requests[k] = v
	}
	upstream := make(map[upstreamKey]uint64, len(c.upstreamRequests))
	for k, v := range c.upstreamRequests {
		upstream[k] = v
	}
	tokens := make(map[tokenKey]uint64, len(c.tokens))
	for k, v := range c.tokens {
		tokens[k] = v
	}
	cacheTokens := make(map[cacheTokenKey]uint64, len(c.cacheTokens))
	for k, v := range c.cacheTokens {
		cacheTokens[k] = v
	}
	reasoningTokens := make(map[modelTokenKey]uint64, len(c.reasoningTokens))
	for k, v := range c.reasoningTokens {
		reasoningTokens[k] = v
	}
	modalityTokens := make(map[modalityTokenKey]uint64, len(c.modalityTokens))
	for k, v := range c.modalityTokens {
		modalityTokens[k] = v
	}
	predictionTokens := make(map[predictionTokenKey]uint64, len(c.predictionTokens))
	for k, v := range c.predictionTokens {
		predictionTokens[k] = v
	}
	cacheModality := make(map[modelModalityKey]uint64, len(c.cacheModality))
	for k, v := range c.cacheModality {
		cacheModality[k] = v
	}
	reasoningModality := make(map[modelModalityKey]uint64, len(c.reasoningModality))
	for k, v := range c.reasoningModality {
		reasoningModality[k] = v
	}
	retries := make(map[retryKey]uint64, len(c.retries))
	for k, v := range c.retries {
		retries[k] = v
	}
	rateLimited := make(map[string]uint64, len(c.rateLimited))
	for k, v := range c.rateLimited {
		rateLimited[k] = v
	}
	reloads := make(map[string]uint64, len(c.configReloads))
	for k, v := range c.configReloads {
		reloads[k] = v
	}
	health := make(map[string]string, len(c.channelHealth))
	for k, v := range c.channelHealth {
		health[k] = v
	}
	circuits := make(map[circuitKey]string, len(c.circuitStates))
	for k, v := range c.circuitStates {
		circuits[k] = v
	}
	reqHist := *c.requestDuration
	reqHist.counts = append([]uint64(nil), c.requestDuration.counts...)
	upHist := *c.upstreamDuration
	upHist.counts = append([]uint64(nil), c.upstreamDuration.counts...)
	ttftHist := *c.firstTokenLatency
	ttftHist.counts = append([]uint64(nil), c.firstTokenLatency.counts...)
	c.mu.RUnlock()

	var b strings.Builder
	b.WriteString("# HELP llm_proxy_uptime_seconds Process uptime in seconds.\n")
	b.WriteString("# TYPE llm_proxy_uptime_seconds gauge\n")
	fmt.Fprintf(&b, "llm_proxy_uptime_seconds %.3f\n", time.Since(start).Seconds())

	b.WriteString("# HELP llm_proxy_requests_in_flight Current in-flight requests.\n")
	b.WriteString("# TYPE llm_proxy_requests_in_flight gauge\n")
	fmt.Fprintf(&b, "llm_proxy_requests_in_flight %d\n", inflight)

	b.WriteString("# HELP llm_proxy_goroutines Current number of goroutines.\n")
	b.WriteString("# TYPE llm_proxy_goroutines gauge\n")
	fmt.Fprintf(&b, "llm_proxy_goroutines %d\n", runtime.NumGoroutine())

	b.WriteString("# HELP llm_proxy_requests_total Total client requests.\n")
	b.WriteString("# TYPE llm_proxy_requests_total counter\n")
	for _, k := range sortedRequestKeys(requests) {
		fmt.Fprintf(&b, "llm_proxy_requests_total{endpoint=%s,status=%s} %d\n",
			quote(k.endpoint), quote(strconv.Itoa(k.status)), requests[k])
	}

	b.WriteString("# HELP llm_proxy_request_duration_seconds Client request duration.\n")
	b.WriteString("# TYPE llm_proxy_request_duration_seconds histogram\n")
	writeHistogram(&b, "llm_proxy_request_duration_seconds", "", reqHist)

	b.WriteString("# HELP llm_proxy_upstream_requests_total Total upstream attempts.\n")
	b.WriteString("# TYPE llm_proxy_upstream_requests_total counter\n")
	for _, k := range sortedUpstreamKeys(upstream) {
		fmt.Fprintf(&b, "llm_proxy_upstream_requests_total{channel=%s,model=%s,status=%s} %d\n",
			quote(k.channel), quote(k.model), quote(strconv.Itoa(k.status)), upstream[k])
	}

	b.WriteString("# HELP llm_proxy_upstream_duration_seconds Upstream attempt duration.\n")
	b.WriteString("# TYPE llm_proxy_upstream_duration_seconds histogram\n")
	writeHistogram(&b, "llm_proxy_upstream_duration_seconds", "", upHist)

	if ttftHist.count > 0 {
		b.WriteString("# HELP llm_proxy_first_token_latency_seconds Time to first streamed token.\n")
		b.WriteString("# TYPE llm_proxy_first_token_latency_seconds histogram\n")
		writeHistogram(&b, "llm_proxy_first_token_latency_seconds", "", ttftHist)
	}

	b.WriteString("# HELP llm_proxy_tokens_total Token usage by direction, channel and model.\n")
	b.WriteString("# TYPE llm_proxy_tokens_total counter\n")
	for _, k := range sortedTokenKeys(tokens) {
		fmt.Fprintf(&b, "llm_proxy_tokens_total{direction=%s,channel=%s,model=%s} %d\n",
			quote(k.direction), quote(k.channel), quote(k.model), tokens[k])
	}

	if len(cacheTokens) > 0 {
		b.WriteString("# HELP llm_proxy_cache_tokens_total Cached prompt tokens by type (subset of input tokens).\n")
		b.WriteString("# TYPE llm_proxy_cache_tokens_total counter\n")
		for _, k := range sortedCacheTokenKeys(cacheTokens) {
			fmt.Fprintf(&b, "llm_proxy_cache_tokens_total{type=%s,channel=%s,model=%s} %d\n",
				quote(k.kind), quote(k.channel), quote(k.model), cacheTokens[k])
		}
	}

	if len(reasoningTokens) > 0 {
		b.WriteString("# HELP llm_proxy_reasoning_tokens_total Reasoning output tokens (subset of output tokens).\n")
		b.WriteString("# TYPE llm_proxy_reasoning_tokens_total counter\n")
		for _, k := range sortedModelTokenKeys(reasoningTokens) {
			fmt.Fprintf(&b, "llm_proxy_reasoning_tokens_total{channel=%s,model=%s} %d\n",
				quote(k.channel), quote(k.model), reasoningTokens[k])
		}
	}

	if len(modalityTokens) > 0 {
		b.WriteString("# HELP llm_proxy_modality_tokens_total Fine-grained token counts by direction and modality.\n")
		b.WriteString("# TYPE llm_proxy_modality_tokens_total counter\n")
		for _, k := range sortedModalityTokenKeys(modalityTokens) {
			fmt.Fprintf(&b, "llm_proxy_modality_tokens_total{direction=%s,modality=%s,channel=%s,model=%s} %d\n",
				quote(k.direction), quote(k.modality), quote(k.channel), quote(k.model), modalityTokens[k])
		}
	}

	if len(predictionTokens) > 0 {
		b.WriteString("# HELP llm_proxy_prediction_tokens_total Speculative decoding prediction tokens by outcome.\n")
		b.WriteString("# TYPE llm_proxy_prediction_tokens_total counter\n")
		for _, k := range sortedPredictionTokenKeys(predictionTokens) {
			fmt.Fprintf(&b, "llm_proxy_prediction_tokens_total{type=%s,channel=%s,model=%s} %d\n",
				quote(k.kind), quote(k.channel), quote(k.model), predictionTokens[k])
		}
	}

	if len(cacheModality) > 0 {
		b.WriteString("# HELP llm_proxy_cache_modality_tokens_total Cached input tokens by modality.\n")
		b.WriteString("# TYPE llm_proxy_cache_modality_tokens_total counter\n")
		for _, k := range sortedModelModalityKeys(cacheModality) {
			fmt.Fprintf(&b, "llm_proxy_cache_modality_tokens_total{modality=%s,channel=%s,model=%s} %d\n",
				quote(k.modality), quote(k.channel), quote(k.model), cacheModality[k])
		}
	}

	if len(reasoningModality) > 0 {
		b.WriteString("# HELP llm_proxy_reasoning_modality_tokens_total Reasoning tokens by modality.\n")
		b.WriteString("# TYPE llm_proxy_reasoning_modality_tokens_total counter\n")
		for _, k := range sortedModelModalityKeys(reasoningModality) {
			fmt.Fprintf(&b, "llm_proxy_reasoning_modality_tokens_total{modality=%s,channel=%s,model=%s} %d\n",
				quote(k.modality), quote(k.channel), quote(k.model), reasoningModality[k])
		}
	}

	b.WriteString("# HELP llm_proxy_retries_total Total retry attempts.\n")
	b.WriteString("# TYPE llm_proxy_retries_total counter\n")
	for _, k := range sortedRetryKeys(retries) {
		fmt.Fprintf(&b, "llm_proxy_retries_total{channel=%s,reason=%s} %d\n",
			quote(k.channel), quote(k.reason), retries[k])
	}

	b.WriteString("# HELP llm_proxy_rate_limit_rejections_total Total rate-limit or quota rejections.\n")
	b.WriteString("# TYPE llm_proxy_rate_limit_rejections_total counter\n")
	scopes := make([]string, 0, len(rateLimited))
	for k := range rateLimited {
		scopes = append(scopes, k)
	}
	sort.Strings(scopes)
	for _, k := range scopes {
		fmt.Fprintf(&b, "llm_proxy_rate_limit_rejections_total{scope=%s} %d\n", quote(k), rateLimited[k])
	}

	b.WriteString("# HELP llm_proxy_config_reloads_total Total config reload attempts.\n")
	b.WriteString("# TYPE llm_proxy_config_reloads_total counter\n")
	results := make([]string, 0, len(reloads))
	for k := range reloads {
		results = append(results, k)
	}
	sort.Strings(results)
	for _, k := range results {
		fmt.Fprintf(&b, "llm_proxy_config_reloads_total{result=%s} %d\n", quote(k), reloads[k])
	}

	b.WriteString("# HELP llm_proxy_channel_health Channel health status (1 for current state).\n")
	b.WriteString("# TYPE llm_proxy_channel_health gauge\n")
	channels := make([]string, 0, len(health))
	for k := range health {
		channels = append(channels, k)
	}
	sort.Strings(channels)
	for _, ch := range channels {
		fmt.Fprintf(&b, "llm_proxy_channel_health{channel=%s,status=%s} 1\n", quote(ch), quote(health[ch]))
	}

	b.WriteString("# HELP llm_proxy_circuit_breaker_state Circuit breaker state (1 for current state).\n")
	b.WriteString("# TYPE llm_proxy_circuit_breaker_state gauge\n")
	ckeys := make([]circuitKey, 0, len(circuits))
	for k := range circuits {
		ckeys = append(ckeys, k)
	}
	sort.Slice(ckeys, func(i, j int) bool {
		if ckeys[i].channel != ckeys[j].channel {
			return ckeys[i].channel < ckeys[j].channel
		}
		return ckeys[i].model < ckeys[j].model
	})
	for _, k := range ckeys {
		fmt.Fprintf(&b, "llm_proxy_circuit_breaker_state{channel=%s,model=%s,state=%s} 1\n",
			quote(k.channel), quote(k.model), quote(circuits[k]))
	}

	_, err := io.WriteString(w, b.String())
	return err
}

func writeHistogram(b *strings.Builder, name, labels string, h histogram) {
	for i, bound := range h.buckets {
		lbl := "le=" + quote(strconv.FormatFloat(bound, 'f', -1, 64))
		if labels != "" {
			lbl = labels + "," + lbl
		}
		fmt.Fprintf(b, "%s_bucket{%s} %d\n", name, lbl, h.counts[i])
	}
	lbl := "le=\"+Inf\""
	if labels != "" {
		lbl = labels + "," + lbl
	}
	fmt.Fprintf(b, "%s_bucket{%s} %d\n", name, lbl, h.count)
	fmt.Fprintf(b, "%s_sum%s %s\n", name, labelsBraces(labels), strconv.FormatFloat(h.sum, 'f', 6, 64))
	fmt.Fprintf(b, "%s_count%s %d\n", name, labelsBraces(labels), h.count)
}

func labelsBraces(labels string) string {
	if labels == "" {
		return ""
	}
	return "{" + labels + "}"
}

func quote(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\"", "\\\"")
	return `"` + s + `"`
}

func sortedRequestKeys(m map[requestKey]uint64) []requestKey {
	keys := make([]requestKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].endpoint != keys[j].endpoint {
			return keys[i].endpoint < keys[j].endpoint
		}
		return keys[i].status < keys[j].status
	})
	return keys
}

func sortedUpstreamKeys(m map[upstreamKey]uint64) []upstreamKey {
	keys := make([]upstreamKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].channel != keys[j].channel {
			return keys[i].channel < keys[j].channel
		}
		if keys[i].model != keys[j].model {
			return keys[i].model < keys[j].model
		}
		return keys[i].status < keys[j].status
	})
	return keys
}

func sortedTokenKeys(m map[tokenKey]uint64) []tokenKey {
	keys := make([]tokenKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].direction != keys[j].direction {
			return keys[i].direction < keys[j].direction
		}
		if keys[i].channel != keys[j].channel {
			return keys[i].channel < keys[j].channel
		}
		return keys[i].model < keys[j].model
	})
	return keys
}

func sortedRetryKeys(m map[retryKey]uint64) []retryKey {
	keys := make([]retryKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].channel != keys[j].channel {
			return keys[i].channel < keys[j].channel
		}
		return keys[i].reason < keys[j].reason
	})
	return keys
}

func sortedCacheTokenKeys(m map[cacheTokenKey]uint64) []cacheTokenKey {
	keys := make([]cacheTokenKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].kind != keys[j].kind {
			return keys[i].kind < keys[j].kind
		}
		if keys[i].channel != keys[j].channel {
			return keys[i].channel < keys[j].channel
		}
		return keys[i].model < keys[j].model
	})
	return keys
}

func sortedModelTokenKeys(m map[modelTokenKey]uint64) []modelTokenKey {
	keys := make([]modelTokenKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].channel != keys[j].channel {
			return keys[i].channel < keys[j].channel
		}
		return keys[i].model < keys[j].model
	})
	return keys
}

func sortedModalityTokenKeys(m map[modalityTokenKey]uint64) []modalityTokenKey {
	keys := make([]modalityTokenKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].direction != keys[j].direction {
			return keys[i].direction < keys[j].direction
		}
		if keys[i].modality != keys[j].modality {
			return keys[i].modality < keys[j].modality
		}
		if keys[i].channel != keys[j].channel {
			return keys[i].channel < keys[j].channel
		}
		return keys[i].model < keys[j].model
	})
	return keys
}

func sortedPredictionTokenKeys(m map[predictionTokenKey]uint64) []predictionTokenKey {
	keys := make([]predictionTokenKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].kind != keys[j].kind {
			return keys[i].kind < keys[j].kind
		}
		if keys[i].channel != keys[j].channel {
			return keys[i].channel < keys[j].channel
		}
		return keys[i].model < keys[j].model
	})
	return keys
}

func sortedModelModalityKeys(m map[modelModalityKey]uint64) []modelModalityKey {
	keys := make([]modelModalityKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].modality != keys[j].modality {
			return keys[i].modality < keys[j].modality
		}
		if keys[i].channel != keys[j].channel {
			return keys[i].channel < keys[j].channel
		}
		return keys[i].model < keys[j].model
	})
	return keys
}
