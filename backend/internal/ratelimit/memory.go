// * Package ratelimit provides event-specific rate limiting for ingestion endpoints
// * MemoryRateLimiter provides in-memory rate limiting as a fallback when Redis is unavailable

package ratelimit

import (
	"sync"
	"sync/atomic"
	"time"
)

type memoryEntry struct {
	count    atomic.Int64
	windowAt int64 // unix timestamp when this window started
}

// * MemoryRateLimiter provides in-memory rate limiting as a fallback when Redis is unavailable
type MemoryRateLimiter struct {
	entries sync.Map
	window  time.Duration
	stopCh  chan struct{}
}

// * NewMemoryRateLimiter creates a new in-memory rate limiter with periodic cleanup
func NewMemoryRateLimiter() *MemoryRateLimiter {
	m := &MemoryRateLimiter{
		window: time.Minute,
		stopCh: make(chan struct{}),
	}
	go m.cleanup()
	return m
}

// * Check returns true if the request is allowed under the given limit
func (m *MemoryRateLimiter) Check(key string, limit int) bool {
	now := time.Now().Unix()

	val, loaded := m.entries.LoadOrStore(key, &memoryEntry{windowAt: now})
	entry := val.(*memoryEntry)

	// * If the window has expired, reset the counter
	if now-entry.windowAt >= int64(m.window.Seconds()) {
		entry.count.Store(0)
		entry.windowAt = now
	}

	count := entry.count.Add(1)
	_ = loaded
	return count <= int64(limit)
}

// * Stop stops the background cleanup goroutine
func (m *MemoryRateLimiter) Stop() {
	close(m.stopCh)
}

// * cleanup removes expired entries every 30 seconds
func (m *MemoryRateLimiter) cleanup() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			now := time.Now().Unix()
			windowSecs := int64(m.window.Seconds())
			m.entries.Range(func(key, value any) bool {
				entry := value.(*memoryEntry)
				if now-entry.windowAt >= windowSecs*2 {
					m.entries.Delete(key)
				}
				return true
			})
		}
	}
}
