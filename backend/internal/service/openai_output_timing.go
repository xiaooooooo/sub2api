package service

import (
	"context"
	"crypto/tls"
	"errors"
	"hash/maphash"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	gocache "github.com/patrickmn/go-cache"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

const (
	OpenAIHandlerStartKey     = "openai_handler_start"
	OpenAIBodyReadMsKey       = "openai_body_read_ms"
	OpenAIUserSlotMsKey       = "openai_user_slot_ms"
	OpenAISelectionMsKey      = "openai_selection_ms"
	OpenAIScheduleDecisionKey = "openai_schedule_decision"
	OpenAIAccountSlotMsKey    = "openai_account_slot_ms"
)

// Trace callbacks can outlive RoundTrip. Each attempt gets a fresh trace.
type openAIOutputTiming struct {
	getConn                               atomic.Pointer[time.Time]
	acquisitions                          atomic.Int32
	attempts                              atomic.Int32
	dnsStart, tcpStart, tlsStart          atomic.Pointer[time.Time]
	dnsMs, tcpMs, tlsMs                   atomic.Int64
	dnsObserved, tcpObserved, tlsObserved atomic.Bool
	firstDispatch, dispatch, headersAt    time.Time
	conn                                  atomic.Pointer[openAIConnSample]
	requestBytes                          int64
	wireBytes                             atomic.Int64
	status                                int
	protocol, model                       string
	usage                                 *OpenAIUsage
	shard                                 atomic.Int32
	visibleAt, flushedAt                  time.Time
	firstTokenMs                          *int
	events                                openAIStreamEvents
	cacheProbeActive, cacheKeyRejected    bool
	compactTools                          string
	compactDifference                     *checkpointDifference
}

// These timestamps describe observed SSE events, not model compute time.
// Only retain timestamps. Never copy payloads, identifiers or tool names into logs.
type openAIStreamEvents struct {
	first, reasoning, tool, text time.Time
	cacheReported                bool
}

func (e *openAIStreamEvents) observe(kind, data string) {
	if kind == "" || kind == "ping" || kind == "keepalive" || data == "[DONE]" {
		return
	}
	markFirstEvent(&e.first)
	switch kind {
	case "response.output_item.added", "response.output_item.done":
		e.observeItem(gjson.Get(data, "item"))
	case "response.completed", "response.done":
		// A missing cache counter is unknown, not an observed zero.
		usage := gjson.Get(data, "response.usage")
		if !usage.Exists() {
			usage = gjson.Get(data, "usage")
		}
		for _, path := range []string{"input_tokens_details.cached_tokens", "prompt_tokens_details.cached_tokens", "cache_read_input_tokens", "cache_read_tokens", "cached_tokens", "prompt_cache_hit_tokens"} {
			if usage.Get(path).Type == gjson.Number {
				e.cacheReported = true
				break
			}
		}
		// Some relays only send a final snapshot.
		if e.text.IsZero() || e.tool.IsZero() || e.reasoning.IsZero() {
			gjson.Get(data, "response.output").ForEach(func(_, item gjson.Result) bool {
				e.observeItem(item)
				return true
			})
		}
	case "response.reasoning_summary_part.added", "response.reasoning_summary_text.delta", "response.reasoning_text.delta", "response.reasoning_text.done", "response.reasoning_summary_text.done":
		markFirstEvent(&e.reasoning)
	case "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done":
		markFirstEvent(&e.tool)
	case "response.content_part.added", "response.content_part.done":
		if e.text.IsZero() && gjson.Get(data, "part.type").String() == "output_text" && strings.TrimSpace(gjson.Get(data, "part.text").String()) != "" {
			e.text = time.Now()
		}
	case "response.output_text.delta", "response.output_text.done":
		if e.text.IsZero() && openAIStreamDataStartsVisibleOutput(data, kind) {
			e.text = time.Now()
		}
	}
}

func markFirstEvent(at *time.Time) {
	if at.IsZero() {
		*at = time.Now()
	}
}

func (e *openAIStreamEvents) observeItem(item gjson.Result) {
	switch item.Get("type").String() {
	case "reasoning":
		markFirstEvent(&e.reasoning)
	case "function_call", "custom_tool_call", "web_search_call", "file_search_call", "computer_call", "code_interpreter_call", "mcp_call":
		markFirstEvent(&e.tool)
	case "message":
		if e.text.IsZero() {
			for _, part := range item.Get("content").Array() {
				if part.Get("type").String() == "output_text" && strings.TrimSpace(part.Get("text").String()) != "" {
					e.text = time.Now()
					break
				}
			}
		}
	}
}

// Decimal MB boundaries match the historical slow-write comparison.
func openAIRequestSizeBucket(n int64) string {
	switch {
	case n < 0:
		return "unknown"
	case n < 1_000_000:
		return "lt_1mb"
	case n < 3_500_000:
		return "1_to_3_5mb"
	case n < 5_500_000:
		return "3_5_to_5_5mb"
	default:
		return "ge_5_5mb"
	}
}

type openAIConnSample struct {
	acquired           time.Time
	reused             bool
	id                 string
	observedFor        time.Duration
	written, firstByte atomic.Pointer[time.Time]
}

type openAITraceKey struct{}

// OpenAIOriginalRequestBytes preserves the pre-compression size for traced
// streams, including Codex requests compressed before entering the transport.
func OpenAIOriginalRequestBytes(req *http.Request) int64 {
	if t, _ := req.Context().Value(openAITraceKey{}).(*openAIOutputTiming); t != nil {
		return t.requestBytes
	}
	return req.ContentLength
}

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
		t.wireBytes.Store(req.ContentLength)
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
		t.attempts.Store(prior.attempts.Load())
		t.firstDispatch = prior.firstDispatch
		t.cacheKeyRejected = prior.cacheKeyRejected
	}
	t.attempts.Add(1)
	trace := &httptrace.ClientTrace{
		GetConn: func(_ string) {
			now := time.Now()
			t.getConn.Store(&now)
			t.acquisitions.Add(1)
		},
		DNSStart: func(httptrace.DNSStartInfo) {
			now := time.Now()
			t.dnsStart.Store(&now)
		},
		DNSDone: func(httptrace.DNSDoneInfo) {
			if started := t.dnsStart.Load(); started != nil {
				t.dnsMs.Store(time.Since(*started).Milliseconds())
				t.dnsObserved.Store(true)
			}
		},
		ConnectStart: func(_, _ string) {
			now := time.Now()
			t.tcpStart.Store(&now)
		},
		ConnectDone: func(_, _ string, _ error) {
			if started := t.tcpStart.Load(); started != nil {
				t.tcpMs.Store(time.Since(*started).Milliseconds())
				t.tcpObserved.Store(true)
			}
		},
		TLSHandshakeStart: func() {
			now := time.Now()
			t.tlsStart.Store(&now)
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			if started := t.tlsStart.Load(); started != nil {
				t.tlsMs.Store(time.Since(*started).Milliseconds())
				t.tlsObserved.Store(true)
			}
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

// OpenAIStreamTiming reports final-attempt intervals alongside end-to-end
// gateway time. Event times share the same origin and are not additive.
type OpenAIStreamTiming struct {
	WriteRequestMs       int64  `json:"write_request_ms"`
	WrittenToFirstByteMs int64  `json:"written_to_first_byte_ms"`
	HeadersToFirstSSEMs  *int64 `json:"headers_to_first_sse_ms,omitempty"`
	HeadersToReasoningMs *int64 `json:"headers_to_reasoning_ms,omitempty"`
	HeadersToVisibleMs   int64  `json:"headers_to_visible_ms"`
	VisibleToFlushMs     int64  `json:"visible_to_flush_ms"`
	HandlerToFlushMs     int64  `json:"handler_to_flush_ms"`
	CacheKeyDecision     string `json:"cache_key_decision,omitempty"`
	CacheReadDrop        *bool  `json:"cache_read_drop,omitempty"`
}

func (t *openAIOutputTiming) streamTiming(c *gin.Context) *OpenAIStreamTiming {
	if t == nil || c == nil || t.status < 200 || t.status >= 300 || t.visibleAt.IsZero() || t.flushedAt.Before(t.visibleAt) {
		return nil
	}
	start := c.GetTime(OpenAIHandlerStartKey)
	sample := t.conn.Load()
	write, ok := sample.completedWrite(t.dispatch)
	if !ok || start.IsZero() || start.After(t.dispatch) || t.headersAt.After(t.visibleAt) {
		return nil
	}
	first := sample.firstByte.Load()
	if first.After(t.headersAt) {
		return nil
	}
	eventMs := func(at time.Time) *int64 {
		if at.Before(t.headersAt) {
			return nil
		}
		ms := at.Sub(t.headersAt).Milliseconds()
		return &ms
	}
	decision := c.GetString(openAIRelayCacheDecision)
	if t.cacheKeyRejected {
		decision = "rejected"
	}
	return &OpenAIStreamTiming{
		WriteRequestMs:       write.Milliseconds(),
		WrittenToFirstByteMs: first.Sub(sample.acquired.Add(write)).Milliseconds(),
		HeadersToFirstSSEMs:  eventMs(t.events.first),
		HeadersToReasoningMs: eventMs(t.events.reasoning),
		HeadersToVisibleMs:   t.visibleAt.Sub(t.headersAt).Milliseconds(),
		VisibleToFlushMs:     t.flushedAt.Sub(t.visibleAt).Milliseconds(),
		HandlerToFlushMs:     t.flushedAt.Sub(start).Milliseconds(),
		CacheKeyDecision:     decision,
	}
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
	retryCount := t.attempts.Load() - 1
	if retryCount < 0 {
		retryCount = 0
	}
	retryElapsedMs := t.dispatch.Sub(t.firstDispatch).Milliseconds()
	if retryElapsedMs < 0 {
		retryElapsedMs = 0
	}
	fields := []zap.Field{
		zap.Int64("account_id", accountID), zap.Bool("passthrough", passthrough),
		zap.Bool("relay_cache_key_injected", c.GetBool(openAIRelayCacheKeyInjected)),
		zap.Bool("inbound_cache_key_present", c.GetBool(openAIInboundCacheKey)),
		zap.String("relay_cache_decision", c.GetString(openAIRelayCacheDecision)),
		zap.Bool("relay_cache_key_rejected", t.cacheKeyRejected),
		zap.Bool("cache_probe_active", t.cacheProbeActive),
		zap.String("request_size_bucket", openAIRequestSizeBucket(t.requestBytes)),
		zap.Int64("request_bytes", t.requestBytes), zap.Int("upstream_status", t.status),
		zap.String("upstream_protocol", t.protocol), zap.Int32("upstream_shard", t.shard.Load()),
		zap.Int64("auth_ms", c.GetInt64(OpsAuthLatencyMsKey)),
		zap.Int64("routing_ms", c.GetInt64(OpsRoutingLatencyMsKey)),
		zap.Int64("body_read_ms", c.GetInt64(OpenAIBodyReadMsKey)),
		zap.Int64("user_slot_ms", c.GetInt64(OpenAIUserSlotMsKey)),
		zap.Int64("selection_ms", c.GetInt64(OpenAISelectionMsKey)),
		zap.Int64("account_slot_ms", c.GetInt64(OpenAIAccountSlotMsKey)),
		zap.Int64("prepare_ms", t.firstDispatch.Sub(start).Milliseconds()),
		zap.Int64("pre_relay_ms", t.firstDispatch.Sub(start).Milliseconds()),
		zap.Int64("prior_attempts_ms", t.dispatch.Sub(t.firstDispatch).Milliseconds()),
		zap.Int32("retry_count", retryCount),
		zap.Int64("retry_elapsed_ms", retryElapsedMs),
	}
	if t.compactTools != "" {
		fields = append(fields, zap.String("codex_compact_tools", t.compactTools))
	}
	if diff := t.compactDifference; diff != nil {
		fields = append(fields, zap.Int("codex_compact_diff_index", diff.index),
			zap.String("codex_compact_diff_type", diff.kind), zap.String("codex_compact_diff_field", diff.field))
	}
	if size := t.wireBytes.Load(); size > 0 {
		fields = append(fields, zap.Int64("wire_bytes", size))
	}
	if len(t.model) > 0 && len(t.model) <= 128 {
		fields = append(fields, zap.String("upstream_model", t.model))
	}
	if u := t.usage; u != nil && u.InputTokens > 0 {
		fields = append(fields, zap.Int("prompt_input_tokens", u.InputTokens))
		if t.events.cacheReported || u.CacheReadInputTokens > 0 {
			fields = append(fields, zap.Int("prompt_cached_tokens", u.CacheReadInputTokens))
		}
	}
	value, _ := c.Get(OpenAIScheduleDecisionKey)
	if decision, ok := value.(OpenAIAccountScheduleDecision); ok {
		fields = append(fields,
			zap.String("schedule_layer", decision.Layer),
			zap.Bool("sticky_session_hit", decision.StickySessionHit),
			zap.Bool("sticky_previous_hit", decision.StickyPreviousHit),
			zap.Int("candidate_count", decision.CandidateCount),
		)
	}
	interval := func(name string, from, to time.Time) {
		if !from.IsZero() && !to.Before(from) {
			fields = append(fields, zap.Int64(name, to.Sub(from).Milliseconds()))
		}
	}
	interval("headers_ms", t.dispatch, t.headersAt)
	interval("headers_to_first_sse_ms", t.headersAt, t.events.first)
	interval("headers_to_reasoning_ms", t.headersAt, t.events.reasoning)
	interval("headers_to_tool_ms", t.headersAt, t.events.tool)
	interval("headers_to_text_ms", t.headersAt, t.events.text)
	interval("flush_delay_ms", t.events.first, t.flushedAt)
	if t.dnsObserved.Load() {
		fields = append(fields, zap.Int64("dns_ms", t.dnsMs.Load()))
	}
	if t.tcpObserved.Load() {
		fields = append(fields, zap.Int64("tcp_ms", t.tcpMs.Load()))
	}
	if t.tlsObserved.Load() {
		fields = append(fields, zap.Int64("tls_ms", t.tlsMs.Load()))
	}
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
			fields = append(fields, zap.Bool("slow_write", written.Sub(sample.acquired) >= time.Second))
			if first := sample.firstByte.Load(); first != nil {
				interval("written_to_first_byte_ms", *written, *first)
				if !first.Before(*written) {
					fields = append(fields, zap.Int64("upstream_ttft_ms", first.Sub(*written).Milliseconds()))
				}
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
	if started := c.GetTime(OpenAIHandlerStartKey); !started.IsZero() && !started.After(t.flushedAt) {
		interval("handler_to_flush_ms", started, t.flushedAt)
		interval("handler_to_text_ms", started, t.events.text)
		fields = append(fields, zap.Bool("slow_visible_flush", t.flushedAt.Sub(started) >= 5*time.Second))
	}
	logger.FromContext(ctx).Info("openai.first_visible_output", fields...)
}
