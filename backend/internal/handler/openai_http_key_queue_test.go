package handler

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestHTTPKeyQueueIsolation(t *testing.T) {
	var q httpKeyQueue
	policy := &config.GatewayTuning{KeyLimit: 1, KeyWaiting: 20, KeyWaitSeconds: 30}
	first, err := q.acquire(t.Context(), 1, policy, nil)
	require.NoError(t, err)
	other, err := q.acquire(t.Context(), 2, policy, nil)
	require.NoError(t, err)
	other()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = q.acquire(ctx, 1, policy, nil)
	require.ErrorIs(t, err, context.Canceled)
	ready := make(chan func(), 1)
	go func() {
		release, _ := q.acquire(t.Context(), 1, policy, nil)
		ready <- release
	}()
	require.Eventually(t, func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return len(q.entries[1].waiting) == 1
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

func TestHTTPKeyQueueResize(t *testing.T) {
	var q httpKeyQueue
	settings := &config.GatewayTuning{KeyLimit: 2, KeyWaitSeconds: 1}
	first, err := q.acquire(t.Context(), 1, settings, nil)
	require.NoError(t, err)
	second, err := q.acquire(t.Context(), 1, settings, nil)
	require.NoError(t, err)
	settings.KeyLimit = 1
	first()
	_, err = q.acquire(t.Context(), 1, settings, nil)
	require.ErrorAs(t, err, new(*WaitQueueFullError))
	second()
	last, err := q.acquire(t.Context(), 1, settings, nil)
	require.NoError(t, err)
	last()
	require.Empty(t, q.entries)
}
