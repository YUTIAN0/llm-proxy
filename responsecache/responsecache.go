// Package responsecache implements exact-match caching for non-streaming
// proxy responses with bounded in-memory or SQL-backed storage.
package responsecache

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultMaxTotalBytes is the default total cached response body budget.
const DefaultMaxTotalBytes = 64 << 20

// Entry is one cached response payload plus the metadata needed to replay it.
type Entry struct {
	StatusCode     int
	ContentType    string
	Body           []byte
	ChannelName    string
	UpstreamFormat string
	OriginModel    string
	UpstreamModel  string
	CreatedAt      time.Time
	ExpiresAt      time.Time
}

// Stats is the runtime cache snapshot exposed by the admin API.
type Stats struct {
	Enabled       bool    `json:"enabled"`
	Backend       string  `json:"backend"`
	TTL           string  `json:"ttl"`
	TTLSeconds    float64 `json:"ttl_seconds"`
	MaxEntries    int     `json:"max_entries"`
	MaxEntryBytes int     `json:"max_entry_bytes"`
	MaxTotalBytes int     `json:"max_total_bytes"`
	Entries       int     `json:"entries"`
	TotalBytes    int64   `json:"total_bytes"`
	Hits          int64   `json:"hits"`
	Misses        int64   `json:"misses"`
	Stores        int64   `json:"stores"`
	Skipped       int64   `json:"skipped"`
	Errors        int64   `json:"errors"`
	HitRate       float64 `json:"hit_rate"`
}

// Options configures a Cache instance.
type Options struct {
	Backend       string
	DSN           string
	TTL           time.Duration
	MaxEntries    int
	MaxEntryBytes int
	MaxTotalBytes int
}

type store interface {
	Get(ctx context.Context, key string, now time.Time) (*Entry, bool, error)
	Put(ctx context.Context, key string, entry Entry, maxEntries, maxTotalBytes int) error
	DeleteExpired(ctx context.Context, now time.Time) (int64, error)
	Count(ctx context.Context, now time.Time) (int, int64, error)
	Close() error
}

// Cache wraps a storage backend with TTL, size limits and hit/miss counters.
type Cache struct {
	store         store
	backend       string
	ttl           time.Duration
	maxEntries    int
	maxEntryBytes int
	maxTotalBytes int

	hits    atomic.Int64
	misses  atomic.Int64
	stores  atomic.Int64
	skipped atomic.Int64
	errors  atomic.Int64

	closeOnce sync.Once
	closeErr  error
}

// New opens or initializes the configured backend.
func New(opts Options) (*Cache, error) {
	backend := strings.ToLower(strings.TrimSpace(opts.Backend))
	if backend == "" {
		backend = "memory"
	}
	if opts.TTL <= 0 {
		return nil, fmt.Errorf("response cache ttl must be positive")
	}
	if opts.MaxEntries <= 0 {
		return nil, fmt.Errorf("response cache max_entries must be positive")
	}
	if opts.MaxEntryBytes <= 0 {
		return nil, fmt.Errorf("response cache max_entry_bytes must be positive")
	}
	if opts.MaxTotalBytes < 0 {
		return nil, fmt.Errorf("response cache max_total_bytes must not be negative")
	}
	if opts.MaxTotalBytes == 0 {
		opts.MaxTotalBytes = DefaultMaxTotalBytes
	}
	var st store
	var err error
	switch backend {
	case "memory":
		st = newMemoryStore()
	case "sqlite", "postgres":
		st, err = openSQLStore(backend, opts.DSN)
	default:
		return nil, fmt.Errorf("unsupported response cache backend %q", opts.Backend)
	}
	if err != nil {
		return nil, err
	}
	return &Cache{
		store:         st,
		backend:       backend,
		ttl:           opts.TTL,
		maxEntries:    opts.MaxEntries,
		maxEntryBytes: opts.MaxEntryBytes,
		maxTotalBytes: opts.MaxTotalBytes,
	}, nil
}

// Backend returns the configured backend name.
func (c *Cache) Backend() string {
	if c == nil {
		return ""
	}
	return c.backend
}

// TTL returns the configured entry lifetime.
func (c *Cache) TTL() time.Duration {
	if c == nil {
		return 0
	}
	return c.ttl
}

// MaxEntryBytes returns the maximum cacheable response body size.
func (c *Cache) MaxEntryBytes() int {
	if c == nil {
		return 0
	}
	return c.maxEntryBytes
}

// MaxTotalBytes returns the total cached response body budget.
func (c *Cache) MaxTotalBytes() int {
	if c == nil {
		return 0
	}
	return c.maxTotalBytes
}

// Lookup returns a cached entry if present and unexpired.
func (c *Cache) Lookup(ctx context.Context, key string) (*Entry, bool, error) {
	if c == nil || key == "" {
		return nil, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	entry, ok, err := c.store.Get(ctx, key, time.Now())
	if err != nil {
		c.errors.Add(1)
		return nil, false, err
	}
	if !ok {
		c.misses.Add(1)
		return nil, false, nil
	}
	c.hits.Add(1)
	return entry, true, nil
}

// Put stores a response body under key for the configured TTL. Entries larger
// than MaxEntryBytes or MaxTotalBytes are skipped, and older entries are
// evicted until the total cached body size fits within MaxTotalBytes.
func (c *Cache) Put(ctx context.Context, key string, entry Entry) error {
	if c == nil || key == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(entry.Body) == 0 || len(entry.Body) > c.maxEntryBytes || len(entry.Body) > c.maxTotalBytes {
		c.skipped.Add(1)
		return nil
	}
	now := time.Now()
	entry.CreatedAt = now
	entry.ExpiresAt = now.Add(c.ttl)
	entry.Body = append([]byte(nil), entry.Body...)
	if err := c.store.Put(ctx, key, entry, c.maxEntries, c.maxTotalBytes); err != nil {
		c.errors.Add(1)
		return err
	}
	c.stores.Add(1)
	return nil
}

// DeleteExpired removes expired entries from persistent backends.
func (c *Cache) DeleteExpired(ctx context.Context, now time.Time) (int64, error) {
	if c == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if now.IsZero() {
		now = time.Now()
	}
	return c.store.DeleteExpired(ctx, now)
}

// Stats returns a snapshot of counters and current entry count.
func (c *Cache) Stats(ctx context.Context) Stats {
	if c == nil {
		return Stats{Enabled: false}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	hits := c.hits.Load()
	misses := c.misses.Load()
	hitRate := 0.0
	if total := hits + misses; total > 0 {
		hitRate = float64(hits) / float64(total)
	}
	entries, totalBytes, err := c.store.Count(ctx, time.Now())
	if err != nil {
		c.errors.Add(1)
		entries = 0
		totalBytes = 0
	}
	return Stats{
		Enabled:       true,
		Backend:       c.backend,
		TTL:           c.ttl.String(),
		TTLSeconds:    c.ttl.Seconds(),
		MaxEntries:    c.maxEntries,
		MaxEntryBytes: c.maxEntryBytes,
		MaxTotalBytes: c.maxTotalBytes,
		Entries:       entries,
		TotalBytes:    totalBytes,
		Hits:          hits,
		Misses:        misses,
		Stores:        c.stores.Load(),
		Skipped:       c.skipped.Load(),
		Errors:        c.errors.Load(),
		HitRate:       hitRate,
	}
}

// Close releases backend resources. It is safe to call multiple times.
func (c *Cache) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.closeErr = c.store.Close()
	})
	return c.closeErr
}
