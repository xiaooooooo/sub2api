package service

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Only advisory utilization samples may be skipped. Account transitions and
// 429s use the same lock synchronously so older samples cannot overwrite them.
type passiveUsageWriter struct {
	pending sync.Map // account ID -> completion of the last reserved write
	slots   chan struct{}
	once    sync.Once
}

func (w *passiveUsageWriter) exclusive(id int64) func() {
	// Queue transitions in reservation order, independently for each account.
	done := make(chan struct{})
	previous, _ := w.pending.Swap(id, done)
	if wait, ok := previous.(chan struct{}); ok && wait != nil {
		<-wait
	}
	return func() { w.finish(id, done) }
}

func (w *passiveUsageWriter) finish(id int64, done chan struct{}) {
	w.pending.CompareAndDelete(id, done)
	close(done)
}

func (w *passiveUsageWriter) sample(repo AccountRepository, id int64, updates map[string]any) {
	w.once.Do(func() { w.slots = make(chan struct{}, 16) })
	select {
	case w.slots <- struct{}{}:
	default:
		return
	}
	done := make(chan struct{})
	if _, busy := w.pending.LoadOrStore(id, done); busy {
		<-w.slots
		return
	}
	// Capture only parsed metrics. No request body, credentials or mutable account.
	go func() {
		defer w.finish(id, done)
		defer func() {
			<-w.slots
			if recover() != nil {
				slog.Error("passive_usage_writer_panic", "account_id", id)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		writePassiveUsage(ctx, repo, id, updates)
	}()
}

func writePassiveUsage(ctx context.Context, repo AccountRepository, id int64, updates map[string]any) {
	if err := repo.UpdateExtra(ctx, id, updates); err != nil {
		slog.Warn("passive_usage_update_failed", "account_id", id, "error", err)
	}
}
