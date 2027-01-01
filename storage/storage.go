package storage

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/llm-proxy/logger"
	_ "modernc.org/sqlite"
)

// Options selects and configures a storage backend.
type Options struct {
	Driver string
	DSN    string
}

// AuditFilter selects audit rows for querying. Zero values mean no restriction.
type AuditFilter struct {
	Since      *time.Time
	MinStatus  int
	Channel    string
	Model      string
	APIKeyName string
	Endpoint   string
	Format     string
	Limit      int
	Offset     int
	OrderDesc  bool
}

// AuditWriterOptions controls asynchronous audit batching.
type AuditWriterOptions struct {
	BatchSize     int
	FlushInterval time.Duration
	QueueSize     int
}

// QuotaLimits mirrors the configurable API key limits.
type QuotaLimits struct {
	Name              string
	RPM               int
	TPM               int
	DailyTokenQuota   int
	MonthlyTokenQuota int
}

// QuotaUsage carries token usage increments for persistent quota counters.
type QuotaUsage struct {
	InputTokens         int
	OutputTokens        int
	CacheReadTokens     int
	CacheCreationTokens int
	ReasoningTokens     int
}

// QuotaBreakdown carries per-window token breakdown counters.
type QuotaBreakdown struct {
	InputTokens         int64
	OutputTokens        int64
	CacheReadTokens     int64
	CacheCreationTokens int64
	ReasoningTokens     int64
}

// QuotaSnapshot is the persisted rolling quota state for one API key.
type QuotaSnapshot struct {
	MinuteRequests  int64
	MinuteTokens    int64
	DayTokens       int64
	MonthTokens     int64
	MinuteBreakdown QuotaBreakdown
	DayBreakdown    QuotaBreakdown
	MonthBreakdown  QuotaBreakdown
}

// QuotaLimitError is returned when a configured quota would be exceeded.
type QuotaLimitError struct {
	Scope      string
	Message    string
	RetryAfter time.Duration
}

func (e *QuotaLimitError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// QuotaStore is the persistent quota sub-interface.
type QuotaStore interface {
	ReserveQuota(ctx context.Context, apiKey string, limits QuotaLimits, now time.Time) error
	AddQuotaUsage(ctx context.Context, apiKey string, usage QuotaUsage, now time.Time) error
	QuotaStatus(ctx context.Context, apiKey string, now time.Time) (QuotaSnapshot, error)
}

// Store is the persistence backend used by the proxy.
type Store interface {
	QuotaStore
	Close() error
	Migrate(ctx context.Context) error
	InsertAudits(ctx context.Context, entries []logger.AuditEntry) error
	QueryAudits(ctx context.Context, filter AuditFilter) ([]logger.AuditEntry, int, error)
	StatsSnapshot(ctx context.Context, uptimeSeconds int64) (map[string]any, error)
	Prune(ctx context.Context, now time.Time, retentionDays int) error
}

type sqlStore struct {
	db     *sql.DB
	driver string
	isPG   bool
}

// Open connects to the configured SQLite or PostgreSQL backend and verifies
// connectivity with a short ping.
func Open(opts Options) (Store, error) {
	driver := strings.ToLower(strings.TrimSpace(opts.Driver))
	dsn := strings.TrimSpace(opts.DSN)
	if driver == "" {
		return nil, fmt.Errorf("storage driver is empty")
	}
	if dsn == "" {
		return nil, fmt.Errorf("storage dsn is empty")
	}
	switch driver {
	case "sqlite":
		if err := ensureSQLiteDir(dsn); err != nil {
			return nil, err
		}
		db, err := sql.Open("sqlite", sqliteDSN(dsn))
		if err != nil {
			return nil, fmt.Errorf("open sqlite: %w", err)
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		if err := pingDB(db); err != nil {
			_ = db.Close()
			return nil, err
		}
		return &sqlStore{db: db, driver: driver}, nil
	case "postgres":
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			return nil, fmt.Errorf("open postgres: %w", err)
		}
		db.SetMaxOpenConns(10)
		db.SetMaxIdleConns(5)
		db.SetConnMaxLifetime(time.Hour)
		if err := pingDB(db); err != nil {
			_ = db.Close()
			return nil, err
		}
		return &sqlStore{db: db, driver: driver, isPG: true}, nil
	default:
		return nil, fmt.Errorf("unsupported storage driver %q", opts.Driver)
	}
}

func pingDB(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping storage: %w", err)
	}
	return nil
}

func ensureSQLiteDir(dsn string) error {
	path := strings.TrimSpace(dsn)
	if strings.HasPrefix(path, "file:") {
		path = strings.TrimPrefix(path, "file:")
		if strings.HasPrefix(path, "//") {
			return nil
		}
	}
	if idx := strings.IndexAny(path, "?#"); idx >= 0 {
		path = path[:idx]
	}
	if path == "" || strings.HasPrefix(path, ":memory:") {
		return nil
	}
	dir := filepath.Dir(path)
	if dir == "." || dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create sqlite directory %q: %w", dir, err)
	}
	return nil
}

func sqliteDSN(dsn string) string {
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	return dsn + separator +
		"_pragma=busy_timeout(5000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=foreign_keys(ON)" +
		"&_txlock=immediate"
}

func (s *sqlStore) Close() error {
	return s.db.Close()
}

// q rebinds '?' placeholders for PostgreSQL when needed.
func (s *sqlStore) q(query string) string {
	if !s.isPG {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 8)
	n := 1
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			n++
			continue
		}
		b.WriteByte(query[i])
	}
	return b.String()
}

const migrationLockKey int64 = 0x6c6c6d70726f7879 // "llmproxy"

const schemaMigrationsDDL = `CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	applied_at_ms BIGINT NOT NULL
)`

var migrations = []struct {
	version    int
	statements []string
}{
	{
		version: 1,
		statements: []string{
			`CREATE TABLE IF NOT EXISTS request_audits (
				request_id TEXT PRIMARY KEY,
				timestamp_ms BIGINT NOT NULL,
				timestamp_rfc3339 TEXT NOT NULL DEFAULT '',
				endpoint TEXT NOT NULL DEFAULT '',
				method TEXT NOT NULL DEFAULT '',
				format TEXT NOT NULL DEFAULT '',
				upstream_format TEXT NOT NULL DEFAULT '',
				client_ip TEXT NOT NULL DEFAULT '',
				user_agent TEXT NOT NULL DEFAULT '',
				api_key_name TEXT NOT NULL DEFAULT '',
				channel_name TEXT NOT NULL DEFAULT '',
				model TEXT NOT NULL DEFAULT '',
				upstream_model TEXT NOT NULL DEFAULT '',
				in_tokens BIGINT NOT NULL DEFAULT 0,
				out_tokens BIGINT NOT NULL DEFAULT 0,
				total_tokens BIGINT NOT NULL DEFAULT 0,
				cache_read_tokens BIGINT NOT NULL DEFAULT 0,
				cache_creation_tokens BIGINT NOT NULL DEFAULT 0,
				cache_creation_5m_tokens BIGINT NOT NULL DEFAULT 0,
				cache_creation_1h_tokens BIGINT NOT NULL DEFAULT 0,
				reasoning_tokens BIGINT NOT NULL DEFAULT 0,
				input_audio_tokens BIGINT NOT NULL DEFAULT 0,
				input_image_tokens BIGINT NOT NULL DEFAULT 0,
				input_text_tokens BIGINT NOT NULL DEFAULT 0,
				output_audio_tokens BIGINT NOT NULL DEFAULT 0,
				output_text_tokens BIGINT NOT NULL DEFAULT 0,
				accepted_prediction_tokens BIGINT NOT NULL DEFAULT 0,
				rejected_prediction_tokens BIGINT NOT NULL DEFAULT 0,
				tool_use_prompt_tokens BIGINT NOT NULL DEFAULT 0,
				cache_tokens_by_modality TEXT NOT NULL DEFAULT '',
				thoughts_tokens_by_modality TEXT NOT NULL DEFAULT '',
				retry_count INTEGER NOT NULL DEFAULT 0,
				attempted_channels TEXT NOT NULL DEFAULT '',
				upstream_duration_ms BIGINT NOT NULL DEFAULT 0,
				queue_duration_ms BIGINT NOT NULL DEFAULT 0,
				upstream_error_type TEXT NOT NULL DEFAULT '',
				upstream_error_code TEXT NOT NULL DEFAULT '',
				duration_ms BIGINT NOT NULL DEFAULT 0,
				first_token_ms BIGINT NOT NULL DEFAULT 0,
				is_stream INTEGER NOT NULL DEFAULT 0,
				status_code INTEGER NOT NULL DEFAULT 0,
				error TEXT NOT NULL DEFAULT ''
			)`,
			`CREATE INDEX IF NOT EXISTS idx_request_audits_ts ON request_audits (timestamp_ms)`,
			`CREATE INDEX IF NOT EXISTS idx_request_audits_api_key ON request_audits (api_key_name, timestamp_ms)`,
			`CREATE INDEX IF NOT EXISTS idx_request_audits_channel ON request_audits (channel_name, timestamp_ms)`,
			`CREATE INDEX IF NOT EXISTS idx_request_audits_model ON request_audits (model, timestamp_ms)`,
			`CREATE INDEX IF NOT EXISTS idx_request_audits_status ON request_audits (status_code, timestamp_ms)`,
			`CREATE TABLE IF NOT EXISTS api_key_quota_usage (
				api_key_hash TEXT NOT NULL,
				period_type TEXT NOT NULL,
				period_key TEXT NOT NULL,
				requests BIGINT NOT NULL DEFAULT 0,
				tokens BIGINT NOT NULL DEFAULT 0,
				input_tokens BIGINT NOT NULL DEFAULT 0,
				output_tokens BIGINT NOT NULL DEFAULT 0,
				cache_read_tokens BIGINT NOT NULL DEFAULT 0,
				cache_creation_tokens BIGINT NOT NULL DEFAULT 0,
				reasoning_tokens BIGINT NOT NULL DEFAULT 0,
				updated_at_ms BIGINT NOT NULL DEFAULT 0,
				PRIMARY KEY (api_key_hash, period_type, period_key)
			)`,
		},
	},
	{
		version: 2,
		statements: []string{
			`ALTER TABLE request_audits ADD COLUMN response_cache TEXT NOT NULL DEFAULT ''`,
		},
	},
}

// Migrate applies embedded schema migrations in a transaction. PostgreSQL
// acquires an advisory lock so concurrent instances migrate safely.
func (s *sqlStore) Migrate(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("storage migration connection: %w", err)
	}
	defer conn.Close()
	if s.isPG {
		if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", migrationLockKey); err != nil {
			return fmt.Errorf("acquire migration lock: %w", err)
		}
		defer func() {
			_, _ = conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", migrationLockKey)
		}()
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, schemaMigrationsDDL); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	var current int
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		for _, stmt := range m.statements {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migration %d: %w", m.version, err)
			}
		}
		if _, err := tx.ExecContext(ctx, s.q("INSERT INTO schema_migrations (version, applied_at_ms) VALUES (?, ?)"),
			m.version, time.Now().UnixMilli()); err != nil {
			return fmt.Errorf("record migration %d: %w", m.version, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	return nil
}
