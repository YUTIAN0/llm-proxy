package responsecache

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
	_ "modernc.org/sqlite"
)

type sqlStore struct {
	db   *sql.DB
	isPG bool
}

func openSQLStore(backend, dsn string) (*sqlStore, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, fmt.Errorf("response cache dsn is empty")
	}
	switch backend {
	case "sqlite":
		if err := ensureSQLiteDir(dsn); err != nil {
			return nil, err
		}
		db, err := sql.Open("sqlite", sqliteDSN(dsn))
		if err != nil {
			return nil, fmt.Errorf("open response cache sqlite: %w", err)
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		if err := pingDB(db); err != nil {
			_ = db.Close()
			return nil, err
		}
		s := &sqlStore{db: db}
		if err := s.ensureSchema(); err != nil {
			_ = db.Close()
			return nil, err
		}
		return s, nil
	case "postgres":
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			return nil, fmt.Errorf("open response cache postgres: %w", err)
		}
		db.SetMaxOpenConns(10)
		db.SetMaxIdleConns(5)
		db.SetConnMaxLifetime(time.Hour)
		if err := pingDB(db); err != nil {
			_ = db.Close()
			return nil, err
		}
		s := &sqlStore{db: db, isPG: true}
		if err := s.ensureSchema(); err != nil {
			_ = db.Close()
			return nil, err
		}
		return s, nil
	default:
		return nil, fmt.Errorf("unsupported response cache backend %q", backend)
	}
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
		return fmt.Errorf("create response cache sqlite directory %q: %w", dir, err)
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
		"&_txlock=immediate"
}

func pingDB(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping response cache storage: %w", err)
	}
	return nil
}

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

func (s *sqlStore) ensureSchema() error {
	bodyType := "BLOB"
	if s.isPG {
		bodyType = "BYTEA"
	}
	ddl := `CREATE TABLE IF NOT EXISTS response_cache (
		cache_key TEXT PRIMARY KEY,
		status_code INTEGER NOT NULL DEFAULT 0,
		content_type TEXT NOT NULL DEFAULT '',
		body ` + bodyType + ` NOT NULL,
		channel_name TEXT NOT NULL DEFAULT '',
		upstream_format TEXT NOT NULL DEFAULT '',
		origin_model TEXT NOT NULL DEFAULT '',
		upstream_model TEXT NOT NULL DEFAULT '',
		created_at_ms BIGINT NOT NULL,
		expires_at_ms BIGINT NOT NULL
	)`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create response_cache table: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_response_cache_expires ON response_cache (expires_at_ms)`); err != nil {
		return fmt.Errorf("create response_cache expires index: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_response_cache_created ON response_cache (created_at_ms)`); err != nil {
		return fmt.Errorf("create response_cache created index: %w", err)
	}
	return nil
}

func (s *sqlStore) Get(ctx context.Context, key string, now time.Time) (*Entry, bool, error) {
	query := `SELECT status_code, content_type, body, channel_name, upstream_format,
		origin_model, upstream_model, created_at_ms, expires_at_ms
		FROM response_cache WHERE cache_key = ? AND expires_at_ms > ?`
	var e Entry
	var createdMS, expiresMS int64
	err := s.db.QueryRowContext(ctx, s.q(query), key, now.UnixMilli()).Scan(
		&e.StatusCode, &e.ContentType, &e.Body, &e.ChannelName, &e.UpstreamFormat,
		&e.OriginModel, &e.UpstreamModel, &createdMS, &expiresMS,
	)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	e.CreatedAt = time.UnixMilli(createdMS)
	e.ExpiresAt = time.UnixMilli(expiresMS)
	return &e, true, nil
}

const upsertResponseCacheSQL = `INSERT INTO response_cache
	(cache_key, status_code, content_type, body, channel_name, upstream_format,
	 origin_model, upstream_model, created_at_ms, expires_at_ms)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (cache_key) DO UPDATE SET
		status_code = excluded.status_code,
		content_type = excluded.content_type,
		body = excluded.body,
		channel_name = excluded.channel_name,
		upstream_format = excluded.upstream_format,
		origin_model = excluded.origin_model,
		upstream_model = excluded.upstream_model,
		created_at_ms = excluded.created_at_ms,
		expires_at_ms = excluded.expires_at_ms`

func (s *sqlStore) Put(ctx context.Context, key string, entry Entry, maxEntries, maxTotalBytes int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, s.q(upsertResponseCacheSQL),
		key, entry.StatusCode, entry.ContentType, entry.Body, entry.ChannelName,
		entry.UpstreamFormat, entry.OriginModel, entry.UpstreamModel,
		entry.CreatedAt.UnixMilli(), entry.ExpiresAt.UnixMilli(),
	); err != nil {
		return err
	}
	nowMS := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM response_cache WHERE expires_at_ms <= ?`), nowMS); err != nil {
		return err
	}
	if maxEntries > 0 {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM response_cache`).Scan(&count); err != nil {
			return err
		}
		if excess := count - maxEntries; excess > 0 {
			rows, err := tx.QueryContext(ctx, s.q(
				`SELECT cache_key FROM response_cache ORDER BY created_at_ms ASC, cache_key ASC LIMIT ?`), excess)
			if err != nil {
				return err
			}
			var keys []string
			for rows.Next() {
				var k string
				if err := rows.Scan(&k); err != nil {
					rows.Close()
					return err
				}
				keys = append(keys, k)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			for _, k := range keys {
				if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM response_cache WHERE cache_key = ?`), k); err != nil {
					return err
				}
			}
		}
	}
	if maxTotalBytes > 0 {
		var totalBytes int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(LENGTH(body)), 0) FROM response_cache`).Scan(&totalBytes); err != nil {
			return err
		}
		if totalBytes > int64(maxTotalBytes) {
			type keySize struct {
				key  string
				size int64
			}
			rows, err := tx.QueryContext(ctx,
				`SELECT cache_key, LENGTH(body) FROM response_cache ORDER BY created_at_ms ASC, cache_key ASC`)
			if err != nil {
				return err
			}
			var candidates []keySize
			for rows.Next() {
				var candidate keySize
				if err := rows.Scan(&candidate.key, &candidate.size); err != nil {
					rows.Close()
					return err
				}
				candidates = append(candidates, candidate)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			for _, candidate := range candidates {
				if totalBytes <= int64(maxTotalBytes) {
					break
				}
				if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM response_cache WHERE cache_key = ?`), candidate.key); err != nil {
					return err
				}
				totalBytes -= candidate.size
			}
		}
	}
	return tx.Commit()
}

func (s *sqlStore) DeleteExpired(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, s.q(`DELETE FROM response_cache WHERE expires_at_ms <= ?`), now.UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *sqlStore) Count(ctx context.Context, now time.Time) (int, int64, error) {
	var count int
	var totalBytes int64
	if err := s.db.QueryRowContext(ctx,
		s.q(`SELECT COUNT(*), COALESCE(SUM(LENGTH(body)), 0) FROM response_cache WHERE expires_at_ms > ?`),
		now.UnixMilli()).Scan(&count, &totalBytes); err != nil {
		return 0, 0, err
	}
	return count, totalBytes, nil
}

func (s *sqlStore) Close() error {
	return s.db.Close()
}
