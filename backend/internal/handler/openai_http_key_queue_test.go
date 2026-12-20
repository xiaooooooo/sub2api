package handler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHTTPKeyQueueIsolation(t *testing.T) {
	var q httpKeyQueue
	first, err := q.acquire(t.Context(), 1, 1)
	require.NoError(t, err)
	other, err := q.acquire(t.Context(), 2, 1)
	require.NoError(t, err)
	other()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = q.acquire(ctx, 1, 1)
	require.ErrorIs(t, err, context.Canceled)
	ready := make(chan func(), 1)
	go func() {
		release, _ := q.acquire(t.Context(), 1, 1)
		ready <- release
	}()
	require.Eventually(t, func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return q.entries[1].refs == 2
	}, time.Second, time.Millisecond)
	select {
	case <-ready:
		t.Fatal("second request bypassed key limit")
	default:
	}
	first()
	first()
	select {
	case release := <-ready:
		require.NotNil(t, release)
		release()
	case <-time.After(time.Second):
		t.Fatal("waiter did not resume")
	}
	require.Empty(t, q.entries)
}
