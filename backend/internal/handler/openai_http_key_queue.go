package handler

import (
	"context"
	"errors"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"golang.org/x/sync/semaphore"
)

// Per-process admission before acquiring shared user and account slots.
// Each waiter requests one unit, so semaphore order is FIFO within a key.
type httpKeyQueue struct {
	mu      sync.Mutex
	entries map[int64]*httpKeyEntry
}
type httpKeyEntry struct {
	slots *semaphore.Weighted
	refs  int // active + waiting
}

func (q *httpKeyQueue) acquire(ctx context.Context, keyID int64, limit int) (func(), error) {
	q.mu.Lock()
	if q.entries == nil {
		q.entries = make(map[int64]*httpKeyEntry)
	}
	entry := q.entries[keyID]
	if entry == nil {
		entry = &httpKeyEntry{slots: semaphore.NewWeighted(int64(limit))}
		q.entries[keyID] = entry
	}
	if entry.refs >= service.CalculateMaxWait(limit) {
		q.mu.Unlock()
		return nil, &WaitQueueFullError{SlotType: "API key"}
	}
	entry.refs++
	q.mu.Unlock()

	drop := func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		entry.refs--
		if entry.refs == 0 {
			delete(q.entries, keyID)
		}
	}
	wait, cancel := context.WithTimeout(ctx, maxConcurrencyWait)
	defer cancel()
	if err := entry.slots.Acquire(wait, 1); err != nil {
		drop()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &ConcurrencyError{SlotType: "API key", IsTimeout: true}
		}
		return nil, err
	}
	return sync.OnceFunc(func() { entry.slots.Release(1); drop() }), nil
}
