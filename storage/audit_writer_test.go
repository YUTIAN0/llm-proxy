package storage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/llm-proxy/logger"
)

type recordingStore struct {
	Store
	mu      sync.Mutex
	batches [][]logger.AuditEntry
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *recordingStore) InsertAudits(ctx context.Context, entries []logger.AuditEntry) error {
	copied := append([]logger.AuditEntry(nil), entries...)
	if r.started != nil {
		r.once.Do(func() { close(r.started) })
		select {
		case <-r.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.mu.Lock()
	r.batches = append(r.batches, copied)
	r.mu.Unlock()
	return nil
}

func (r *recordingStore) snapshot() [][]logger.AuditEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]logger.AuditEntry, len(r.batches))
	copy(out, r.batches)
	return out
}

func waitForBatches(t *testing.T, store *recordingStore, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(store.snapshot()) >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d batches, got %d", want, len(store.snapshot()))
}

func TestAuditWriterBatchesAndFlushesOnClose(t *testing.T) {
	store := &recordingStore{}
	w := NewAuditWriter(store, AuditWriterOptions{
		BatchSize:     2,
		FlushInterval: time.Hour,
		QueueSize:     16,
	})
	for _, id := range []string{"a", "b", "c"} {
		if err := w.WriteAudit(logger.AuditEntry{RequestID: id}); err != nil {
			t.Fatalf("write %s: %v", id, err)
		}
	}
	waitForBatches(t, store, 1)
	batches := store.snapshot()
	if len(batches) != 1 || len(batches[0]) != 2 || batches[0][0].RequestID != "a" || batches[0][1].RequestID != "b" {
		t.Fatalf("unexpected first batch: %+v", batches)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := w.Close(ctx); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	batches = store.snapshot()
	if len(batches) != 2 || len(batches[1]) != 1 || batches[1][0].RequestID != "c" {
		t.Fatalf("final batch not flushed on close: %+v", batches)
	}
	if w.Dropped() != 0 {
		t.Fatalf("dropped = %d, want 0", w.Dropped())
	}
	if err := w.WriteAudit(logger.AuditEntry{RequestID: "d"}); !errors.Is(err, ErrAuditWriterClosed) {
		t.Fatalf("write after close err = %v, want ErrAuditWriterClosed", err)
	}
	// Close is idempotent.
	if err := w.Close(ctx); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

func TestAuditWriterDropsWhenQueueFull(t *testing.T) {
	store := &recordingStore{started: make(chan struct{}), release: make(chan struct{})}
	w := NewAuditWriter(store, AuditWriterOptions{
		BatchSize:     1,
		FlushInterval: time.Hour,
		QueueSize:     1,
	})
	if err := w.WriteAudit(logger.AuditEntry{RequestID: "a"}); err != nil {
		t.Fatalf("write a: %v", err)
	}
	select {
	case <-store.started:
	case <-time.After(2 * time.Second):
		t.Fatal("consumer never started first flush")
	}
	if err := w.WriteAudit(logger.AuditEntry{RequestID: "b"}); err != nil {
		t.Fatalf("write b: %v", err)
	}
	if err := w.WriteAudit(logger.AuditEntry{RequestID: "overflow"}); !errors.Is(err, ErrAuditQueueFull) {
		t.Fatalf("overflow write err = %v, want ErrAuditQueueFull", err)
	}
	if w.Dropped() != 1 {
		t.Fatalf("dropped = %d, want 1", w.Dropped())
	}
	close(store.release)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := w.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	batches := store.snapshot()
	count := 0
	for _, b := range batches {
		count += len(b)
	}
	if count != 2 {
		t.Fatalf("persisted entries = %d, want 2 (batches=%+v)", count, batches)
	}
}

func TestAuditWriterCloseHonorsContext(t *testing.T) {
	store := &recordingStore{started: make(chan struct{}), release: make(chan struct{})}
	w := NewAuditWriter(store, AuditWriterOptions{
		BatchSize:     1,
		FlushInterval: time.Hour,
		QueueSize:     2,
	})
	if err := w.WriteAudit(logger.AuditEntry{RequestID: "a"}); err != nil {
		t.Fatalf("write a: %v", err)
	}
	select {
	case <-store.started:
	case <-time.After(2 * time.Second):
		t.Fatal("consumer never started first flush")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := w.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close err = %v, want deadline exceeded", err)
	}
	close(store.release)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := w.Close(ctx2); err != nil {
		t.Fatalf("close after release: %v", err)
	}
}

func TestAuditWriterWithSQLiteStore(t *testing.T) {
	ss, _ := openTestSQLite(t)
	w := NewAuditWriter(ss, AuditWriterOptions{
		BatchSize:     10,
		FlushInterval: 10 * time.Millisecond,
		QueueSize:     8,
	})
	if err := w.WriteAudit(logger.AuditEntry{
		RequestID:  "writer-sqlite",
		Timestamp:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339),
		Model:      "m",
		StatusCode: 200,
	}); err != nil {
		t.Fatalf("write audit: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries, total, err := ss.QueryAudits(context.Background(), AuditFilter{Model: "m"})
		if err != nil {
			t.Fatalf("query audits: %v", err)
		}
		if total == 1 && entries[0].RequestID == "writer-sqlite" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("audit was not flushed to sqlite: total=%d", total)
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := w.Close(ctx); err != nil {
		t.Fatalf("close writer: %v", err)
	}
}
