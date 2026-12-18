package service

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// Only instrument streams already selected by the account-scoped cache probe.
// Transport callbacks may run after RoundTrip returns. Never retain the connection.
type openAIOutputTiming struct {
	dispatch time.Time
	conn     atomic.Pointer[openAIConnSample]
}

type openAIConnSample struct {
	acquired time.Time
	reused   bool
}

func (t *openAIOutputTiming) trace(req *http.Request) *http.Request {
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		t.conn.Store(&openAIConnSample{acquired: time.Now(), reused: info.Reused})
	}}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
}

func (t *openAIOutputTiming) log(ctx context.Context, c *gin.Context, probe *cacheDiagnostic, firstDispatch, headersAt time.Time, result *openaiStreamingResult, size int) {
	// Headers include connection acquisition. The content interval includes
	// gateway parsing. Flush measures server-side completion, not client receipt.
	fields := []zap.Field{
		zap.Int64("account_id", probe.scope.account),
		zap.Int("request_bytes", size),
		zap.Int64("auth_ms", c.GetInt64(OpsAuthLatencyMsKey)),
		zap.Int64("routing_ms", c.GetInt64(OpsRoutingLatencyMsKey)),
		zap.Int64("prepare_ms", firstDispatch.Sub(probe.current.started).Milliseconds()),
		zap.Int64("prior_attempts_ms", t.dispatch.Sub(firstDispatch).Milliseconds()),
		zap.Int64("headers_ms", headersAt.Sub(t.dispatch).Milliseconds()),
		zap.Int64("headers_to_visible_ms", result.visibleAt.Sub(headersAt).Milliseconds()),
		zap.Int64("visible_to_flush_ms", result.visibleFlushedAt.Sub(result.visibleAt).Milliseconds()),
		zap.Int64("forward_to_flush_ms", result.visibleFlushedAt.Sub(probe.current.started).Milliseconds()),
	}
	if sample := t.conn.Load(); sample != nil {
		fields = append(fields, zap.Bool("connection_reused", sample.reused), zap.Int64("connection_ms", sample.acquired.Sub(t.dispatch).Milliseconds()))
	}
	if result.firstTokenMs != nil {
		fields = append(fields, zap.Int("first_token_ms", *result.firstTokenMs))
	}
	logger.FromContext(ctx).Info("openai.first_visible_output", fields...)
}
