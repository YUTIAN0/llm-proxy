package responsecache

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestCache(t *testing.T, opts Options) *Cache {
	t.Helper()
	c, err := New(opts)
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestCacheValidation(t *testing.T) {
	if _, err := New(Options{TTL: time.Minute}); err == nil {
		t.Fatal("expected error for missing max entries/bytes")
	}
	if _, err := New(Options{TTL: 0, MaxEntries: 1, MaxEntryBytes: 1}); err == nil {
		t.Fatal("expected error for non-positive ttl")
	}
	if _, err := New(Options{TTL: time.Minute, MaxEntries: 1, MaxEntryBytes: 1, Backend: "redis"}); err == nil {
		t.Fatal("expected error for unsupported backend")
	}
	if _, err := New(Options{TTL: time.Minute, MaxEntries: 1, MaxEntryBytes: 1, Backend: "sqlite"}); err == nil {
		t.Fatal("expected error for empty sqlite dsn")
	}
}

func TestMemoryCacheLifecycleAndStats(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t, Options{
		Backend:       "memory",
		TTL:           time.Minute,
		MaxEntries:    2,
		MaxEntryBytes: 8,
	})
	if c.Backend() != "memory" || c.TTL() != time.Minute || c.MaxEntryBytes() != 8 {
		t.Fatalf("unexpected cache metadata: %q %v %d", c.Backend(), c.TTL(), c.MaxEntryBytes())
	}

	if _, ok, err := c.Lookup(ctx, "missing"); err != nil || ok {
		t.Fatalf("missing lookup: ok=%v err=%v", ok, err)
	}
	if err := c.Put(ctx, "k1", Entry{StatusCode: 200, ContentType: "application/json", Body: []byte("12345678"), ChannelName: "ch"}); err != nil {
		t.Fatalf("put k1: %v", err)
	}
	if err := c.Put(ctx, "k2", Entry{StatusCode: 201, ContentType: "application/json", Body: []byte("abcdefgh")}); err != nil {
		t.Fatalf("put k2: %v", err)
	}
	// Oversized entries are skipped rather than stored.
	if err := c.Put(ctx, "big", Entry{StatusCode: 200, Body: []byte("123456789")}); err != nil {
		t.Fatalf("put oversized: %v", err)
	}
	if err := c.Put(ctx, "empty", Entry{StatusCode: 200, Body: nil}); err != nil {
		t.Fatalf("put empty: %v", err)
	}
	// Third small entry evicts the oldest entry.
	if err := c.Put(ctx, "k3", Entry{StatusCode: 200, Body: []byte("abcdefgh")}); err != nil {
		t.Fatalf("put k3: %v", err)
	}

	entry, ok, err := c.Lookup(ctx, "k2")
	if err != nil || !ok {
		t.Fatalf("expected k2 present: ok=%v err=%v", ok, err)
	}
	if entry.StatusCode != 201 || entry.ContentType != "application/json" || string(entry.Body) != "abcdefgh" {
		t.Fatalf("unexpected k2 entry: %+v", entry)
	}
	if entry.CreatedAt.IsZero() || !entry.ExpiresAt.After(entry.CreatedAt) {
		t.Fatalf("unexpected entry timestamps: %+v", entry)
	}
	if _, ok, _ := c.Lookup(ctx, "k1"); ok {
		t.Fatal("expected oldest entry k1 to be evicted")
	}

	// Mutating the returned body must not corrupt the cached copy.
	entry.Body[0] = 'X'
	again, ok, _ := c.Lookup(ctx, "k2")
	if !ok || string(again.Body) != "abcdefgh" {
		t.Fatalf("cached body mutated or missing: ok=%v body=%q", ok, again)
	}

	stats := c.Stats(ctx)
	if !stats.Enabled || stats.Backend != "memory" || stats.Entries != 2 || stats.Hits != 2 || stats.Misses != 2 || stats.Stores != 3 || stats.Skipped != 2 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if stats.HitRate <= 0 || stats.HitRate >= 1 {
		t.Fatalf("unexpected hit rate: %v", stats.HitRate)
	}
}

func TestMemoryCacheTTLExpiry(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t, Options{TTL: 20 * time.Millisecond, MaxEntries: 10, MaxEntryBytes: 1024})
	if err := c.Put(ctx, "k", Entry{StatusCode: 200, Body: []byte("body")}); err != nil {
		t.Fatalf("put: %v", err)
	}
	time.Sleep(35 * time.Millisecond)
	if _, ok, err := c.Lookup(ctx, "k"); err != nil || ok {
		t.Fatalf("expected expired entry to miss: ok=%v err=%v", ok, err)
	}
	if stats := c.Stats(ctx); stats.Entries != 0 {
		t.Fatalf("expected expired entry removed, entries=%d", stats.Entries)
	}
}

func TestSQLiteCachePersistenceAndLimits(t *testing.T) {
	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "nested", "cache.db")
	c := newTestCache(t, Options{
		Backend:       "sqlite",
		DSN:           dsn,
		TTL:           time.Minute,
		MaxEntries:    2,
		MaxEntryBytes: 4,
	})
	if err := c.Put(ctx, "k1", Entry{StatusCode: 200, ContentType: "application/json", Body: []byte("body"), ChannelName: "c1", UpstreamFormat: "claude"}); err != nil {
		t.Fatalf("put k1: %v", err)
	}
	if err := c.Put(ctx, "k2", Entry{StatusCode: 200, Body: []byte("body")}); err != nil {
		t.Fatalf("put k2: %v", err)
	}
	if err := c.Put(ctx, "big", Entry{StatusCode: 200, Body: []byte("12345")}); err != nil {
		t.Fatalf("put big: %v", err)
	}
	if err := c.Put(ctx, "k3", Entry{StatusCode: 201, Body: []byte("kkkk")}); err != nil {
		t.Fatalf("put k3: %v", err)
	}
	if err := c.Put(ctx, "k2", Entry{StatusCode: 202, Body: []byte("upd!")}); err != nil {
		t.Fatalf("update k2: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened := newTestCache(t, Options{
		Backend:       "sqlite",
		DSN:           dsn,
		TTL:           time.Minute,
		MaxEntries:    2,
		MaxEntryBytes: 4,
	})
	entry, ok, err := reopened.Lookup(ctx, "k2")
	if err != nil || !ok {
		t.Fatalf("expected k2 after reopen: ok=%v err=%v", ok, err)
	}
	if entry.StatusCode != 202 || string(entry.Body) != "upd!" {
		t.Fatalf("unexpected persisted k2: %+v", entry)
	}
	if _, ok, _ := reopened.Lookup(ctx, "k1"); ok {
		t.Fatal("expected k1 evicted by max entries")
	}
	if _, ok, _ := reopened.Lookup(ctx, "k3"); !ok {
		t.Fatal("expected k3 retained")
	}
	if _, ok, _ := reopened.Lookup(ctx, "big"); ok {
		t.Fatal("expected oversized entry not stored")
	}
	stats := reopened.Stats(ctx)
	if stats.Entries != 2 {
		t.Fatalf("unexpected sqlite stats: %+v", stats)
	}
}

func TestSQLiteCacheTTLAndDeleteExpired(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t, Options{
		Backend:       "sqlite",
		DSN:           filepath.Join(t.TempDir(), "cache.db"),
		TTL:           20 * time.Millisecond,
		MaxEntries:    10,
		MaxEntryBytes: 1024,
	})
	if err := c.Put(ctx, "k", Entry{StatusCode: 200, Body: []byte("body")}); err != nil {
		t.Fatalf("put: %v", err)
	}
	time.Sleep(35 * time.Millisecond)
	if _, ok, err := c.Lookup(ctx, "k"); err != nil || ok {
		t.Fatalf("expected expired sqlite entry to miss: ok=%v err=%v", ok, err)
	}
	removed, err := c.DeleteExpired(ctx, time.Now().Add(time.Hour))
	if err != nil || removed != 1 {
		t.Fatalf("delete expired: removed=%d err=%v", removed, err)
	}
	if err := c.Put(ctx, "exp", Entry{StatusCode: 200, Body: []byte("body")}); err != nil {
		t.Fatalf("put exp: %v", err)
	}
	removed, err = c.DeleteExpired(ctx, time.Now().Add(time.Hour))
	if err != nil || removed != 1 {
		t.Fatalf("delete expired future: removed=%d err=%v", removed, err)
	}
}

func TestPostgresCache(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := newTestCache(t, Options{
		Backend:       "postgres",
		DSN:           dsn,
		TTL:           time.Minute,
		MaxEntries:    2,
		MaxEntryBytes: 64,
	})
	prefix := fmt.Sprintf("rc-pg-%d", time.Now().UnixNano())
	defer func() {
		if ss, ok := c.store.(*sqlStore); ok {
			_, _ = ss.db.ExecContext(context.Background(), ss.q("DELETE FROM response_cache WHERE cache_key LIKE ?"), prefix+"%")
		}
	}()
	for _, k := range []string{"a", "b", "c"} {
		if err := c.Put(ctx, prefix+k, Entry{StatusCode: 200, ContentType: "application/json", Body: []byte("body-" + k)}); err != nil {
			t.Fatalf("postgres put %s: %v", k, err)
		}
	}
	entry, ok, err := c.Lookup(ctx, prefix+"c")
	if err != nil || !ok || string(entry.Body) != "body-c" {
		t.Fatalf("postgres lookup c: ok=%v err=%v entry=%+v", ok, err, entry)
	}
	if _, ok, _ := c.Lookup(ctx, prefix+"a"); ok {
		t.Fatal("expected oldest postgres entry evicted")
	}
	if stats := c.Stats(ctx); stats.Entries != 2 {
		t.Fatalf("postgres stats entries=%d", stats.Entries)
	}
	if _, err := c.DeleteExpired(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("postgres delete expired: %v", err)
	}
}
