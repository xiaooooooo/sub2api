package service

import (
	"strings"
	"sync"
	"time"
)

// Usage writes are asynchronous and may be deduplicated. Match the billing
// request and PostgreSQL creation timestamp, even when a caller reuses an ID.
type streamTimingKey struct {
	accountID, apiKeyID, createdMicros int64
	requestID                          string
}

func (l *UsageLog) streamTimingKey() streamTimingKey {
	return streamTimingKey{l.AccountID, l.APIKeyID, l.CreatedAt.UnixMicro(), strings.TrimSpace(l.RequestID)}
}

// Diagnostics are local to this instance. Bound memory even at high traffic
// and never hold a request, connection or usage record in the cache.
var recentStreamTimings = struct {
	sync.RWMutex
	order   [4096]streamTimingKey
	next    int
	entries map[streamTimingKey]*OpenAIStreamTiming
}{entries: make(map[streamTimingKey]*OpenAIStreamTiming)}

func (l *UsageLog) rememberStreamTiming(timing *OpenAIStreamTiming) {
	if timing == nil || l.RequestID == "" || len(l.RequestID) > 256 {
		return
	}
	key := l.streamTimingKey()
	key.requestID = strings.Clone(key.requestID)
	cache := &recentStreamTimings
	cache.Lock()
	defer cache.Unlock()
	if _, ok := cache.entries[key]; ok {
		return
	}
	delete(cache.entries, cache.order[cache.next])
	cache.order[cache.next] = key
	cache.next = (cache.next + 1) % len(cache.order)
	cache.entries[key] = timing
}

// RecentStreamTiming returns optional admin diagnostics for recent streams.
func (l *UsageLog) RecentStreamTiming() *OpenAIStreamTiming {
	if !l.Stream || l.OpenAIWSMode || time.Since(l.CreatedAt) > 30*time.Minute {
		return nil
	}
	cache := &recentStreamTimings
	cache.RLock()
	defer cache.RUnlock()
	return cache.entries[l.streamTimingKey()]
}
