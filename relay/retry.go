package relay

import (
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/llm-proxy/config"
)

type retryPolicy struct {
	enabled           bool
	maxAttempts       int
	statusCodes       []int
	initialBackoff    time.Duration
	maxBackoff        time.Duration
	multiplier        float64
	jitter            float64
	respectRetryAfter bool
}

func retryPolicyFromConfig(cfg *config.Config) retryPolicy {
	p := retryPolicy{
		initialBackoff:    500 * time.Millisecond,
		maxBackoff:        10 * time.Second,
		multiplier:        2,
		jitter:            0.2,
		respectRetryAfter: true,
	}
	if cfg == nil {
		return p
	}
	p.enabled = cfg.Retry.Enabled
	p.maxAttempts = cfg.Retry.MaxAttempts
	if len(cfg.Retry.StatusCodes) > 0 {
		p.statusCodes = append([]int(nil), cfg.Retry.StatusCodes...)
	} else {
		p.statusCodes = []int{429, 500, 502, 503, 504}
	}
	if cfg.Retry.InitialBackoff != "" {
		if d, err := time.ParseDuration(cfg.Retry.InitialBackoff); err == nil && d >= 0 {
			p.initialBackoff = d
		}
	}
	if cfg.Retry.MaxBackoff != "" {
		if d, err := time.ParseDuration(cfg.Retry.MaxBackoff); err == nil && d >= 0 {
			p.maxBackoff = d
		}
	}
	if cfg.Retry.Multiplier > 0 {
		p.multiplier = cfg.Retry.Multiplier
	}
	if cfg.Retry.Jitter >= 0 && cfg.Retry.Jitter <= 1 {
		p.jitter = cfg.Retry.Jitter
	}
	if cfg.Retry.RespectRetryAfter != nil {
		p.respectRetryAfter = *cfg.Retry.RespectRetryAfter
	}
	return p
}

func (p retryPolicy) retryableStatus(status int) bool {
	for _, code := range p.statusCodes {
		if status == code {
			return true
		}
	}
	return false
}

// delay computes exponential backoff with optional jitter. A Retry-After value
// from upstream takes precedence when configured to be respected.
func (p retryPolicy) delay(attempt int, retryAfter time.Duration) time.Duration {
	if p.respectRetryAfter && retryAfter > 0 {
		if retryAfter > 5*time.Minute {
			return 5 * time.Minute
		}
		return retryAfter
	}
	if p.initialBackoff <= 0 {
		return 0
	}
	base := float64(p.initialBackoff) * math.Pow(p.multiplier, float64(attempt))
	if p.maxBackoff > 0 && base > float64(p.maxBackoff) {
		base = float64(p.maxBackoff)
	}
	if p.jitter > 0 {
		// Full-range symmetric jitter around the base delay.
		factor := 1 + (rand.Float64()*2-1)*p.jitter
		if factor < 0 {
			factor = 0
		}
		base *= factor
	}
	if base < 0 {
		return 0
	}
	return time.Duration(base)
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		d := t.Sub(now)
		if d > 0 {
			return d
		}
	}
	return 0
}

func currentRetryPolicy() retryPolicy {
	if rt := currentRuntime(); rt != nil {
		return rt.retryPolicy
	}
	return retryPolicyFromConfig(currentConfig())
}

func shouldRetryStatus(status int) bool {
	if currentConfig() == nil {
		return false
	}
	p := currentRetryPolicy()
	return p.enabled && p.retryableStatus(status)
}

func shouldRetry(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	return shouldRetryStatus(resp.StatusCode)
}
