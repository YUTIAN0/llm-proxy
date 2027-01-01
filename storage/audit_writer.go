package storage

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/llm-proxy/logger"
)

var (
	// ErrAuditQueueFull is returned when the asynchronous audit queue is full.
	ErrAuditQueueFull = errors.New("audit queue full")
	// ErrAuditWriterClosed is returned when writing to a closed audit writer.
	ErrAuditWriterClosed = errors.New("audit writer closed")
)

// AuditWriter batches audit entries and persists them asynchronously.
type AuditWriter struct {
	store         Store
	ch            chan logger.AuditEntry
	batchSize     int
	flushInterval time.Duration
	mu            sync.RWMutex
	closed        bool
	done          chan struct{}
	dropped       atomic.Int64
}

// NewAuditWriter starts the background consumer.
func NewAuditWriter(store Store, opts AuditWriterOptions) *AuditWriter {
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 200
	}
	interval := opts.FlushInterval
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	queueSize := opts.QueueSize
	if queueSize <= 0 {
		queueSize = 4096
	}
	w := &AuditWriter{
		store:         store,
		ch:            make(chan logger.AuditEntry, queueSize),
		batchSize:     batchSize,
		flushInterval: interval,
		done:          make(chan struct{}),
	}
	go w.run()
	return w
}

// WriteAudit implements logger.AuditSink. It never blocks the caller.
func (w *AuditWriter) WriteAudit(entry logger.AuditEntry) error {
	if w == nil {
		return nil
	}
	w.mu.RLock()
	if w.closed {
		w.mu.RUnlock()
		return ErrAuditWriterClosed
	}
	select {
	case w.ch <- entry:
		w.mu.RUnlock()
		return nil
	default:
		w.mu.RUnlock()
		if w.dropped.Add(1) == 1 {
			log.Printf("[storage] audit queue full, dropping audit entries")
		}
		return ErrAuditQueueFull
	}
}

// Dropped returns the number of audit entries dropped because the queue was full.
func (w *AuditWriter) Dropped() int64 {
	if w == nil {
		return 0
	}
	return w.dropped.Load()
}

func (w *AuditWriter) run() {
	defer close(w.done)
	batch := make([]logger.AuditEntry, 0, w.batchSize)
	ticker := time.NewTicker(w.flushInterval)
	defer ticker.Stop()
	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := w.store.InsertAudits(ctx, batch)
		cancel()
		if err != nil {
			log.Printf("[storage] failed to persist %d audit entries: %v", len(batch), err)
		}
		batch = batch[:0]
	}
	for {
		select {
		case entry, ok := <-w.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, entry)
			if len(batch) >= w.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

// Close stops accepting entries, flushes pending entries, and waits for the
// consumer to finish or ctx to expire.
func (w *AuditWriter) Close(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.ch)
	}
	w.mu.Unlock()
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
