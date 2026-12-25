package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBeginGatewayOutputTimingPreservesTheOriginalStart(t *testing.T) {
	ctx := BeginGatewayOutputTiming(context.Background())
	first := gatewayOutputTimingFromContext(ctx)
	require.NotNil(t, first)
	startedAt := first.startedAt.Load()

	time.Sleep(2 * time.Millisecond)
	secondContext := BeginGatewayOutputTiming(ctx)
	second := gatewayOutputTimingFromContext(secondContext)

	require.Same(t, first, second)
	require.Equal(t, startedAt, second.startedAt.Load())
}

func TestTraceGatewayUpstreamRequestCountsAttemptsAndFailedAttemptElapsed(t *testing.T) {
	ctx := BeginGatewayOutputTiming(context.Background())
	firstRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/v1/messages", nil)
	require.NoError(t, err)

	firstTraced := TraceGatewayUpstreamRequest(firstRequest)
	timing := gatewayOutputTimingFromContext(firstTraced.Context())
	require.NotNil(t, timing)
	require.Equal(t, int32(1), timing.attempts.Load())

	timing.lastAttemptStart.Store(time.Now().Add(-50 * time.Millisecond).UnixNano())
	RecordGatewayFailedUpstreamAttempt(firstTraced.Context())
	secondRequest, err := http.NewRequestWithContext(firstTraced.Context(), http.MethodPost, "https://example.com/v1/messages", nil)
	require.NoError(t, err)

	secondTraced := TraceGatewayUpstreamRequest(secondRequest)
	require.Equal(t, int32(2), gatewayOutputTimingFromContext(secondTraced.Context()).attempts.Load())
	require.GreaterOrEqual(t, timing.retryElapsedMs.Load(), int64(40))
	timing.lastAttemptStart.Store(time.Now().Add(-20 * time.Millisecond).UnixNano())
	RecordGatewayFailedUpstreamAttempt(secondTraced.Context())
	finalElapsed := retryElapsedMillis(timing)
	require.GreaterOrEqual(t, finalElapsed, int64(55))
	RecordGatewayFailedUpstreamAttempt(secondTraced.Context())
	require.Equal(t, finalElapsed, retryElapsedMillis(timing), "the final failed attempt must not be counted twice")
	require.Zero(t, retryElapsedMillis(&gatewayOutputTiming{}))
}

func TestGatewayOutputTimingRecordsFirstSSEAndFirstFlushOnce(t *testing.T) {
	ctx := BeginGatewayOutputTiming(context.Background())
	resp := &http.Response{Request: &http.Request{}}
	resp.Request = resp.Request.WithContext(ctx)
	timing := gatewayOutputTimingFromContext(ctx)
	require.NotNil(t, timing)

	recordGatewayFlush(resp)
	require.Zero(t, timing.flushedAt.Load(), "flush before semantic SSE output must not be recorded")

	recordGatewayFirstSSE(resp)
	recordGatewayFlush(resp)
	firstSSEAt := timing.firstSSEAt.Load()
	firstFlushAt := timing.flushedAt.Load()
	require.Positive(t, firstSSEAt)
	require.GreaterOrEqual(t, firstFlushAt, firstSSEAt)

	time.Sleep(time.Millisecond)
	recordGatewayFirstSSE(resp)
	recordGatewayFlush(resp)
	require.Equal(t, firstSSEAt, timing.firstSSEAt.Load())
	require.Equal(t, firstFlushAt, timing.flushedAt.Load())
}
