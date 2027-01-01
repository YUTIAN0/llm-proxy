package channel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/metrics"
	"github.com/llm-proxy/proxy"
)

type HealthStatus string

const (
	Healthy   HealthStatus = "healthy"
	Unhealthy HealthStatus = "unhealthy"
	Unknown   HealthStatus = "unknown"
)

type ChannelHealth struct {
	Name            string
	Status          HealthStatus
	ConsecutiveFail int
	ConsecutiveOk   int
	LastCheck       time.Time
	LastError       string
	ResponseTime    time.Duration
	mu              sync.RWMutex
}

type HealthChecker struct {
	mu                 sync.RWMutex
	channels           map[string]*ChannelHealth
	interval           time.Duration
	timeout            time.Duration
	unhealthyThreshold int
	healthyThreshold   int
	stopCh             chan struct{}
	stopOnce           sync.Once
}

var (
	healthChecker   *HealthChecker
	healthCheckerMu sync.RWMutex
)

func (hc *HealthChecker) stop() {
	if hc == nil {
		return
	}
	hc.stopOnce.Do(func() { close(hc.stopCh) })
}

// StopHealthChecker stops the background health checker, if running.
func StopHealthChecker() {
	healthCheckerMu.Lock()
	hc := healthChecker
	healthChecker = nil
	healthCheckerMu.Unlock()
	hc.stop()
	manager.mu.RLock()
	for name := range manager.channels {
		metrics.SetChannelHealth(name, string(Unknown))
	}
	manager.mu.RUnlock()
}

func InitHealthChecker(cfg config.HealthCheckConfig, channels map[string]*config.ChannelConfig) {
	if !cfg.Enabled {
		StopHealthChecker()
		return
	}

	hc := &HealthChecker{
		channels:           make(map[string]*ChannelHealth),
		unhealthyThreshold: cfg.UnhealthyThreshold,
		healthyThreshold:   cfg.HealthyThreshold,
		stopCh:             make(chan struct{}),
	}
	if hc.unhealthyThreshold <= 0 {
		hc.unhealthyThreshold = 1
	}
	if hc.healthyThreshold <= 0 {
		hc.healthyThreshold = 1
	}

	if cfg.Interval == "" {
		cfg.Interval = "30s"
	}
	d, err := time.ParseDuration(cfg.Interval)
	if err == nil {
		hc.interval = d
	} else {
		hc.interval = 30 * time.Second
	}

	if cfg.Timeout == "" {
		cfg.Timeout = "5s"
	}
	to, err := time.ParseDuration(cfg.Timeout)
	if err == nil {
		hc.timeout = to
	} else {
		hc.timeout = 5 * time.Second
	}

	healthCheckerMu.Lock()
	old := healthChecker
	healthChecker = hc
	healthCheckerMu.Unlock()
	old.stop()

	// Initialize health status for all channels
	for name, ch := range channels {
		hc.channels[name] = &ChannelHealth{
			Name:   ch.Name,
			Status: Unknown,
			mu:     sync.RWMutex{},
		}
		metrics.SetChannelHealth(name, string(Unknown))
	}

	if hc.interval > 0 {
		go hc.runTicker()
	}
}

func (hc *HealthChecker) runTicker() {
	ticker := time.NewTicker(hc.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			hc.checkAll()
		case <-hc.stopCh:
			return
		}
	}
}

func (hc *HealthChecker) checkAll() {
	hc.mu.RLock()
	names := make([]string, 0, len(hc.channels))
	for name := range hc.channels {
		names = append(names, name)
	}
	hc.mu.RUnlock()

	for _, name := range names {
		hc.checkChannel(name)
	}
}

func (hc *HealthChecker) checkChannel(name string) {
	hc.mu.RLock()
	chHealth, ok := hc.channels[name]
	hc.mu.RUnlock()

	if !ok {
		return
	}

	// Use the channel's base_url to make a lightweight, format-appropriate health check
	ch := GetByName(name)
	if ch == nil {
		chHealth.mu.Lock()
		chHealth.Status = Unhealthy
		chHealth.LastError = "channel not found"
		chHealth.LastCheck = time.Now()
		chHealth.mu.Unlock()
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), hc.timeout)
	defer cancel()
	req, err := buildProbeRequest(ctx, ch)
	if err != nil {
		chHealth.mu.Lock()
		hc.recordFailureLocked(chHealth, fmt.Sprintf("failed to create request: %v", err))
		chHealth.LastCheck = time.Now()
		chHealth.mu.Unlock()
		return
	}

	client := proxy.GetClientWithTimeout(hc.timeout)
	start := time.Now()
	resp, err := client.Do(req)
	elapsed := time.Since(start)

	if err != nil {
		chHealth.mu.Lock()
		hc.recordFailureLocked(chHealth, err.Error())
		chHealth.LastCheck = time.Now()
		chHealth.ResponseTime = elapsed
		status := chHealth.Status
		chHealth.mu.Unlock()
		metrics.SetChannelHealth(name, string(status))
		log.Printf("[health] channel=%s status=%s error=%s duration=%v", name, status, err, elapsed)
		logger.Error("health check failed",
			logger.Fields{"code": logger.CodeHealthUnhealthy, "channel": name, "error": err.Error(), "duration": elapsed})
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	chHealth.mu.Lock()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		chHealth.ConsecutiveOk++
		chHealth.ConsecutiveFail = 0
		if chHealth.ConsecutiveOk >= hc.healthyThreshold {
			chHealth.Status = Healthy
		}
		chHealth.LastError = ""
	} else {
		hc.recordFailureLocked(chHealth, fmt.Sprintf("status code %d", resp.StatusCode))
	}
	chHealth.LastCheck = time.Now()
	chHealth.ResponseTime = elapsed
	status := chHealth.Status
	okCount, failCount := chHealth.ConsecutiveOk, chHealth.ConsecutiveFail
	chHealth.mu.Unlock()
	metrics.SetChannelHealth(name, string(status))

	log.Printf("[health] channel=%s status=%s consecutive_ok=%d consecutive_fail=%d duration=%v",
		name, status, okCount, failCount, elapsed)
	logger.Info("health check",
		logger.Fields{"channel": name, "status": string(status), "consecutive_ok": okCount, "consecutive_fail": failCount, "duration": elapsed})
}

// recordFailureLocked updates failure counters; caller must hold chHealth.mu.
func (hc *HealthChecker) recordFailureLocked(chHealth *ChannelHealth, msg string) {
	chHealth.ConsecutiveFail++
	chHealth.ConsecutiveOk = 0
	if chHealth.ConsecutiveFail >= hc.unhealthyThreshold {
		chHealth.Status = Unhealthy
	}
	chHealth.LastError = msg
}

// buildProbeRequest builds a minimal request appropriate for the channel's upstream format.
func buildProbeRequest(ctx context.Context, ch *config.ChannelConfig) (*http.Request, error) {
	baseURL := strings.TrimRight(ch.BaseURL, "/")
	baseNoV1 := strings.TrimSuffix(baseURL, "/v1")
	model := "gpt-3.5-turbo"
	if len(ch.Models) > 0 && ch.Models[0] != "" {
		model = ch.Models[0]
	}

	var url string
	var body []byte

	switch ch.Format {
	case "claude":
		url = baseNoV1 + "/v1/messages"
		body = []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"ping"}],"max_tokens":1}`, model))
	case "openai_to_gemini":
		url = fmt.Sprintf("%s/v1beta/models/%s:generateContent", baseURL, model)
		body = []byte(`{"contents":[{"role":"user","parts":[{"text":"ping"}]}]}`)
	default:
		url = baseNoV1 + "/v1/chat/completions"
		body = []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"ping"}],"max_tokens":1}`, model))
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range ch.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	apiKey := FirstChannelKey(ch)
	switch ch.Format {
	case "claude":
		if apiKey != "" {
			req.Header.Set("x-api-key", apiKey)
		}
		req.Header.Set("anthropic-version", "2023-06-01")
	case "openai_to_gemini":
		if apiKey != "" {
			req.Header.Set("x-goog-api-key", apiKey)
		}
	default:
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}
	return req, nil
}

// IsHealthy returns true if the channel is healthy or unknown (not yet checked)
func IsHealthy(name string) bool {
	healthCheckerMu.RLock()
	hc := healthChecker
	healthCheckerMu.RUnlock()
	if hc == nil {
		return true
	}

	hc.mu.RLock()
	ch, ok := hc.channels[name]
	hc.mu.RUnlock()

	if !ok {
		return true
	}

	ch.mu.RLock()
	defer ch.mu.RUnlock()
	return ch.Status != Unhealthy
}

// GetHealthStatus returns the health status of a channel
func GetHealthStatus(name string) HealthStatus {
	healthCheckerMu.RLock()
	hc := healthChecker
	healthCheckerMu.RUnlock()
	if hc == nil {
		return Unknown
	}

	hc.mu.RLock()
	ch, ok := hc.channels[name]
	hc.mu.RUnlock()

	if !ok {
		return Unknown
	}

	ch.mu.RLock()
	defer ch.mu.RUnlock()
	return ch.Status
}

// GetAllHealth returns health status of all channels
func GetAllHealth() []map[string]any {
	healthCheckerMu.RLock()
	hc := healthChecker
	healthCheckerMu.RUnlock()
	if hc == nil {
		return nil
	}

	hc.mu.RLock()
	defer hc.mu.RUnlock()

	result := make([]map[string]any, 0, len(hc.channels))
	for _, ch := range hc.channels {
		ch.mu.RLock()
		result = append(result, map[string]any{
			"name":             ch.Name,
			"status":           ch.Status,
			"consecutive_fail": ch.ConsecutiveFail,
			"consecutive_ok":   ch.ConsecutiveOk,
			"last_check":       ch.LastCheck,
			"last_error":       ch.LastError,
			"response_time_ms": ch.ResponseTime.Milliseconds(),
		})
		ch.mu.RUnlock()
	}

	return result
}
