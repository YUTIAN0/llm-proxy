package responsecache

import (
	"context"
	"sync"
	"time"
)

type memoryStore struct {
	mu      sync.Mutex
	entries map[string]Entry
}

func newMemoryStore() *memoryStore {
	return &memoryStore{entries: make(map[string]Entry)}
}

func copyEntry(e Entry) Entry {
	e.Body = append([]byte(nil), e.Body...)
	return e
}

func (m *memoryStore) Get(_ context.Context, key string, now time.Time) (*Entry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[key]
	if !ok {
		return nil, false, nil
	}
	if !entry.ExpiresAt.After(now) {
		delete(m.entries, key)
		return nil, false, nil
	}
	copied := copyEntry(entry)
	return &copied, true, nil
}

func (m *memoryStore) Put(_ context.Context, key string, entry Entry, maxEntries int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for k, e := range m.entries {
		if !e.ExpiresAt.After(now) {
			delete(m.entries, k)
		}
	}
	if _, exists := m.entries[key]; !exists && maxEntries > 0 && len(m.entries) >= maxEntries {
		oldestKey := ""
		var oldest time.Time
		for k, e := range m.entries {
			if oldestKey == "" || e.CreatedAt.Before(oldest) || (e.CreatedAt.Equal(oldest) && k < oldestKey) {
				oldestKey = k
				oldest = e.CreatedAt
			}
		}
		if oldestKey != "" {
			delete(m.entries, oldestKey)
		}
	}
	m.entries[key] = copyEntry(entry)
	return nil
}

func (m *memoryStore) DeleteExpired(_ context.Context, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var removed int64
	for k, e := range m.entries {
		if !e.ExpiresAt.After(now) {
			delete(m.entries, k)
			removed++
		}
	}
	return removed, nil
}

func (m *memoryStore) Count(_ context.Context, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.entries {
		if !e.ExpiresAt.After(now) {
			delete(m.entries, k)
		}
	}
	return len(m.entries), nil
}

func (m *memoryStore) Close() error {
	m.mu.Lock()
	m.entries = make(map[string]Entry)
	m.mu.Unlock()
	return nil
}
