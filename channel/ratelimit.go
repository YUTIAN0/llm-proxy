package channel

import (
	"fmt"
	"sync"
	"time"

	"github.com/llm-proxy/config"
)

// RateLimitError is returned when an API key exceeds a rate limit or quota.
type RateLimitError struct {
	Scope      string
	Message    string
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

type tokenBreakdown struct {
	InputTokens         int
	OutputTokens        int
	CacheReadTokens     int
	CacheCreationTokens int
	ReasoningTokens     int
}

func (b *tokenBreakdown) add(u UsageStats) {
	b.InputTokens += u.InputTokens
	b.OutputTokens += u.OutputTokens
	b.CacheReadTokens += u.CacheReadTokens
	b.CacheCreationTokens += u.CacheCreationTokens
	b.ReasoningTokens += u.ReasoningTokens
}

type quotaState struct {
	minuteStart     time.Time
	minuteReqs      int
	minuteTokens    int
	minuteBreakdown tokenBreakdown
	dayKey          string
	dayTokens       int
	dayBreakdown    tokenBreakdown
	monthKey        string
	monthTokens     int
	monthBreakdown  tokenBreakdown
}

type rateLimiter struct {
	mu    sync.Mutex
	state map[string]*quotaState
}

var apiKeyRateLimiter = &rateLimiter{state: make(map[string]*quotaState)}

func quotaPeriods(now time.Time) (minuteStart time.Time, dayKey, monthKey string) {
	minuteStart = now.Truncate(time.Minute)
	dayKey = now.Format("2006-01-02")
	monthKey = now.Format("2006-01")
	return
}

func (rl *rateLimiter) stateForLocked(key string, now time.Time) *quotaState {
	st := rl.state[key]
	if st == nil {
		st = &quotaState{}
		rl.state[key] = st
	}
	minuteStart, dayKey, monthKey := quotaPeriods(now)
	if st.minuteStart.IsZero() || !st.minuteStart.Equal(minuteStart) {
		st.minuteStart = minuteStart
		st.minuteReqs = 0
		st.minuteTokens = 0
		st.minuteBreakdown = tokenBreakdown{}
	}
	if st.dayKey != dayKey {
		st.dayKey = dayKey
		st.dayTokens = 0
		st.dayBreakdown = tokenBreakdown{}
	}
	if st.monthKey != monthKey {
		st.monthKey = monthKey
		st.monthTokens = 0
		st.monthBreakdown = tokenBreakdown{}
	}
	return st
}

// CheckAPIKeyLimits validates RPM, TPM, daily and monthly token quotas for an
// API key before the request is forwarded. RPM is incremented on success.
func CheckAPIKeyLimits(apiKey string, ak *config.APIKeyConfig) error {
	if ak == nil || (ak.RPM <= 0 && ak.TPM <= 0 && ak.DailyTokenQuota <= 0 && ak.MonthlyTokenQuota <= 0) {
		return nil
	}
	now := time.Now()
	rl := apiKeyRateLimiter
	rl.mu.Lock()
	defer rl.mu.Unlock()
	st := rl.stateForLocked(apiKey, now)

	if ak.DailyTokenQuota > 0 && st.dayTokens >= ak.DailyTokenQuota {
		next := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, 1)
		return &RateLimitError{
			Scope:      "daily_token_quota",
			Message:    fmt.Sprintf("daily token quota exceeded for API key %s", ak.Name),
			RetryAfter: time.Until(next),
		}
	}
	if ak.MonthlyTokenQuota > 0 && st.monthTokens >= ak.MonthlyTokenQuota {
		next := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).AddDate(0, 1, 0)
		return &RateLimitError{
			Scope:      "monthly_token_quota",
			Message:    fmt.Sprintf("monthly token quota exceeded for API key %s", ak.Name),
			RetryAfter: time.Until(next),
		}
	}
	if ak.TPM > 0 && st.minuteTokens >= ak.TPM {
		return &RateLimitError{
			Scope:      "tpm",
			Message:    fmt.Sprintf("tokens-per-minute limit exceeded for API key %s", ak.Name),
			RetryAfter: time.Until(st.minuteStart.Add(time.Minute)),
		}
	}
	if ak.RPM > 0 && st.minuteReqs >= ak.RPM {
		return &RateLimitError{
			Scope:      "rpm",
			Message:    fmt.Sprintf("requests-per-minute limit exceeded for API key %s", ak.Name),
			RetryAfter: time.Until(st.minuteStart.Add(time.Minute)),
		}
	}
	st.minuteReqs++
	return nil
}

// RecordAPIKeyTokenUsage adds consumed tokens to the API key's rolling minute,
// daily and monthly counters.
func RecordAPIKeyTokenUsage(apiKey string, tokens int) {
	if apiKey == "" || tokens <= 0 {
		return
	}
	now := time.Now()
	rl := apiKeyRateLimiter
	rl.mu.Lock()
	defer rl.mu.Unlock()
	st := rl.stateForLocked(apiKey, now)
	st.minuteTokens += tokens
	st.dayTokens += tokens
	st.monthTokens += tokens
}

// RecordAPIKeyUsage adds normalized token usage plus cache/reasoning
// breakdowns to the API key's rolling minute, daily and monthly counters.
func RecordAPIKeyUsage(apiKey string, usage UsageStats) {
	total := usage.InputTokens + usage.OutputTokens
	if apiKey == "" || (total <= 0 && usage.CacheReadTokens <= 0 && usage.CacheCreationTokens <= 0 && usage.ReasoningTokens <= 0) {
		return
	}
	now := time.Now()
	rl := apiKeyRateLimiter
	rl.mu.Lock()
	defer rl.mu.Unlock()
	st := rl.stateForLocked(apiKey, now)
	st.minuteTokens += total
	st.dayTokens += total
	st.monthTokens += total
	st.minuteBreakdown.add(usage)
	st.dayBreakdown.add(usage)
	st.monthBreakdown.add(usage)
}

func addBreakdownFields(usage map[string]any, prefix string, b tokenBreakdown) {
	usage[prefix+"_input_tokens"] = b.InputTokens
	usage[prefix+"_output_tokens"] = b.OutputTokens
	usage[prefix+"_cache_read_tokens"] = b.CacheReadTokens
	usage[prefix+"_cache_creation_tokens"] = b.CacheCreationTokens
	usage[prefix+"_reasoning_tokens"] = b.ReasoningTokens
}

// ResetRateLimitState clears all in-memory rate limit counters.
func ResetRateLimitState() {
	rl := apiKeyRateLimiter
	rl.mu.Lock()
	rl.state = make(map[string]*quotaState)
	rl.mu.Unlock()
}

// APIKeyQuotaStatus returns current rolling usage for an API key, used by the
// admin stats endpoint.
func APIKeyQuotaStatus(apiKey string, ak *config.APIKeyConfig) map[string]any {
	now := time.Now()
	rl := apiKeyRateLimiter
	rl.mu.Lock()
	st := rl.stateForLocked(apiKey, now)
	usage := map[string]any{
		"minute_requests": st.minuteReqs,
		"minute_tokens":   st.minuteTokens,
		"day_tokens":      st.dayTokens,
		"month_tokens":    st.monthTokens,
	}
	addBreakdownFields(usage, "minute", st.minuteBreakdown)
	addBreakdownFields(usage, "day", st.dayBreakdown)
	addBreakdownFields(usage, "month", st.monthBreakdown)
	rl.mu.Unlock()
	if ak != nil {
		usage["name"] = ak.Name
		usage["rpm"] = ak.RPM
		usage["tpm"] = ak.TPM
		usage["daily_token_quota"] = ak.DailyTokenQuota
		usage["monthly_token_quota"] = ak.MonthlyTokenQuota
	}
	return usage
}
