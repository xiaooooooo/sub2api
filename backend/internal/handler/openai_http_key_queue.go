package handler

import (
	"context"
	"errors"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"slices"
	"sync"
	"time"
)

// Admission is per process, before the user and account slots. The newest
// limit applies on admission without replacing the queue or losing leases.
type httpKeyQueue struct {
	mu      sync.Mutex
	entries map[int64]*httpKeyEntry
}
type httpKeyEntry struct {
	limit   int
	active  int
	waiting []chan struct{}
}

// Called with q.mu held. A closed channel owns a slot, even if the waiting
// request is cancelled before its goroutine resumes.
func (e *httpKeyEntry) dispatch() {
	for e.active < e.limit && len(e.waiting) > 0 {
		e.active++
		close(e.waiting[0])
		e.waiting[0] = nil
		e.waiting = e.waiting[1:]
	}
}

func (q *httpKeyQueue) acquire(ctx context.Context, keyID int64, t *config.GatewayTuning, ping func() error) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q.mu.Lock()
	if q.entries == nil {
		q.entries = make(map[int64]*httpKeyEntry)
	}
	entry := q.entries[keyID]
	if entry == nil {
		entry = &httpKeyEntry{}
		q.entries[keyID] = entry
	}
	entry.limit = t.KeyLimit
	entry.dispatch()
	if entry.active >= entry.limit && len(entry.waiting) >= t.KeyWaiting {
		q.mu.Unlock()
		return nil, &WaitQueueFullError{SlotType: "API key"}
	}
	ready := make(chan struct{})
	entry.waiting = append(entry.waiting, ready)
	entry.dispatch()
	q.mu.Unlock()

	release := sync.OnceFunc(func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if i := slices.Index(entry.waiting, ready); i >= 0 {
			entry.waiting = slices.Delete(entry.waiting, i, i+1)
		} else {
			entry.active--
		}
		entry.dispatch()
		if entry.active == 0 {
			delete(q.entries, keyID)
		}
	})
	select {
	case <-ready:
		return release, nil
	default:
	}
	wait, cancel := context.WithTimeout(ctx, time.Duration(t.KeyWaitSeconds)*time.Second)
	defer cancel()
	var ticks <-chan time.Time
	if ping != nil && t.Heartbeat > 0 {
		ticker := time.NewTicker(time.Duration(t.Heartbeat) * time.Second)
		defer ticker.Stop()
		ticks = ticker.C
	}
	for {
		select {
		case <-ready:
			return release, nil
		case <-wait.Done():
			release()
			if errors.Is(wait.Err(), context.DeadlineExceeded) {
				return nil, &ConcurrencyError{SlotType: "API key", IsTimeout: true}
			}
			return nil, wait.Err()
		case <-ticks:
			if err := ping(); err != nil {
				release()
				return nil, err
			}
		}
	}
}
