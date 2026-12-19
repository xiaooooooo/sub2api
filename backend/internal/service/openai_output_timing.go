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

const (
	OpenAIHandlerStartKey  = "openai_handler_start"
	OpenAIBodyReadMsKey    = "openai_body_read_ms"
	OpenAIUserSlotMsKey    = "openai_user_slot_ms"
	OpenAISelectionMsKey   = "openai_selection_ms"
	OpenAIAccountSlotMsKey = "openai_account_slot_ms"
)

// Trace callbacks can outlive RoundTrip. Each attempt gets a fresh trace.
type openAIOutputTiming struct {
	getConn                            atomic.Pointer[time.Time]
	acquisitions                       atomic.Int32
	firstDispatch, dispatch, headersAt time.Time
	conn                               atomic.Pointer[openAIConnSample]
	requestBytes                       int64
	status                             int
	visibleAt, flushedAt               time.Time
	firstTokenMs                       *int
}

type openAIConnSample struct {
	acquired           time.Time
	reused             bool
	written, firstByte atomic.Pointer[time.Time]
}

func traceOpenAIOutput(req *http.Request, prior *openAIOutputTiming) (*http.Request, *openAIOutputTiming) {
	t := &openAIOutputTiming{requestBytes: req.ContentLength, dispatch: time.Now()}
	t.firstDispatch = t.dispatch
	if prior != nil {
		t.firstDispatch = prior.firstDispatch
	}
	trace := &httptrace.ClientTrace{
		GetConn: func(_ string) {
			now := time.Now()
			t.getConn.Store(&now)
			t.acquisitions.Add(1)
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.conn.Store(&openAIConnSample{acquired: time.Now(), reused: info.Reused})
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if sample := t.conn.Load(); sample != nil && info.Err == nil {
				now := time.Now()
				sample.written.Store(&now)
			}
		},
		GotFirstResponseByte: func() {
			if sample := t.conn.Load(); sample != nil {
				now := time.Now()
				sample.firstByte.CompareAndSwap(nil, &now)
			}
		},
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace)), t
}

// Measure the current upstream attempt, excluding queueing, earlier attempts
// and the downstream flush. The scheduler ignores non-positive samples.
func (t *openAIOutputTiming) firstVisibleMs() *int {
	if t == nil || t.dispatch.IsZero() || t.visibleAt.Before(t.dispatch) {
		return nil
	}
	ms := max(1, int(t.visibleAt.Sub(t.dispatch).Milliseconds()))
	return &ms
}

func (t *openAIOutputTiming) response(resp *http.Response, at time.Time) {
	if t != nil && resp != nil {
		t.status, t.headersAt = resp.StatusCode, at
	}
}

// auth_ms includes reading the body. routing_ms spans retries. Slot times
// include admission checks. Flush measures server completion, not receipt.
func (t *openAIOutputTiming) log(ctx context.Context, c *gin.Context, accountID int64, start time.Time, passthrough bool) {
	if t == nil {
		return
	}
	fields := []zap.Field{
		zap.Int64("account_id", accountID), zap.Bool("passthrough", passthrough),
		zap.Int64("request_bytes", t.requestBytes), zap.Int("upstream_status", t.status),
		zap.Int64("auth_ms", c.GetInt64(OpsAuthLatencyMsKey)),
		zap.Int64("routing_ms", c.GetInt64(OpsRoutingLatencyMsKey)),
		zap.Int64("body_read_ms", c.GetInt64(OpenAIBodyReadMsKey)),
		zap.Int64("user_slot_ms", c.GetInt64(OpenAIUserSlotMsKey)),
		zap.Int64("selection_ms", c.GetInt64(OpenAISelectionMsKey)),
		zap.Int64("account_slot_ms", c.GetInt64(OpenAIAccountSlotMsKey)),
		zap.Int64("prepare_ms", t.firstDispatch.Sub(start).Milliseconds()),
		zap.Int64("prior_attempts_ms", t.dispatch.Sub(t.firstDispatch).Milliseconds()),
	}
	interval := func(name string, from, to time.Time) {
		if !from.IsZero() && !to.Before(from) {
			fields = append(fields, zap.Int64(name, to.Sub(from).Milliseconds()))
		}
	}
	interval("headers_ms", t.dispatch, t.headersAt)
	if sample := t.conn.Load(); sample != nil {
		fields = append(fields, zap.Bool("connection_reused", sample.reused))
		// Includes request preparation by the transport (e.g. gzip) and
		// previous RoundTrips if the transport retried a rejected encoding.
		if started := t.getConn.Load(); started != nil {
			interval("pre_connection_ms", t.dispatch, *started)
			interval("connection_ms", *started, sample.acquired)
			fields = append(fields, zap.Int32("connection_attempts", t.acquisitions.Load()))
		}
		if written := sample.written.Load(); written != nil {
			interval("write_request_ms", sample.acquired, *written)
			if first := sample.firstByte.Load(); first != nil {
				interval("written_to_first_byte_ms", *written, *first)
			}
		}
	}
	if t.firstTokenMs != nil {
		fields = append(fields, zap.Int("first_token_ms", *t.firstTokenMs))
	}
	if t.flushedAt.IsZero() {
		interval("dispatch_to_end_ms", t.dispatch, time.Now())
		logger.FromContext(ctx).Info("openai.stream_without_visible_flush", fields...)
		return
	}
	interval("headers_to_visible_ms", t.headersAt, t.visibleAt)
	interval("visible_to_flush_ms", t.visibleAt, t.flushedAt)
	interval("forward_to_flush_ms", start, t.flushedAt)
	interval("handler_to_flush_ms", c.GetTime(OpenAIHandlerStartKey), t.flushedAt)
	logger.FromContext(ctx).Info("openai.first_visible_output", fields...)
}
