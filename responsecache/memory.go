package responsecache

import (
	"context"
	"sync"
	"time"
)

type memoryStore struct {
	mu         sync.Mutex
	entries    map[string]Entry
	totalBytes int64
}

func newMemoryStore() *memoryStore {
	return &memoryStore{entries: make(map[string]Entry)}
}

func copyEntry(e Entry) Entry {
	e.Body = append([]byte(nil), e.Body...)
	return e
}

func (m *memoryStore) deleteLocked(key string) {
	if entry, ok := m.entries[key]; ok {
		m.totalBytes -= int64(len(entry.Body))
		if m.totalBytes < 0 {
			m.totalBytes = 0
		}
		delete(m.entries, key)
	}
}

func (m *memoryStore) Get(_ context.Context, key string, now time.Time) (*Entry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[key]
	if !ok {
		return nil, false, nil
	}
	if !entry.ExpiresAt.After(now) {
		m.deleteLocked(key)
		return nil, false, nil
	}
	copied := copyEntry(entry)
	return &copied, true, nil
}

func (m *memoryStore) Put(_ context.Context, key string, entry Entry, maxEntries, maxTotalBytes int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for k, e := range m.entries {
		if !e.ExpiresAt.After(now) {
			m.deleteLocked(k)
		}
	}
	if _, exists := m.entries[key]; exists {
		m.deleteLocked(key)
	}
	m.entries[key] = copyEntry(entry)
	m.totalBytes += int64(len(entry.Body))

	evictOldest := func() {
		oldestKey := ""
		var oldest Entry
		for k, e := range m.entries {
			if oldestKey == "" || e.CreatedAt.Before(oldest.CreatedAt) || (e.CreatedAt.Equal(oldest.CreatedAt) && k < oldestKey) {
				oldestKey = k
				oldest = e
			}
		}
		if oldestKey != "" {
			m.deleteLocked(oldestKey)
		}
	}
	for maxEntries > 0 && len(m.entries) > maxEntries {
		evictOldest()
	}
	for maxTotalBytes > 0 && m.totalBytes > int64(maxTotalBytes) && len(m.entries) > 0 {
		evictOldest()
	}
	return nil
}

func (m *memoryStore) DeleteExpired(_ context.Context, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var removed int64
	for k, e := range m.entries {
		if !e.ExpiresAt.After(now) {
			m.deleteLocked(k)
			removed++
		}
	}
	return removed, nil
}

func (m *memoryStore) Count(_ context.Context, now time.Time) (int, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.entries {
		if !e.ExpiresAt.After(now) {
			m.deleteLocked(k)
		}
	}
	return len(m.entries), m.totalBytes, nil
}

func (m *memoryStore) Close() error {
	m.mu.Lock()
	m.entries = make(map[string]Entry)
	m.totalBytes = 0
	m.mu.Unlock()
	return nil
}
