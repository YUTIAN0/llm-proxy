package responsecache

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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
	if _, err := New(Options{TTL: time.Minute, MaxEntries: 1, MaxEntryBytes: 1, MaxTotalBytes: -1}); err == nil {
		t.Fatal("expected error for negative max_total_bytes")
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
	if !stats.Enabled || stats.Backend != "memory" || stats.Entries != 2 || stats.Hits != 2 || stats.Misses != 2 || stats.Stores != 3 || stats.Skipped != 2 ||
		stats.TotalBytes != 16 || stats.MaxTotalBytes != DefaultMaxTotalBytes {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if stats.HitRate <= 0 || stats.HitRate >= 1 {
		t.Fatalf("unexpected hit rate: %v", stats.HitRate)
	}
}

func TestMemoryCacheMaxTotalBytes(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t, Options{
		Backend:       "memory",
		TTL:           time.Minute,
		MaxEntries:    100,
		MaxEntryBytes: 10,
		MaxTotalBytes: 10,
	})
	if c.MaxTotalBytes() != 10 {
		t.Fatalf("MaxTotalBytes = %d, want 10", c.MaxTotalBytes())
	}
	if err := c.Put(ctx, "k1", Entry{StatusCode: 200, Body: []byte("aaaaaa")}); err != nil {
		t.Fatalf("put k1: %v", err)
	}
	if err := c.Put(ctx, "k2", Entry{StatusCode: 200, Body: []byte("bbbb")}); err != nil {
		t.Fatalf("put k2: %v", err)
	}
	stats := c.Stats(ctx)
	if stats.Entries != 2 || stats.TotalBytes != 10 || stats.MaxTotalBytes != 10 {
		t.Fatalf("unexpected stats after filling budget: %+v", stats)
	}
	// Oversized entries are skipped even when max_entries allows them.
	if err := c.Put(ctx, "big", Entry{StatusCode: 200, Body: []byte("12345678901")}); err != nil {
		t.Fatalf("put big: %v", err)
	}
	// Adding k3 exceeds the total byte budget; oldest k1 is evicted.
	if err := c.Put(ctx, "k3", Entry{StatusCode: 200, Body: []byte("ccc")}); err != nil {
		t.Fatalf("put k3: %v", err)
	}
	if _, ok, _ := c.Lookup(ctx, "k1"); ok {
		t.Fatal("expected k1 evicted by max_total_bytes")
	}
	if _, ok, _ := c.Lookup(ctx, "k2"); !ok {
		t.Fatal("expected k2 retained")
	}
	if _, ok, _ := c.Lookup(ctx, "k3"); !ok {
		t.Fatal("expected k3 retained")
	}
	stats = c.Stats(ctx)
	if stats.Entries != 2 || stats.TotalBytes != 7 || stats.Skipped != 1 {
		t.Fatalf("unexpected stats after byte eviction: %+v", stats)
	}
	// Overwriting k2 grows its body; k3 becomes the oldest and is evicted.
	if err := c.Put(ctx, "k2", Entry{StatusCode: 200, Body: []byte("12345678")}); err != nil {
		t.Fatalf("overwrite k2: %v", err)
	}
	if _, ok, _ := c.Lookup(ctx, "k3"); ok {
		t.Fatal("expected k3 evicted after k2 grow")
	}
	if entry, ok, _ := c.Lookup(ctx, "k2"); !ok || string(entry.Body) != "12345678" {
		t.Fatalf("expected updated k2 retained: ok=%v entry=%+v", ok, entry)
	}
	if stats := c.Stats(ctx); stats.TotalBytes != 8 {
		t.Fatalf("total bytes after overwrite = %d, want 8", stats.TotalBytes)
	}

	// An entry larger than the total budget is skipped even if it fits
	// max_entry_bytes.
	small := newTestCache(t, Options{
		Backend:       "memory",
		TTL:           time.Minute,
		MaxEntries:    10,
		MaxEntryBytes: 10,
		MaxTotalBytes: 4,
	})
	if err := small.Put(ctx, "k", Entry{StatusCode: 200, Body: []byte("12345")}); err != nil {
		t.Fatalf("put small cache: %v", err)
	}
	if stats := small.Stats(ctx); stats.Entries != 0 || stats.Skipped != 1 {
		t.Fatalf("expected entry over max_total_bytes skipped: %+v", stats)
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

func TestSQLiteCacheMaxTotalBytes(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t, Options{
		Backend:       "sqlite",
		DSN:           filepath.Join(t.TempDir(), "cache.db"),
		TTL:           time.Minute,
		MaxEntries:    100,
		MaxEntryBytes: 10,
		MaxTotalBytes: 10,
	})
	for _, item := range []struct {
		key  string
		body string
	}{
		{"a", "aaaaaa"},
		{"b", "bbbb"},
		{"c", "ccc"},
	} {
		time.Sleep(2 * time.Millisecond)
		if err := c.Put(ctx, item.key, Entry{StatusCode: 200, Body: []byte(item.body)}); err != nil {
			t.Fatalf("put %s: %v", item.key, err)
		}
	}
	if _, ok, _ := c.Lookup(ctx, "a"); ok {
		t.Fatal("expected oldest sqlite entry evicted by max_total_bytes")
	}
	stats := c.Stats(ctx)
	if stats.Entries != 2 || stats.TotalBytes != 7 || stats.MaxTotalBytes != 10 {
		t.Fatalf("unexpected sqlite stats after byte eviction: %+v", stats)
	}
	time.Sleep(2 * time.Millisecond)
	if err := c.Put(ctx, "b", Entry{StatusCode: 200, Body: []byte("12345678")}); err != nil {
		t.Fatalf("overwrite b: %v", err)
	}
	if _, ok, _ := c.Lookup(ctx, "c"); ok {
		t.Fatal("expected c evicted after b grew")
	}
	if entry, ok, _ := c.Lookup(ctx, "b"); !ok || string(entry.Body) != "12345678" {
		t.Fatalf("expected updated sqlite b retained: ok=%v entry=%+v", ok, entry)
	}
	if stats := c.Stats(ctx); stats.Entries != 1 || stats.TotalBytes != 8 {
		t.Fatalf("unexpected sqlite stats after overwrite: %+v", stats)
	}
}

func TestMemoryCacheOutOfOrderExpiryPurge(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore()
	t.Cleanup(func() { _ = st.Close() })
	base := time.Now()
	// Simulate concurrent Cache.Put timestamp inversion: a later-expiring
	// entry is inserted before an earlier-expiring one.
	if err := st.Put(ctx, "late", Entry{Body: []byte("late"), CreatedAt: base, ExpiresAt: base.Add(time.Hour)}, 10, 0); err != nil {
		t.Fatalf("put late: %v", err)
	}
	if err := st.Put(ctx, "early", Entry{Body: []byte("early"), CreatedAt: base, ExpiresAt: base.Add(time.Minute)}, 10, 0); err != nil {
		t.Fatalf("put early: %v", err)
	}
	if err := st.Put(ctx, "mid", Entry{Body: []byte("mid"), CreatedAt: base, ExpiresAt: base.Add(2 * time.Minute)}, 10, 0); err != nil {
		t.Fatalf("put mid: %v", err)
	}
	cutoff := base.Add(90 * time.Second)
	removed, err := st.DeleteExpired(ctx, cutoff)
	if err != nil || removed != 1 {
		t.Fatalf("delete expired: removed=%d err=%v", removed, err)
	}
	if _, ok, _ := st.Get(ctx, "early", cutoff); ok {
		t.Fatal("expected early entry purged")
	}
	for _, k := range []string{"mid", "late"} {
		if _, ok, _ := st.Get(ctx, k, cutoff); !ok {
			t.Fatalf("expected %s still present", k)
		}
	}
	count, totalBytes, err := st.Count(ctx, cutoff)
	if err != nil || count != 2 || totalBytes != 7 {
		t.Fatalf("unexpected count after out-of-order purge: count=%d bytes=%d err=%v", count, totalBytes, err)
	}
	count, totalBytes, err = st.Count(ctx, base.Add(2*time.Hour))
	if err != nil || count != 0 || totalBytes != 0 {
		t.Fatalf("expected all entries purged: count=%d bytes=%d err=%v", count, totalBytes, err)
	}
}

func TestSQLiteCacheEvictionGuardWhenMaxEntriesDisabled(t *testing.T) {
	ctx := context.Background()
	st, err := openSQLStore("sqlite", filepath.Join(t.TempDir(), "guard.db"))
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now()
	put := func(key, body string) {
		t.Helper()
		entry := Entry{
			StatusCode: 200,
			Body:       []byte(body),
			CreatedAt:  now,
			ExpiresAt:  now.Add(time.Minute),
		}
		if err := st.Put(ctx, key, entry, 0, 10); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}
	put("a", "aaaaaa")
	time.Sleep(2 * time.Millisecond)
	put("b", "bbbb")
	time.Sleep(2 * time.Millisecond)
	put("c", "ccc")
	if _, ok, err := st.Get(ctx, "a", time.Now()); err != nil || ok {
		t.Fatalf("expected oldest entry evicted: ok=%v err=%v", ok, err)
	}
	for _, key := range []string{"b", "c"} {
		if _, ok, err := st.Get(ctx, key, time.Now()); err != nil || !ok {
			t.Fatalf("expected %s retained: ok=%v err=%v", key, ok, err)
		}
	}
	count, totalBytes, err := st.Count(ctx, time.Now())
	if err != nil || count != 2 || totalBytes != 7 {
		t.Fatalf("unexpected count after byte eviction: count=%d bytes=%d err=%v", count, totalBytes, err)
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

func BenchmarkMemoryCacheLookupHit(b *testing.B) {
	ctx := context.Background()
	c, err := New(Options{
		Backend:       "memory",
		TTL:           time.Hour,
		MaxEntries:    1000,
		MaxEntryBytes: 1 << 20,
		MaxTotalBytes: 64 << 20,
	})
	if err != nil {
		b.Fatalf("new cache: %v", err)
	}
	defer c.Close()
	if err := c.Put(ctx, "hot", Entry{StatusCode: 200, ContentType: "application/json", Body: bytes.Repeat([]byte("x"), 4096)}); err != nil {
		b.Fatalf("put: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, ok, err := c.Lookup(ctx, "hot"); err != nil || !ok {
				panic("lookup hit failed")
			}
		}
	})
}

func BenchmarkMemoryCachePutEvicting(b *testing.B) {
	ctx := context.Background()
	keys := make([]string, 1024)
	for i := range keys {
		keys[i] = "key-" + strconv.Itoa(i)
	}
	for _, bodySize := range []int{512, 4096} {
		bodySize := bodySize
		b.Run(strconv.Itoa(bodySize)+"B", func(b *testing.B) {
			body := bytes.Repeat([]byte("x"), bodySize)
			c, err := New(Options{
				Backend:       "memory",
				TTL:           time.Hour,
				MaxEntries:    1000,
				MaxEntryBytes: 1 << 20,
				MaxTotalBytes: 1 << 20,
			})
			if err != nil {
				b.Fatalf("new cache: %v", err)
			}
			defer c.Close()
			// Fill the byte budget so every Put exercises eviction.
			fill := (1 << 20) / bodySize
			for i := 0; i < fill; i++ {
				if err := c.Put(ctx, "pre-"+strconv.Itoa(i), Entry{StatusCode: 200, Body: body}); err != nil {
					b.Fatalf("prefill: %v", err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := c.Put(ctx, keys[i&1023], Entry{StatusCode: 200, Body: body}); err != nil {
					b.Fatalf("put: %v", err)
				}
			}
		})
	}
}

func BenchmarkSQLiteCacheLookupHit(b *testing.B) {
	ctx := context.Background()
	c, err := New(Options{
		Backend:       "sqlite",
		DSN:           filepath.Join(b.TempDir(), "cache.db"),
		TTL:           time.Hour,
		MaxEntries:    1000,
		MaxEntryBytes: 1 << 20,
		MaxTotalBytes: 64 << 20,
	})
	if err != nil {
		b.Fatalf("new cache: %v", err)
	}
	defer c.Close()
	if err := c.Put(ctx, "hot", Entry{StatusCode: 200, ContentType: "application/json", Body: bytes.Repeat([]byte("x"), 4096)}); err != nil {
		b.Fatalf("put: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok, err := c.Lookup(ctx, "hot"); err != nil || !ok {
			b.Fatalf("lookup failed: ok=%v err=%v", ok, err)
		}
	}
}

func BenchmarkSQLiteCachePut(b *testing.B) {
	ctx := context.Background()
	keys := make([]string, 1024)
	for i := range keys {
		keys[i] = "key-" + strconv.Itoa(i)
	}
	body := bytes.Repeat([]byte("x"), 4096)
	c, err := New(Options{
		Backend:       "sqlite",
		DSN:           filepath.Join(b.TempDir(), "cache.db"),
		TTL:           time.Hour,
		MaxEntries:    1000,
		MaxEntryBytes: 1 << 20,
		MaxTotalBytes: 64 << 20,
	})
	if err != nil {
		b.Fatalf("new cache: %v", err)
	}
	defer c.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := c.Put(ctx, keys[i&1023], Entry{StatusCode: 200, ContentType: "application/json", Body: body}); err != nil {
			b.Fatalf("put: %v", err)
		}
	}
}
