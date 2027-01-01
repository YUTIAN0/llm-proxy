package channel

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/llm-proxy/config"
	"github.com/llm-proxy/storage"
)

type stubQuotaStore struct {
	reserveErr    error
	addErr        error
	statusErr     error
	status        storage.QuotaSnapshot
	reserveCalls  int
	addCalls      int
	statusCalls   int
	lastLimits    storage.QuotaLimits
	lastUsage     storage.QuotaUsage
	lastReserveKy string
}

func (s *stubQuotaStore) ReserveQuota(_ context.Context, apiKey string, limits storage.QuotaLimits, _ time.Time) error {
	s.reserveCalls++
	s.lastReserveKy = apiKey
	s.lastLimits = limits
	return s.reserveErr
}

func (s *stubQuotaStore) AddQuotaUsage(_ context.Context, _ string, usage storage.QuotaUsage, _ time.Time) error {
	s.addCalls++
	s.lastUsage = usage
	return s.addErr
}

func (s *stubQuotaStore) QuotaStatus(_ context.Context, _ string, _ time.Time) (storage.QuotaSnapshot, error) {
	s.statusCalls++
	return s.status, s.statusErr
}

func TestPersistentQuotaStoreIntegration(t *testing.T) {
	ResetRateLimitState()
	t.Cleanup(func() {
		SetQuotaStore(nil, false)
		ResetRateLimitState()
	})
	store := &stubQuotaStore{}
	SetQuotaStore(store, false)

	ak := &config.APIKeyConfig{Name: "user", RPM: 5, TPM: 100, DailyTokenQuota: 1000, MonthlyTokenQuota: 5000}
	if err := CheckAPIKeyLimits("sk-test", ak); err != nil {
		t.Fatalf("reserve should pass: %v", err)
	}
	if store.reserveCalls != 1 || store.lastReserveKy != "sk-test" {
		t.Fatalf("reserve not delegated: calls=%d key=%q", store.reserveCalls, store.lastReserveKy)
	}
	if store.lastLimits != (storage.QuotaLimits{Name: "user", RPM: 5, TPM: 100, DailyTokenQuota: 1000, MonthlyTokenQuota: 5000}) {
		t.Fatalf("limits not passed through: %+v", store.lastLimits)
	}

	// Zero limits never touch storage.
	if err := CheckAPIKeyLimits("sk-test", &config.APIKeyConfig{Name: "user"}); err != nil {
		t.Fatalf("zero-limit key failed: %v", err)
	}
	if store.reserveCalls != 1 {
		t.Fatalf("zero-limit key should not call store: calls=%d", store.reserveCalls)
	}

	store.reserveErr = &storage.QuotaLimitError{Scope: "rpm", Message: "limit hit", RetryAfter: 12 * time.Second}
	err := CheckAPIKeyLimits("sk-test", ak)
	var rlErr *RateLimitError
	if !errors.As(err, &rlErr) || rlErr.Scope != "rpm" || rlErr.Message != "limit hit" || rlErr.RetryAfter != 12*time.Second {
		t.Fatalf("quota limit error not translated: %v", err)
	}

	store.reserveErr = errors.New("database unavailable")
	err = CheckAPIKeyLimits("sk-test", ak)
	if !errors.As(err, &rlErr) || rlErr.Scope != "quota_storage" || !strings.Contains(rlErr.Message, "database unavailable") {
		t.Fatalf("expected closed fail mode rejection, got %v", err)
	}
	SetQuotaStore(store, true)
	if err := CheckAPIKeyLimits("sk-test", ak); err != nil {
		t.Fatalf("open fail mode should allow request: %v", err)
	}
	SetQuotaStore(store, false)
	store.reserveErr = nil

	RecordAPIKeyUsage("sk-test", UsageStats{
		InputTokens:         20,
		OutputTokens:        10,
		CacheReadTokens:     4,
		CacheCreationTokens: 3,
		ReasoningTokens:     2,
	})
	if store.addCalls != 1 {
		t.Fatalf("usage not delegated: calls=%d", store.addCalls)
	}
	wantUsage := storage.QuotaUsage{
		InputTokens: 20, OutputTokens: 10, CacheReadTokens: 4, CacheCreationTokens: 3, ReasoningTokens: 2,
	}
	if store.lastUsage != wantUsage {
		t.Fatalf("usage mismatch: got %+v want %+v", store.lastUsage, wantUsage)
	}
	// Empty usage is ignored before reaching storage.
	RecordAPIKeyUsage("sk-test", UsageStats{})
	if store.addCalls != 1 {
		t.Fatalf("empty usage should not call store: calls=%d", store.addCalls)
	}

	store.status = storage.QuotaSnapshot{
		MinuteRequests: 3,
		MinuteTokens:   120,
		DayTokens:      900,
		MonthTokens:    4000,
		MinuteBreakdown: storage.QuotaBreakdown{
			InputTokens: 80, OutputTokens: 40, CacheReadTokens: 10, CacheCreationTokens: 5, ReasoningTokens: 2,
		},
		DayBreakdown:   storage.QuotaBreakdown{InputTokens: 500, OutputTokens: 400},
		MonthBreakdown: storage.QuotaBreakdown{InputTokens: 2000, OutputTokens: 2000},
	}
	status := APIKeyQuotaStatus("sk-test", ak)
	want := map[string]int{
		"minute_requests":              3,
		"minute_tokens":                120,
		"day_tokens":                   900,
		"month_tokens":                 4000,
		"minute_input_tokens":          80,
		"minute_output_tokens":         40,
		"minute_cache_read_tokens":     10,
		"minute_cache_creation_tokens": 5,
		"minute_reasoning_tokens":      2,
		"day_input_tokens":             500,
		"day_output_tokens":            400,
		"month_input_tokens":           2000,
		"month_output_tokens":          2000,
	}
	for k, v := range want {
		if status[k] != v {
			t.Errorf("status[%q] = %v, want %d (status=%v)", k, status[k], v, status)
		}
	}
	if status["name"] != "user" || status["rpm"] != 5 || status["tpm"] != 100 ||
		status["daily_token_quota"] != 1000 || status["monthly_token_quota"] != 5000 {
		t.Fatalf("quota metadata missing: %v", status)
	}

	// Status query failure falls back to in-memory counters.
	store.statusErr = errors.New("query failed")
	fallback := APIKeyQuotaStatus("sk-fallback", nil)
	if fallback["minute_requests"] != 0 || fallback["day_tokens"] != 0 {
		t.Fatalf("unexpected fallback status: %v", fallback)
	}
	store.statusErr = nil

	// Clearing the store restores in-memory quota behavior.
	SetQuotaStore(nil, false)
	ResetRateLimitState()
	rpmAK := &config.APIKeyConfig{Name: "mem", RPM: 1}
	if err := CheckAPIKeyLimits("mem-key", rpmAK); err != nil {
		t.Fatalf("memory reserve 1: %v", err)
	}
	if err := CheckAPIKeyLimits("mem-key", rpmAK); err == nil {
		t.Fatal("memory rpm limit should be enforced after clearing store")
	}
}
