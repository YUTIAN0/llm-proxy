package storage

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/llm-proxy/logger"
)

var auditColumns = []string{
	"request_id", "timestamp_ms", "timestamp_rfc3339", "endpoint", "method",
	"format", "upstream_format", "client_ip", "user_agent", "api_key_name",
	"channel_name", "model", "upstream_model", "in_tokens", "out_tokens",
	"total_tokens", "cache_read_tokens", "cache_creation_tokens", "cache_creation_5m_tokens",
	"cache_creation_1h_tokens", "reasoning_tokens", "input_audio_tokens", "input_image_tokens",
	"input_text_tokens", "output_audio_tokens", "output_text_tokens", "accepted_prediction_tokens",
	"rejected_prediction_tokens", "tool_use_prompt_tokens", "cache_tokens_by_modality",
	"thoughts_tokens_by_modality", "retry_count", "attempted_channels", "upstream_duration_ms",
	"queue_duration_ms", "upstream_error_type", "upstream_error_code", "duration_ms",
	"first_token_ms", "is_stream", "status_code", "error", "response_cache",
}

var (
	auditSelectColumns = strings.Join(auditColumns, ", ")
	auditInsertSQL     = "INSERT INTO request_audits (" + auditSelectColumns + ") VALUES (" +
		strings.TrimSuffix(strings.Repeat("?, ", len(auditColumns)), ", ") +
		") ON CONFLICT (request_id) DO NOTHING"
)

func auditTimestamp(entry logger.AuditEntry) (int64, string) {
	raw := entry.Timestamp
	t := time.Now()
	if raw != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			t = parsed
		}
	} else {
		raw = t.Format(time.RFC3339)
	}
	return t.UnixMilli(), raw
}

func encodeIntMap(m map[string]int) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(b)
}

func encodeStrings(v []string) string {
	if len(v) == 0 {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func auditArgs(e logger.AuditEntry) []any {
	tsMillis, tsRaw := auditTimestamp(e)
	stream := 0
	if e.IsStream {
		stream = 1
	}
	return []any{
		e.RequestID, tsMillis, tsRaw, e.Endpoint, e.Method,
		e.Format, e.UpstreamFormat, e.ClientIP, e.UserAgent, e.APIKeyName,
		e.ChannelName, e.Model, e.UpstreamModel, e.InTokens, e.OutTokens,
		e.TotalTokens, e.CacheReadTokens, e.CacheCreationTokens, e.CacheCreation5MTokens,
		e.CacheCreation1HTokens, e.ReasoningTokens, e.InputAudioTokens, e.InputImageTokens,
		e.InputTextTokens, e.OutputAudioTokens, e.OutputTextTokens, e.AcceptedPredictionTokens,
		e.RejectedPredictionTokens, e.ToolUsePromptTokens, encodeIntMap(e.CacheTokensByModality),
		encodeIntMap(e.ThoughtsTokensByModality), e.RetryCount, encodeStrings(e.AttemptedChannels),
		e.UpstreamDurationMS, e.QueueDurationMS, e.UpstreamErrorType, e.UpstreamErrorCode,
		e.Duration, e.FirstTokenMS, stream, e.StatusCode, e.Error, e.ResponseCache,
	}
}

// InsertAudits writes a batch of audit entries in a single transaction.
// Duplicate request_id rows are ignored so history imports are idempotent.
func (s *sqlStore) InsertAudits(ctx context.Context, entries []logger.AuditEntry) error {
	if len(entries) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin audit insert: %w", err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, s.q(auditInsertSQL))
	if err != nil {
		return fmt.Errorf("prepare audit insert: %w", err)
	}
	defer stmt.Close()
	for i := range entries {
		if entries[i].RequestID == "" {
			continue
		}
		if _, err := stmt.ExecContext(ctx, auditArgs(entries[i])...); err != nil {
			return fmt.Errorf("insert audit %q: %w", entries[i].RequestID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit audit insert: %w", err)
	}
	return nil
}

// ImportAuditFile streams a JSONL audit file into the store in batches.
// Blank and malformed lines are skipped, entries without a request_id are
// ignored, and duplicate request_id rows are left unchanged so repeated
// imports are idempotent. It returns the number of valid entries submitted.
func ImportAuditFile(ctx context.Context, store Store, path string, batchSize int) (int, error) {
	if store == nil {
		return 0, fmt.Errorf("storage store is nil")
	}
	if strings.TrimSpace(path) == "" {
		return 0, fmt.Errorf("audit file path is empty")
	}
	if batchSize <= 0 {
		batchSize = 500
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	batch := make([]logger.AuditEntry, 0, batchSize)
	imported := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := store.InsertAudits(ctx, batch); err != nil {
			return err
		}
		imported += len(batch)
		batch = batch[:0]
		return nil
	}
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry logger.AuditEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry.RequestID == "" {
			continue
		}
		batch = append(batch, entry)
		if len(batch) >= batchSize {
			if err := flush(); err != nil {
				return imported, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return imported, err
	}
	if err := flush(); err != nil {
		return imported, err
	}
	return imported, nil
}

func endpointCondition(endpoint string) (string, []any) {
	switch endpoint {
	case "/v1/responses/compact":
		return "(endpoint = ? OR endpoint LIKE ?)", []any{endpoint, "/v1/responses/compact%"}
	case "/v1/responses":
		return "(endpoint = ? OR (endpoint LIKE ? AND endpoint NOT LIKE ?))",
			[]any{endpoint, "/v1/responses%", "/v1/responses/compact%"}
	case "/v1/messages":
		return "(endpoint = ? OR endpoint LIKE ?)", []any{endpoint, "%/messages"}
	case "/v1beta/generateContent":
		return "(endpoint = ? OR endpoint LIKE ? OR endpoint LIKE ?)",
			[]any{endpoint, "%:generateContent%", "%:streamGenerateContent%"}
	case "/v1/chat/completions":
		return "(endpoint = ? OR endpoint LIKE ?)", []any{endpoint, "/v1/chat/completions%"}
	default:
		return "endpoint = ?", []any{endpoint}
	}
}

func (s *sqlStore) auditWhere(filter AuditFilter) (string, []any) {
	var conds []string
	var args []any
	if filter.Since != nil && !filter.Since.IsZero() {
		conds = append(conds, "timestamp_ms >= ?")
		args = append(args, filter.Since.UnixMilli())
	}
	if filter.MinStatus > 0 {
		conds = append(conds, "status_code >= ?")
		args = append(args, filter.MinStatus)
	}
	if filter.Channel != "" {
		conds = append(conds, "channel_name = ?")
		args = append(args, filter.Channel)
	}
	if filter.Model != "" {
		conds = append(conds, "model = ?")
		args = append(args, filter.Model)
	}
	if filter.APIKeyName != "" {
		conds = append(conds, "api_key_name = ?")
		args = append(args, filter.APIKeyName)
	}
	if filter.Format != "" {
		conds = append(conds, "(format = ? OR upstream_format = ?)")
		args = append(args, filter.Format, filter.Format)
	}
	if filter.Endpoint != "" {
		cond, eargs := endpointCondition(filter.Endpoint)
		conds = append(conds, cond)
		args = append(args, eargs...)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// QueryAudits returns matching audit rows plus the total count before paging.
func (s *sqlStore) QueryAudits(ctx context.Context, filter AuditFilter) ([]logger.AuditEntry, int, error) {
	where, whereArgs := s.auditWhere(filter)
	countSQL := s.q("SELECT COUNT(*) FROM request_audits" + where)
	var total int
	if err := s.db.QueryRowContext(ctx, countSQL, whereArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count audits: %w", err)
	}
	order := " ORDER BY timestamp_ms ASC, request_id ASC"
	if filter.OrderDesc {
		order = " ORDER BY timestamp_ms DESC, request_id DESC"
	}
	query := "SELECT " + auditSelectColumns + " FROM request_audits" + where + order
	args := append([]any(nil), whereArgs...)
	if filter.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, filter.Limit)
		if filter.Offset > 0 {
			query += " OFFSET ?"
			args = append(args, filter.Offset)
		}
	} else if filter.Offset > 0 {
		if s.isPG {
			query += " OFFSET ?"
		} else {
			query += " LIMIT -1 OFFSET ?"
		}
		args = append(args, filter.Offset)
	}
	rows, err := s.db.QueryContext(ctx, s.q(query), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("query audits: %w", err)
	}
	defer rows.Close()
	entries := make([]logger.AuditEntry, 0)
	for rows.Next() {
		entry, err := scanAudit(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan audit: %w", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate audits: %w", err)
	}
	return entries, total, nil
}

func scanAudit(rows interface{ Scan(dest ...any) error }) (logger.AuditEntry, error) {
	var (
		e                     logger.AuditEntry
		tsMillis              int64
		cacheModalityJSON     string
		thoughtsModalityJSON  string
		attemptedChannelsJSON string
		streamInt             int64
	)
	if err := rows.Scan(
		&e.RequestID, &tsMillis, &e.Timestamp, &e.Endpoint, &e.Method,
		&e.Format, &e.UpstreamFormat, &e.ClientIP, &e.UserAgent, &e.APIKeyName,
		&e.ChannelName, &e.Model, &e.UpstreamModel, &e.InTokens, &e.OutTokens,
		&e.TotalTokens, &e.CacheReadTokens, &e.CacheCreationTokens, &e.CacheCreation5MTokens,
		&e.CacheCreation1HTokens, &e.ReasoningTokens, &e.InputAudioTokens, &e.InputImageTokens,
		&e.InputTextTokens, &e.OutputAudioTokens, &e.OutputTextTokens, &e.AcceptedPredictionTokens,
		&e.RejectedPredictionTokens, &e.ToolUsePromptTokens, &cacheModalityJSON,
		&thoughtsModalityJSON, &e.RetryCount, &attemptedChannelsJSON, &e.UpstreamDurationMS,
		&e.QueueDurationMS, &e.UpstreamErrorType, &e.UpstreamErrorCode, &e.Duration,
		&e.FirstTokenMS, &streamInt, &e.StatusCode, &e.Error, &e.ResponseCache,
	); err != nil {
		return logger.AuditEntry{}, err
	}
	if e.Timestamp == "" && tsMillis != 0 {
		e.Timestamp = time.UnixMilli(tsMillis).UTC().Format(time.RFC3339)
	}
	if cacheModalityJSON != "" {
		_ = json.Unmarshal([]byte(cacheModalityJSON), &e.CacheTokensByModality)
	}
	if thoughtsModalityJSON != "" {
		_ = json.Unmarshal([]byte(thoughtsModalityJSON), &e.ThoughtsTokensByModality)
	}
	if attemptedChannelsJSON != "" {
		_ = json.Unmarshal([]byte(attemptedChannelsJSON), &e.AttemptedChannels)
	}
	e.IsStream = streamInt != 0
	return e, nil
}

// Prune removes expired audit rows and stale quota counter rows.
func (s *sqlStore) Prune(ctx context.Context, now time.Time, retentionDays int) error {
	if retentionDays > 0 {
		cutoff := now.AddDate(0, 0, -retentionDays).UnixMilli()
		if _, err := s.db.ExecContext(ctx, s.q("DELETE FROM request_audits WHERE timestamp_ms < ?"), cutoff); err != nil {
			return fmt.Errorf("prune audits: %w", err)
		}
	}
	minuteCut := now.Add(-24 * time.Hour).UnixMilli()
	dayCut := now.AddDate(0, 0, -62).UnixMilli()
	monthCut := now.AddDate(-1, 0, 0).UnixMilli()
	query := `DELETE FROM api_key_quota_usage WHERE
		(period_type = ? AND updated_at_ms < ?) OR
		(period_type = ? AND updated_at_ms < ?) OR
		(period_type = ? AND updated_at_ms < ?)`
	if _, err := s.db.ExecContext(ctx, s.q(query),
		"minute", minuteCut, "day", dayCut, "month", monthCut); err != nil {
		return fmt.Errorf("prune quotas: %w", err)
	}
	return nil
}
