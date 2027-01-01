package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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

type rowsQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// loadQuotaRows fetches the minute, day and month rows in one query. When
// lock is true on PostgreSQL the rows are locked FOR UPDATE.
func (s *sqlStore) loadQuotaRows(ctx context.Context, q rowsQueryer, hash string, periods quotaPeriodSet, lock bool) (minute, day, month quotaRow, err error) {
	query := `SELECT period_type, requests, tokens, input_tokens, output_tokens,
		cache_read_tokens, cache_creation_tokens, reasoning_tokens
		FROM api_key_quota_usage
		WHERE api_key_hash = ? AND (
			(period_type = 'minute' AND period_key = ?) OR
			(period_type = 'day' AND period_key = ?) OR
			(period_type = 'month' AND period_key = ?)
		)`
	if lock && s.isPG {
		query += " FOR UPDATE"
	}
	rows, err := q.QueryContext(ctx, s.q(query), hash, periods.minuteKey, periods.dayKey, periods.monthKey)
	if err != nil {
		return quotaRow{}, quotaRow{}, quotaRow{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var periodType string
		var row quotaRow
		if err := rows.Scan(
			&periodType, &row.requests, &row.tokens, &row.inputTokens, &row.outputTokens,
			&row.cacheRead, &row.cacheCreation, &row.reasoning,
		); err != nil {
			return quotaRow{}, quotaRow{}, quotaRow{}, err
		}
		switch periodType {
		case "minute":
			minute = row
		case "day":
			day = row
		case "month":
			month = row
		}
	}
	if err := rows.Err(); err != nil {
		return quotaRow{}, quotaRow{}, quotaRow{}, err
	}
	return minute, day, month, nil
}

const ensureQuotaRowsSQL = `INSERT INTO api_key_quota_usage
	(api_key_hash, period_type, period_key, updated_at_ms)
	VALUES (?, 'minute', ?, ?), (?, 'day', ?, ?), (?, 'month', ?, ?)
	ON CONFLICT (api_key_hash, period_type, period_key)
	DO UPDATE SET updated_at_ms = excluded.updated_at_ms`

const addQuotaUsageRowsSQL = `INSERT INTO api_key_quota_usage
	(api_key_hash, period_type, period_key, requests, tokens, input_tokens, output_tokens,
	 cache_read_tokens, cache_creation_tokens, reasoning_tokens, updated_at_ms)
	VALUES
		(?, 'minute', ?, 0, ?, ?, ?, ?, ?, ?, ?),
		(?, 'day', ?, 0, ?, ?, ?, ?, ?, ?, ?),
		(?, 'month', ?, 0, ?, ?, ?, ?, ?, ?, ?)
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
	nowMS := now.UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin quota reserve: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, s.q(ensureQuotaRowsSQL),
		hash, periods.minuteKey, nowMS,
		hash, periods.dayKey, nowMS,
		hash, periods.monthKey, nowMS,
	); err != nil {
		return fmt.Errorf("ensure quota rows: %w", err)
	}
	minuteRow, dayRow, monthRow, err := s.loadQuotaRows(ctx, tx, hash, periods, true)
	if err != nil {
		return fmt.Errorf("load quota rows: %w", err)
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
		WHERE api_key_hash = ? AND period_type = 'minute' AND period_key = ?`)
	if _, err := tx.ExecContext(ctx, updateSQL, nowMS, hash, periods.minuteKey); err != nil {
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
	nowMS := now.UnixMilli()
	args := make([]any, 0, 27)
	for _, periodKey := range []string{periods.minuteKey, periods.dayKey, periods.monthKey} {
		args = append(args,
			hash, periodKey,
			total, usage.InputTokens, usage.OutputTokens,
			usage.CacheReadTokens, usage.CacheCreationTokens, usage.ReasoningTokens,
			nowMS,
		)
	}
	if _, err := s.db.ExecContext(ctx, s.q(addQuotaUsageRowsSQL), args...); err != nil {
		return fmt.Errorf("add quota usage: %w", err)
	}
	return nil
}

// QuotaStatus returns the current persisted counters for one API key.
func (s *sqlStore) QuotaStatus(ctx context.Context, apiKey string, now time.Time) (QuotaSnapshot, error) {
	hash := hashAPIKey(apiKey)
	periods := quotaPeriodsFor(now)
	minuteRow, dayRow, monthRow, err := s.loadQuotaRows(ctx, s.db, hash, periods, false)
	if err != nil {
		return QuotaSnapshot{}, fmt.Errorf("load quota rows: %w", err)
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
