package service

import (
	"context"
	"errors"
	"hash/maphash"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	gocache "github.com/patrickmn/go-cache"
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
	protocol                           string
	shard                              atomic.Int32
	visibleAt, flushedAt               time.Time
	firstTokenMs                       *int
}

type openAIConnSample struct {
	acquired           time.Time
	reused             bool
	id                 string
	observedFor        time.Duration
	written, firstByte atomic.Pointer[time.Time]
}

type openAITraceKey struct{}

var connectionSeed = maphash.MakeSeed()
var connectionFirstSeen = gocache.New(time.Hour, 5*time.Minute)

func openAIConnectionID(info httptrace.GotConnInfo) string {
	if info.Conn == nil || info.Conn.LocalAddr() == nil || info.Conn.RemoteAddr() == nil {
		return ""
	}
	endpoints := info.Conn.LocalAddr().String() + "|" + info.Conn.RemoteAddr().String()
	return strconv.FormatUint(maphash.String(connectionSeed, endpoints), 16)
}

// Record time since first observation, without retaining connections or logging addresses.
func newOpenAIConnSample(info httptrace.GotConnInfo) *openAIConnSample {
	sample := &openAIConnSample{acquired: time.Now(), reused: info.Reused, id: openAIConnectionID(info)}
	if sample.id == "" {
		return sample
	}
	if first, ok := connectionFirstSeen.Get(sample.id); ok && info.Reused {
		if since, valid := first.(time.Time); valid && since.Before(sample.acquired) {
			sample.observedFor = sample.acquired.Sub(since)
		}
	} else {
		connectionFirstSeen.SetDefault(sample.id, sample.acquired)
	}
	return sample
}

// Only use complete samples from this attempt with no overlapping response.
func (sample *openAIConnSample) completedWrite(started time.Time) (time.Duration, bool) {
	if sample == nil || sample.acquired.Before(started) {
		return 0, false
	}
	written, first := sample.written.Load(), sample.firstByte.Load()
	if written == nil || first == nil || written.After(*first) || written.Before(sample.acquired) {
		return 0, false
	}
	return written.Sub(sample.acquired), true
}

// Observe writes at completion, before HTTP/2 response ordering can affect
// the history. Each transport attempt (including gzip fallback) owns its trace.
func TraceOpenAIShard(req *http.Request, shard int, observe func(string, time.Duration, time.Time)) *http.Request {
	ctx := req.Context()
	if t, _ := ctx.Value(openAITraceKey{}).(*openAIOutputTiming); t != nil {
		t.shard.Store(int32(shard))
	}
	var current atomic.Pointer[openAIConnSample]
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			current.Store(&openAIConnSample{acquired: time.Now(), id: openAIConnectionID(info)})
		},
		GotFirstResponseByte: func() { current.Store(nil) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			at := time.Now()
			sample := current.Swap(nil)
			if sample == nil || sample.id == "" || ctx.Err() != nil {
				return
			}
			if info.Err != nil {
				var op *net.OpError
				if !errors.As(info.Err, &op) || op.Op != "write" || !op.Timeout() {
					return
				}
			}
			observe(sample.id, at.Sub(sample.acquired), at)
		},
	}
	return req.WithContext(httptrace.WithClientTrace(ctx, trace))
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
			t.conn.Store(newOpenAIConnSample(info))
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
	ctx := context.WithValue(req.Context(), openAITraceKey{}, t)
	return req.WithContext(httptrace.WithClientTrace(ctx, trace)), t
}

// Only the scheduler discounts the current attempt's request write. Keep the
// full interval if tracing is incomplete or the response overlapped the write.
func (t *openAIOutputTiming) firstVisibleMs() *int {
	if t == nil || t.dispatch.IsZero() || t.visibleAt.Before(t.dispatch) {
		return nil
	}
	elapsed := t.visibleAt.Sub(t.dispatch)
	sample := t.conn.Load()
	if duration, ok := sample.completedWrite(t.dispatch); ok {
		written := sample.acquired.Add(duration)
		if !written.After(t.visibleAt) && (t.headersAt.IsZero() || !written.After(t.headersAt)) {
			elapsed -= duration
		}
	}
	ms := max(1, int(elapsed.Milliseconds()))
	return &ms
}

func (t *openAIOutputTiming) response(resp *http.Response, at time.Time) {
	if t != nil && resp != nil {
		t.status, t.headersAt = resp.StatusCode, at
		t.protocol = resp.Proto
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
		zap.Bool("relay_cache_key_injected", c.GetBool(openAIRelayCacheKeyInjected)),
		zap.Int64("request_bytes", t.requestBytes), zap.Int("upstream_status", t.status),
		zap.String("upstream_protocol", t.protocol), zap.Int32("upstream_shard", t.shard.Load()),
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
		if sample.id != "" {
			fields = append(fields, zap.String("connection_id", sample.id), zap.Int64("connection_observed_ms", sample.observedFor.Milliseconds()))
		}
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
	if ms := t.firstVisibleMs(); ms != nil {
		fields = append(fields, zap.Int("scheduling_ttft_ms", *ms))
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
