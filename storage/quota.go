package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

type quotaRow struct {
	requests      int64
	tokens        int64
	inputTokens   int64
	outputTokens  int64
	cacheRead     int64
	cacheCreation int64
	reasoning     int64
}

type quotaPeriodSet struct {
	minuteKey string
	dayKey    string
	monthKey  string
}

func quotaPeriodsFor(now time.Time) quotaPeriodSet {
	return quotaPeriodSet{
		minuteKey: now.Format("2006-01-02T15:04"),
		dayKey:    now.Format("2006-01-02"),
		monthKey:  now.Format("2006-01"),
	}
}

func hashAPIKey(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

func nextDay(now time.Time) time.Duration {
	next := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, 1)
	d := next.Sub(now)
	if d < 0 {
		return 0
	}
	return d
}

func nextMonth(now time.Time) time.Duration {
	next := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).AddDate(0, 1, 0)
	d := next.Sub(now)
	if d < 0 {
		return 0
	}
	return d
}

func nextMinute(now time.Time) time.Duration {
	next := now.Truncate(time.Minute).Add(time.Minute)
	d := next.Sub(now)
	if d < 0 {
		return 0
	}
	return d
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *sqlStore) loadQuotaRow(ctx context.Context, q rowQueryer, hash, periodType, periodKey string, lock bool) (quotaRow, error) {
	query := `SELECT requests, tokens, input_tokens, output_tokens, cache_read_tokens,
		cache_creation_tokens, reasoning_tokens
		FROM api_key_quota_usage
		WHERE api_key_hash = ? AND period_type = ? AND period_key = ?`
	if lock && s.isPG {
		query += " FOR UPDATE"
	}
	var row quotaRow
	err := q.QueryRowContext(ctx, s.q(query), hash, periodType, periodKey).Scan(
		&row.requests, &row.tokens, &row.inputTokens, &row.outputTokens,
		&row.cacheRead, &row.cacheCreation, &row.reasoning,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return quotaRow{}, nil
	}
	if err != nil {
		return quotaRow{}, err
	}
	return row, nil
}

const ensureQuotaRowSQL = `INSERT INTO api_key_quota_usage
	(api_key_hash, period_type, period_key, updated_at_ms)
	VALUES (?, ?, ?, ?)
	ON CONFLICT (api_key_hash, period_type, period_key)
	DO UPDATE SET updated_at_ms = excluded.updated_at_ms`

const addQuotaUsageSQL = `INSERT INTO api_key_quota_usage
	(api_key_hash, period_type, period_key, requests, tokens, input_tokens, output_tokens,
	 cache_read_tokens, cache_creation_tokens, reasoning_tokens, updated_at_ms)
	VALUES (?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (api_key_hash, period_type, period_key)
	DO UPDATE SET
		tokens = api_key_quota_usage.tokens + excluded.tokens,
		input_tokens = api_key_quota_usage.input_tokens + excluded.input_tokens,
		output_tokens = api_key_quota_usage.output_tokens + excluded.output_tokens,
		cache_read_tokens = api_key_quota_usage.cache_read_tokens + excluded.cache_read_tokens,
		cache_creation_tokens = api_key_quota_usage.cache_creation_tokens + excluded.cache_creation_tokens,
		reasoning_tokens = api_key_quota_usage.reasoning_tokens + excluded.reasoning_tokens,
		updated_at_ms = excluded.updated_at_ms`

// ReserveQuota atomically checks RPM/TPM/daily/monthly limits and increments
// the minute request counter when allowed.
func (s *sqlStore) ReserveQuota(ctx context.Context, apiKey string, limits QuotaLimits, now time.Time) error {
	hash := hashAPIKey(apiKey)
	periods := quotaPeriodsFor(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin quota reserve: %w", err)
	}
	defer tx.Rollback()

	periodsToEnsure := []struct {
		typ string
		key string
	}{
		{"minute", periods.minuteKey},
		{"day", periods.dayKey},
		{"month", periods.monthKey},
	}
	for _, p := range periodsToEnsure {
		if _, err := tx.ExecContext(ctx, s.q(ensureQuotaRowSQL), hash, p.typ, p.key, now.UnixMilli()); err != nil {
			return fmt.Errorf("ensure quota row %s: %w", p.typ, err)
		}
	}
	minuteRow, err := s.loadQuotaRow(ctx, tx, hash, "minute", periods.minuteKey, true)
	if err != nil {
		return fmt.Errorf("load minute quota: %w", err)
	}
	dayRow, err := s.loadQuotaRow(ctx, tx, hash, "day", periods.dayKey, true)
	if err != nil {
		return fmt.Errorf("load daily quota: %w", err)
	}
	monthRow, err := s.loadQuotaRow(ctx, tx, hash, "month", periods.monthKey, true)
	if err != nil {
		return fmt.Errorf("load monthly quota: %w", err)
	}

	if limits.DailyTokenQuota > 0 && dayRow.tokens >= int64(limits.DailyTokenQuota) {
		return &QuotaLimitError{
			Scope:      "daily_token_quota",
			Message:    fmt.Sprintf("daily token quota exceeded for API key %s", limits.Name),
			RetryAfter: nextDay(now),
		}
	}
	if limits.MonthlyTokenQuota > 0 && monthRow.tokens >= int64(limits.MonthlyTokenQuota) {
		return &QuotaLimitError{
			Scope:      "monthly_token_quota",
			Message:    fmt.Sprintf("monthly token quota exceeded for API key %s", limits.Name),
			RetryAfter: nextMonth(now),
		}
	}
	if limits.TPM > 0 && minuteRow.tokens >= int64(limits.TPM) {
		return &QuotaLimitError{
			Scope:      "tpm",
			Message:    fmt.Sprintf("tokens-per-minute limit exceeded for API key %s", limits.Name),
			RetryAfter: nextMinute(now),
		}
	}
	if limits.RPM > 0 && minuteRow.requests >= int64(limits.RPM) {
		return &QuotaLimitError{
			Scope:      "rpm",
			Message:    fmt.Sprintf("requests-per-minute limit exceeded for API key %s", limits.Name),
			RetryAfter: nextMinute(now),
		}
	}
	updateSQL := s.q(`UPDATE api_key_quota_usage
		SET requests = requests + 1, updated_at_ms = ?
		WHERE api_key_hash = ? AND period_type = ? AND period_key = ?`)
	if _, err := tx.ExecContext(ctx, updateSQL, now.UnixMilli(), hash, "minute", periods.minuteKey); err != nil {
		return fmt.Errorf("increment minute requests: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit quota reserve: %w", err)
	}
	return nil
}

// AddQuotaUsage incrementally adds token usage to minute, day, and month counters.
func (s *sqlStore) AddQuotaUsage(ctx context.Context, apiKey string, usage QuotaUsage, now time.Time) error {
	total := usage.InputTokens + usage.OutputTokens
	if apiKey == "" || (total <= 0 && usage.CacheReadTokens <= 0 && usage.CacheCreationTokens <= 0 && usage.ReasoningTokens <= 0) {
		return nil
	}
	hash := hashAPIKey(apiKey)
	periods := quotaPeriodsFor(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin quota usage: %w", err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, s.q(addQuotaUsageSQL))
	if err != nil {
		return fmt.Errorf("prepare quota usage: %w", err)
	}
	defer stmt.Close()
	for _, p := range []struct {
		typ string
		key string
	}{
		{"minute", periods.minuteKey},
		{"day", periods.dayKey},
		{"month", periods.monthKey},
	} {
		if _, err := stmt.ExecContext(ctx,
			hash, p.typ, p.key,
			total, usage.InputTokens, usage.OutputTokens,
			usage.CacheReadTokens, usage.CacheCreationTokens, usage.ReasoningTokens,
			now.UnixMilli(),
		); err != nil {
			return fmt.Errorf("add quota usage %s: %w", p.typ, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit quota usage: %w", err)
	}
	return nil
}

// QuotaStatus returns the current persisted counters for one API key.
func (s *sqlStore) QuotaStatus(ctx context.Context, apiKey string, now time.Time) (QuotaSnapshot, error) {
	hash := hashAPIKey(apiKey)
	periods := quotaPeriodsFor(now)
	minuteRow, err := s.loadQuotaRow(ctx, s.db, hash, "minute", periods.minuteKey, false)
	if err != nil {
		return QuotaSnapshot{}, fmt.Errorf("load minute quota: %w", err)
	}
	dayRow, err := s.loadQuotaRow(ctx, s.db, hash, "day", periods.dayKey, false)
	if err != nil {
		return QuotaSnapshot{}, fmt.Errorf("load daily quota: %w", err)
	}
	monthRow, err := s.loadQuotaRow(ctx, s.db, hash, "month", periods.monthKey, false)
	if err != nil {
		return QuotaSnapshot{}, fmt.Errorf("load monthly quota: %w", err)
	}
	return QuotaSnapshot{
		MinuteRequests: minuteRow.requests,
		MinuteTokens:   minuteRow.tokens,
		DayTokens:      dayRow.tokens,
		MonthTokens:    monthRow.tokens,
		MinuteBreakdown: QuotaBreakdown{
			InputTokens: minuteRow.inputTokens, OutputTokens: minuteRow.outputTokens,
			CacheReadTokens: minuteRow.cacheRead, CacheCreationTokens: minuteRow.cacheCreation,
			ReasoningTokens: minuteRow.reasoning,
		},
		DayBreakdown: QuotaBreakdown{
			InputTokens: dayRow.inputTokens, OutputTokens: dayRow.outputTokens,
			CacheReadTokens: dayRow.cacheRead, CacheCreationTokens: dayRow.cacheCreation,
			ReasoningTokens: dayRow.reasoning,
		},
		MonthBreakdown: QuotaBreakdown{
			InputTokens: monthRow.inputTokens, OutputTokens: monthRow.outputTokens,
			CacheReadTokens: monthRow.cacheRead, CacheCreationTokens: monthRow.cacheCreation,
			ReasoningTokens: monthRow.reasoning,
		},
	}, nil
}
