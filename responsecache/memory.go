package responsecache

import (
	"context"
	"sync"
	"time"
)

type memNode struct {
	key        string
	entry      Entry
	prev, next *memNode
}

type memoryStore struct {
	mu         sync.Mutex
	entries    map[string]*memNode
	head, tail *memNode
	totalBytes int64
}

func newMemoryStore() *memoryStore {
	return &memoryStore{entries: make(map[string]*memNode)}
}

func copyEntry(e Entry) Entry {
	e.Body = append([]byte(nil), e.Body...)
	return e
}

func (m *memoryStore) removeNodeLocked(n *memNode) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		m.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		m.tail = n.prev
	}
	n.prev = nil
	n.next = nil
	delete(m.entries, n.key)
	m.totalBytes -= int64(len(n.entry.Body))
	if m.totalBytes < 0 {
		m.totalBytes = 0
	}
}

func (m *memoryStore) deleteLocked(key string) {
	if n, ok := m.entries[key]; ok {
		m.removeNodeLocked(n)
	}
}

// appendNodeLocked inserts an entry in ascending ExpiresAt order so the head
// is always the next entry to expire. The common case appends at the tail in
// O(1); concurrent Put ordering inversions insert in place instead.
func (m *memoryStore) appendNodeLocked(key string, entry Entry) {
	n := &memNode{key: key, entry: entry}
	switch {
	case m.tail == nil:
		m.head = n
		m.tail = n
	case !entry.ExpiresAt.Before(m.tail.entry.ExpiresAt):
		n.prev = m.tail
		m.tail.next = n
		m.tail = n
	default:
		cur := m.tail
		for cur.prev != nil && entry.ExpiresAt.Before(cur.prev.entry.ExpiresAt) {
			cur = cur.prev
		}
		n.next = cur
		n.prev = cur.prev
		if cur.prev != nil {
			cur.prev.next = n
		} else {
			m.head = n
		}
		cur.prev = n
	}
	m.entries[key] = n
	m.totalBytes += int64(len(entry.Body))
}

// purgeExpiredHeadLocked drops expired entries from the head. Entries are
// kept sorted by ExpiresAt, so expired entries always accumulate at the head.
func (m *memoryStore) purgeExpiredHeadLocked(now time.Time) int64 {
	var removed int64
	for m.head != nil && !m.head.entry.ExpiresAt.After(now) {
		m.removeNodeLocked(m.head)
		removed++
	}
	return removed
}

func (m *memoryStore) Get(_ context.Context, key string, now time.Time) (*Entry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.entries[key]
	if !ok {
		return nil, false, nil
	}
	if !n.entry.ExpiresAt.After(now) {
		m.removeNodeLocked(n)
		return nil, false, nil
	}
	copied := copyEntry(n.entry)
	return &copied, true, nil
}

func (m *memoryStore) Put(_ context.Context, key string, entry Entry, maxEntries, maxTotalBytes int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.purgeExpiredHeadLocked(now)
	if _, exists := m.entries[key]; exists {
		m.deleteLocked(key)
	}
	// Cache.Put already clones the body, so the store can keep entry as-is.
	m.appendNodeLocked(key, entry)
	for maxEntries > 0 && len(m.entries) > maxEntries && m.head != nil {
		m.removeNodeLocked(m.head)
	}
	for maxTotalBytes > 0 && m.totalBytes > int64(maxTotalBytes) && m.head != nil {
		m.removeNodeLocked(m.head)
	}
	return nil
}

func (m *memoryStore) DeleteExpired(_ context.Context, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.purgeExpiredHeadLocked(now), nil
}

func (m *memoryStore) Count(_ context.Context, now time.Time) (int, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purgeExpiredHeadLocked(now)
	return len(m.entries), m.totalBytes, nil
}

func (m *memoryStore) Close() error {
	m.mu.Lock()
	m.entries = make(map[string]*memNode)
	m.head = nil
	m.tail = nil
	m.totalBytes = 0
	m.mu.Unlock()
	return nil
}
