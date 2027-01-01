package storage

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestQuotaReserveLimits(t *testing.T) {
	ss, _ := openTestSQLite(t)
	ctx := context.Background()
	now := time.Date(2026, 5, 10, 12, 30, 0, 0, time.Local)

	limits := QuotaLimits{Name: "user", RPM: 2, TPM: 100, DailyTokenQuota: 500, MonthlyTokenQuota: 1000}
	if err := ss.ReserveQuota(ctx, "rpm-key", limits, now); err != nil {
		t.Fatalf("reserve 1: %v", err)
	}
	if err := ss.ReserveQuota(ctx, "rpm-key", limits, now); err != nil {
		t.Fatalf("reserve 2: %v", err)
	}
	err := ss.ReserveQuota(ctx, "rpm-key", limits, now)
	var qle *QuotaLimitError
	if !errors.As(err, &qle) || qle.Scope != "rpm" || qle.RetryAfter <= 0 || qle.RetryAfter > time.Minute {
		t.Fatalf("expected rpm quota error, got %v", err)
	}
	snap, err := ss.QuotaStatus(ctx, "rpm-key", now)
	if err != nil {
		t.Fatalf("quota status: %v", err)
	}
	if snap.MinuteRequests != 2 {
		t.Fatalf("rejected request should not increment counter: %+v", snap)
	}

	// Next minute starts with a fresh request counter.
	if err := ss.ReserveQuota(ctx, "rpm-key", limits, now.Add(time.Minute)); err != nil {
		t.Fatalf("reserve next minute: %v", err)
	}
	snap, err = ss.QuotaStatus(ctx, "rpm-key", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("quota status next minute: %v", err)
	}
	if snap.MinuteRequests != 1 {
		t.Fatalf("next minute requests = %d, want 1", snap.MinuteRequests)
	}
	snap, err = ss.QuotaStatus(ctx, "rpm-key", now)
	if err != nil {
		t.Fatalf("quota status original minute: %v", err)
	}
	if snap.MinuteRequests != 2 {
		t.Fatalf("original minute requests = %d, want 2", snap.MinuteRequests)
	}
}

func TestQuotaTokenLimitsAndBreakdown(t *testing.T) {
	ss, _ := openTestSQLite(t)
	ctx := context.Background()
	now := time.Date(2026, 5, 10, 12, 30, 0, 0, time.Local)

	if err := ss.AddQuotaUsage(ctx, "tpm-key", QuotaUsage{
		InputTokens:         60,
		OutputTokens:        10,
		CacheReadTokens:     30,
		CacheCreationTokens: 5,
		ReasoningTokens:     4,
	}, now); err != nil {
		t.Fatalf("add usage: %v", err)
	}
	snap, err := ss.QuotaStatus(ctx, "tpm-key", now)
	if err != nil {
		t.Fatalf("quota status: %v", err)
	}
	if snap.MinuteTokens != 70 || snap.DayTokens != 70 || snap.MonthTokens != 70 {
		t.Fatalf("total tokens mismatch: %+v", snap)
	}
	for _, b := range []QuotaBreakdown{snap.MinuteBreakdown, snap.DayBreakdown, snap.MonthBreakdown} {
		if b.InputTokens != 60 || b.OutputTokens != 10 || b.CacheReadTokens != 30 ||
			b.CacheCreationTokens != 5 || b.ReasoningTokens != 4 {
			t.Fatalf("breakdown mismatch: %+v", b)
		}
	}

	err = ss.ReserveQuota(ctx, "tpm-key", QuotaLimits{Name: "u", TPM: 70}, now)
	var qle *QuotaLimitError
	if !errors.As(err, &qle) || qle.Scope != "tpm" || qle.RetryAfter <= 0 {
		t.Fatalf("expected tpm limit, got %v", err)
	}
	if err := ss.ReserveQuota(ctx, "tpm-key", QuotaLimits{Name: "u", TPM: 71}, now); err != nil {
		t.Fatalf("reserve under tpm limit failed: %v", err)
	}

	err = ss.ReserveQuota(ctx, "tpm-key", QuotaLimits{Name: "u", DailyTokenQuota: 70}, now)
	if !errors.As(err, &qle) || qle.Scope != "daily_token_quota" || qle.RetryAfter <= 0 {
		t.Fatalf("expected daily limit, got %v", err)
	}
	err = ss.ReserveQuota(ctx, "tpm-key", QuotaLimits{Name: "u", MonthlyTokenQuota: 70}, now)
	if !errors.As(err, &qle) || qle.Scope != "monthly_token_quota" || qle.RetryAfter <= 0 {
		t.Fatalf("expected monthly limit, got %v", err)
	}

	// Empty usage is a no-op.
	if err := ss.AddQuotaUsage(ctx, "zero-key", QuotaUsage{}, now); err != nil {
		t.Fatalf("empty usage: %v", err)
	}
	zero, err := ss.QuotaStatus(ctx, "zero-key", now)
	if err != nil {
		t.Fatalf("zero quota status: %v", err)
	}
	if zero.MinuteRequests != 0 || zero.MinuteTokens != 0 || zero.DayTokens != 0 || zero.MonthTokens != 0 {
		t.Fatalf("expected zero snapshot, got %+v", zero)
	}
}

func TestQuotaPersistsAcrossReopenAndHashesKey(t *testing.T) {
	path := t.TempDir() + "/quota.db"
	store, err := Open(Options{Driver: "sqlite", DSN: path})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Date(2026, 5, 10, 12, 30, 0, 0, time.Local)
	rawKey := "sk-secret-test-key"
	if err := store.ReserveQuota(ctx, rawKey, QuotaLimits{Name: "u", RPM: 10}, now); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := store.AddQuotaUsage(ctx, rawKey, QuotaUsage{InputTokens: 5, OutputTokens: 5}, now); err != nil {
		t.Fatalf("add usage: %v", err)
	}
	ss := store.(*sqlStore)
	var storedHash string
	if err := ss.db.QueryRowContext(ctx,
		"SELECT api_key_hash FROM api_key_quota_usage WHERE period_type = ? AND period_key = ?",
		"minute", "2026-05-10T12:30").Scan(&storedHash); err != nil {
		t.Fatalf("query stored hash: %v", err)
	}
	if storedHash != hashAPIKey(rawKey) || storedHash == rawKey {
		t.Fatalf("api key was not hashed correctly: %q", storedHash)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(Options{Driver: "sqlite", DSN: path})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if err := reopened.Migrate(ctx); err != nil {
		t.Fatalf("migrate reopened: %v", err)
	}
	snap, err := reopened.QuotaStatus(ctx, rawKey, now)
	if err != nil {
		t.Fatalf("status reopened: %v", err)
	}
	if snap.MinuteRequests != 1 || snap.MinuteTokens != 10 || snap.DayTokens != 10 || snap.MonthTokens != 10 {
		t.Fatalf("persisted quota mismatch after reopen: %+v", snap)
	}
}

func TestQuotaConcurrency(t *testing.T) {
	ss, _ := openTestSQLite(t)
	ctx := context.Background()
	now := time.Date(2026, 5, 10, 12, 30, 0, 0, time.Local)

	const workers = 25
	const rpm = 10
	limits := QuotaLimits{Name: "u", RPM: rpm}
	var wg sync.WaitGroup
	var okCount, rpmCount, otherCount atomic.Int64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := ss.ReserveQuota(ctx, "concurrent-key", limits, now)
			if err == nil {
				okCount.Add(1)
				return
			}
			var qle *QuotaLimitError
			if errors.As(err, &qle) && qle.Scope == "rpm" {
				rpmCount.Add(1)
				return
			}
			otherCount.Add(1)
		}()
	}
	wg.Wait()
	if okCount.Load() != rpm || rpmCount.Load() != workers-rpm || otherCount.Load() != 0 {
		t.Fatalf("reserve results ok=%d rpm=%d other=%d", okCount.Load(), rpmCount.Load(), otherCount.Load())
	}
	snap, err := ss.QuotaStatus(ctx, "concurrent-key", now)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if snap.MinuteRequests != rpm {
		t.Fatalf("minute requests = %d, want %d", snap.MinuteRequests, rpm)
	}

	const usageWorkers = 20
	for i := 0; i < usageWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := ss.AddQuotaUsage(ctx, "concurrent-key", QuotaUsage{InputTokens: 3, OutputTokens: 2}, now); err != nil {
				t.Errorf("add usage: %v", err)
			}
		}()
	}
	wg.Wait()
	snap, err = ss.QuotaStatus(ctx, "concurrent-key", now)
	if err != nil {
		t.Fatalf("status after usage: %v", err)
	}
	const wantTokens = usageWorkers * 5
	if snap.MinuteTokens != wantTokens || snap.DayTokens != wantTokens || snap.MonthTokens != wantTokens {
		t.Fatalf("token totals mismatch: %+v", snap)
	}
	if snap.MinuteBreakdown.InputTokens != usageWorkers*3 || snap.MinuteBreakdown.OutputTokens != usageWorkers*2 {
		t.Fatalf("breakdown mismatch: %+v", snap.MinuteBreakdown)
	}
}

func TestQuotaPeriodHelpers(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 59, 30, 0, time.UTC)
	periods := quotaPeriodsFor(now)
	if periods.minuteKey != "2026-12-31T23:59" || periods.dayKey != "2026-12-31" || periods.monthKey != "2026-12" {
		t.Fatalf("unexpected period keys: %+v", periods)
	}
	if got := nextDay(now); got <= 0 || got > 31*time.Second {
		t.Fatalf("unexpected nextDay duration: %v", got)
	}
	if got := nextMonth(now); got <= 0 {
		t.Fatalf("unexpected nextMonth duration: %v", got)
	}
	if got := nextMinute(now); got <= 0 || got > 30*time.Second {
		t.Fatalf("unexpected nextMinute duration: %v", got)
	}
}
