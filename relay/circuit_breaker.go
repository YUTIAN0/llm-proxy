package relay

import (
	"sync"
	"time"

	"github.com/llm-proxy/config"
)

// CircuitBreaker tracks per-channel health and prevents requests to known-bad channels.
type CircuitBreaker struct {
	mu            sync.Mutex
	state         string // "closed", "open", "half-open"
	failCount     int
	successCount  int
	lastFailTime  time.Time
	failThreshold int           // consecutive failures to trip (default 5)
	timeout       time.Duration // how long to stay open (default 30s)
	halfOpenMax   int           // requests allowed in half-open state (default 1)
	halfOpenUsed  int
	createdAt     time.Time
}

// channelCircuitBreakers stores per-channel circuit breakers.
var channelCircuitBreakers sync.Map

// defaultCircuitBreakerConfig returns the default configuration when none is set.
func defaultCircuitBreakerConfig() config.CircuitBreakerConfig {
	return config.CircuitBreakerConfig{
		Enabled:       true,
		FailThreshold: 5,
		Timeout:       "30s",
		HalfOpenMax:   1,
	}
}

// getCircuitBreaker returns the CircuitBreaker for a channel, creating one if needed.
func getCircuitBreaker(channelName string) *CircuitBreaker {
	if v, ok := channelCircuitBreakers.Load(channelName); ok {
		return v.(*CircuitBreaker)
	}

	cfg := getCBConfig()

	cb := &CircuitBreaker{
		state:         "closed",
		failThreshold: cfg.FailThreshold,
		halfOpenMax:   cfg.HalfOpenMax,
		createdAt:     time.Now(),
	}
	if d, err := time.ParseDuration(cfg.Timeout); err == nil && d > 0 {
		cb.timeout = d
	} else {
		cb.timeout = 30 * time.Second
	}

	// LoadOrStore avoids replacing a breaker that another goroutine just created.
	actual, _ := channelCircuitBreakers.LoadOrStore(channelName, cb)
	return actual.(*CircuitBreaker)
}

// getCBConfig returns the circuit breaker configuration from global config,
// filling defaults for unset fields.
func getCBConfig() config.CircuitBreakerConfig {
	cfg := defaultCircuitBreakerConfig()
	if globalCfg != nil && globalCfg.CircuitBreaker.Enabled {
		cfg = globalCfg.CircuitBreaker
	}
	if cfg.FailThreshold <= 0 {
		cfg.FailThreshold = 5
	}
	if cfg.HalfOpenMax <= 0 {
		cfg.HalfOpenMax = 1
	}
	if cfg.Timeout == "" {
		cfg.Timeout = "30s"
	}
	return cfg
}

// Allow returns true if the circuit breaker permits a request.
func (cb *CircuitBreaker) Allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	switch cb.state {
	case "closed":
		return true
	case "open":
		// Check if timeout has passed
		if time.Since(cb.lastFailTime) > cb.timeout {
			cb.state = "half-open"
			cb.halfOpenUsed = 1
			return true
		}
		return false
	case "half-open":
		if cb.halfOpenUsed < cb.halfOpenMax {
			cb.halfOpenUsed++
			return true
		}
		return false
	default:
		return true
	}
}

// RecordSuccess records a successful request.
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	switch cb.state {
	case "half-open":
		cb.successCount++
		// Transition back to closed after success in half-open
		cb.state = "closed"
		cb.failCount = 0
		cb.successCount = 0
	case "closed":
		cb.successCount++
		cb.failCount = 0 // Reset consecutive failures on success
	}
}

// RecordFailure records a failed request.
func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.lastFailTime = time.Now()

	switch cb.state {
	case "closed":
		cb.failCount++
		if cb.failCount >= cb.failThreshold {
			cb.state = "open"
		}
	case "half-open":
		// Trip the circuit breaker again on failure
		cb.state = "open"
		cb.failCount = cb.failThreshold
	}
}

// IsOpen returns true if the circuit breaker is in the open state.
func (cb *CircuitBreaker) IsOpen() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == "open" && time.Since(cb.lastFailTime) <= cb.timeout {
		return true
	}
	return false
}

// State returns the current state of the circuit breaker.
func (cb *CircuitBreaker) State() string {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == "open" && time.Since(cb.lastFailTime) > cb.timeout {
		return "half-open"
	}
	return cb.state
}

// Reset resets the circuit breaker to closed state.
func (cb *CircuitBreaker) Reset() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.state = "closed"
	cb.failCount = 0
	cb.successCount = 0
	cb.halfOpenUsed = 0
}

// getChannelCircuitBreaker returns the circuit breaker for a channel.
// If circuit breaker is disabled, returns nil.
func getChannelCircuitBreaker(channelName string) *CircuitBreaker {
	if globalCfg == nil || !globalCfg.CircuitBreaker.Enabled {
		return nil
	}
	return getCircuitBreaker(channelName)
}
