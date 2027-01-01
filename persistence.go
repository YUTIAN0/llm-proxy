package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/config"
	"github.com/llm-proxy/logger"
	"github.com/llm-proxy/storage"
)

type persistenceHandle struct {
	store         storage.Store
	writer        *storage.AuditWriter
	retentionDays int
	stopCh        chan struct{}
	stopOnce      sync.Once
	wg            sync.WaitGroup
}

var processStart = time.Now()

func initPersistence(cfg *config.Config) (*persistenceHandle, error) {
	if cfg == nil || !cfg.Storage.Enabled() {
		return nil, nil
	}
	resolved := cfg.Storage.Resolved()
	store, err := storage.Open(storage.Options{Driver: resolved.Driver, DSN: resolved.DSN})
	if err != nil {
		return nil, err
	}
	if resolved.AutoMigrate {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		migrateErr := store.Migrate(ctx)
		cancel()
		if migrateErr != nil {
			_ = store.Close()
			return nil, fmt.Errorf("storage migrate: %w", migrateErr)
		}
	}
	writer := storage.NewAuditWriter(store, storage.AuditWriterOptions{
		BatchSize:     resolved.BatchSize,
		FlushInterval: resolved.FlushInterval,
		QueueSize:     resolved.QueueSize,
	})
	h := &persistenceHandle{
		store:         store,
		writer:        writer,
		retentionDays: resolved.RetentionDays,
		stopCh:        make(chan struct{}),
	}
	logger.SetAuditSink(writer)
	channel.SetQuotaStore(store, resolved.QuotaFailMode == "open")
	if h.retentionDays > 0 {
		h.wg.Add(1)
		go h.retentionLoop()
	}
	log.Printf("storage initialized: driver=%s auto_migrate=%v retention_days=%d quota_fail_mode=%s",
		resolved.Driver, resolved.AutoMigrate, resolved.RetentionDays, resolved.QuotaFailMode)
	return h, nil
}

func (h *persistenceHandle) retentionLoop() {
	defer h.wg.Done()
	h.runPrune()
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			h.runPrune()
		case <-h.stopCh:
			return
		}
	}
}

func (h *persistenceHandle) runPrune() {
	if h == nil || h.store == nil || h.retentionDays <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h.store.Prune(ctx, time.Now(), h.retentionDays); err != nil {
		log.Printf("[storage] retention prune failed: %v", err)
	}
}

func (h *persistenceHandle) close() error {
	if h == nil {
		return nil
	}
	h.stopOnce.Do(func() {
		close(h.stopCh)
	})
	logger.SetAuditSink(nil)
	channel.SetQuotaStore(nil, false)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var errs []error
	if h.writer != nil {
		if err := h.writer.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("close audit writer: %w", err))
		}
	}
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		errs = append(errs, fmt.Errorf("stop retention worker: %w", ctx.Err()))
	}
	if h.store != nil {
		if err := h.store.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close storage: %w", err))
		}
	}
	return errors.Join(errs...)
}

func importAuditFileFromConfig(cfg *config.Config, path string) error {
	if cfg == nil || !cfg.Storage.Enabled() {
		return fmt.Errorf("storage is not enabled in configuration")
	}
	resolved := cfg.Storage.Resolved()
	store, err := storage.Open(storage.Options{Driver: resolved.Driver, DSN: resolved.DSN})
	if err != nil {
		return err
	}
	ctx := context.Background()
	if resolved.AutoMigrate {
		if err := store.Migrate(ctx); err != nil {
			_ = store.Close()
			return fmt.Errorf("storage migrate: %w", err)
		}
	}
	imported, importErr := storage.ImportAuditFile(ctx, store, path, resolved.BatchSize)
	closeErr := store.Close()
	if importErr != nil {
		return fmt.Errorf("import audit file: %w", importErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close storage: %w", closeErr)
	}
	log.Printf("imported %d audit entries from %s", imported, path)
	return nil
}

func storeFrom(p *persistenceHandle) storage.Store {
	if p == nil {
		return nil
	}
	return p.store
}
