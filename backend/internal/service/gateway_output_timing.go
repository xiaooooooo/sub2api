package service

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"os"
	"sync/atomic"
	"time"
)

// gatewayOutputTiming is shared by all protocol relays through the common
// HTTPUpstream entry point. It stores timestamps only and never retains
// request bodies, credentials, URLs, or connection addresses.
type gatewayOutputTiming struct {
	startedAt         atomic.Int64
	firstAttemptStart atomic.Int64
	lastAttemptStart  atomic.Int64
	// attempts counts outer HTTPUpstream dispatches. Transport-internal
	// gzip/Grok fallbacks are intentionally outside this counter.
	attempts atomic.Int32

	dnsStart, dnsMs       atomic.Int64
	dnsObserved           atomic.Bool
	tcpStart, tcpMs       atomic.Int64
	tcpObserved           atomic.Bool
	tlsStart, tlsMs       atomic.Int64
	tlsObserved           atomic.Bool
	wroteAt, firstByteAt  atomic.Int64
	firstSSEAt, flushedAt atomic.Int64
	retryElapsedMs        atomic.Int64
	connReused            atomic.Int32
	logged                atomic.Bool
	callerFinalizesLog    atomic.Bool
}

type gatewayOutputTimingKey struct{}

// BeginGatewayOutputTiming marks the beginning of gateway work. Callers that
// do not use this helper still receive transport timings when the HTTP request
// is sent.
func BeginGatewayOutputTiming(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(gatewayOutputTimingKey{}).(*gatewayOutputTiming); ok {
		return ctx
	}
	t := &gatewayOutputTiming{}
	t.startedAt.Store(time.Now().UnixNano())
	return context.WithValue(ctx, gatewayOutputTimingKey{}, t)
}

func gatewayOutputTimingFromContext(ctx context.Context) *gatewayOutputTiming {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(gatewayOutputTimingKey{}).(*gatewayOutputTiming)
	return t
}

// SuppressGatewayOutputTimingBodyCloseLog lets a caller with multiple upstream
// attempts defer the single timing record until it knows which response is final.
func SuppressGatewayOutputTimingBodyCloseLog(ctx context.Context) {
	if t := gatewayOutputTimingFromContext(ctx); t != nil {
		t.callerFinalizesLog.Store(true)
	}
}

// ShouldLogGatewayOutputTimingOnBodyClose reports whether the repository body
// wrapper owns finalization for this request.
func ShouldLogGatewayOutputTimingOnBodyClose(ctx context.Context) bool {
	t := gatewayOutputTimingFromContext(ctx)
	return t == nil || !t.callerFinalizesLog.Load()
}

func gatewayOutputTimingFromResponse(resp *http.Response) *gatewayOutputTiming {
	if resp == nil || resp.Request == nil {
		return nil
	}
	return gatewayOutputTimingFromContext(resp.Request.Context())
}

// TraceGatewayUpstreamRequest attaches one trace to an upstream attempt. It is
// called by repository/http_upstream.go, so new upstream protocols inherit the
// same instrumentation automatically.
func TraceGatewayUpstreamRequest(req *http.Request) *http.Request {
	if req == nil {
		return nil
	}
	ctx := req.Context()
	t := gatewayOutputTimingFromContext(ctx)
	if t == nil {
		t = &gatewayOutputTiming{}
		t.startedAt.Store(time.Now().UnixNano())
		ctx = context.WithValue(ctx, gatewayOutputTimingKey{}, t)
	}
	now := time.Now().UnixNano()
	t.lastAttemptStart.Store(now)
	t.firstAttemptStart.CompareAndSwap(0, now)
	t.attempts.Add(1)

	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { t.dnsStart.Store(time.Now().UnixNano()) },
		DNSDone: func(httptrace.DNSDoneInfo) {
			if started := t.dnsStart.Load(); started > 0 {
				t.dnsMs.Store(time.Since(time.Unix(0, started)).Milliseconds())
				t.dnsObserved.Store(true)
			}
		},
		ConnectStart: func(_, _ string) { t.tcpStart.Store(time.Now().UnixNano()) },
		ConnectDone: func(_, _ string, _ error) {
			if started := t.tcpStart.Load(); started > 0 {
				t.tcpMs.Store(time.Since(time.Unix(0, started)).Milliseconds())
				t.tcpObserved.Store(true)
			}
		},
		TLSHandshakeStart: func() { t.tlsStart.Store(time.Now().UnixNano()) },
		TLSHandshakeDone: func(_ tls.ConnectionState, _ error) {
			if started := t.tlsStart.Load(); started > 0 {
				t.tlsMs.Store(time.Since(time.Unix(0, started)).Milliseconds())
				t.tlsObserved.Store(true)
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Reused {
				t.connReused.Store(1)
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				t.wroteAt.Store(time.Now().UnixNano())
			}
		},
		GotFirstResponseByte: func() { t.firstByteAt.Store(time.Now().UnixNano()) },
	}
	return req.WithContext(httptrace.WithClientTrace(ctx, trace))
}

// RecordGatewayFailedUpstreamAttempt adds the elapsed time for one failed
// upstream dispatch. The attempt is cleared so a body close or retry path
// cannot count it twice.
func RecordGatewayFailedUpstreamAttempt(ctx context.Context) {
	t := gatewayOutputTimingFromContext(ctx)
	if t == nil {
		return
	}
	startedAt := t.lastAttemptStart.Swap(0)
	if startedAt > 0 {
		t.retryElapsedMs.Add(gatewayTimingMillis(startedAt, time.Now().UnixNano()))
	}
}

func recordGatewayFirstSSE(resp *http.Response) {
	if t := gatewayOutputTimingFromResponse(resp); t != nil {
		t.firstSSEAt.CompareAndSwap(0, time.Now().UnixNano())
	}
}

func recordGatewayFlush(resp *http.Response) {
	if t := gatewayOutputTimingFromResponse(resp); t != nil {
		if t.firstSSEAt.Load() > 0 {
			t.flushedAt.CompareAndSwap(0, time.Now().UnixNano())
		}
	}
}

func gatewayTimingMillis(start, end int64) int64 {
	if start <= 0 || end < start {
		return 0
	}
	return time.Duration(end - start).Milliseconds()
}

// LogGatewayOutputTiming emits opt-in structured diagnostics. Set
// SUB2API_GATEWAY_TIMING_LOG=1 while investigating TTFT. The default remains
// silent to avoid adding a log record for every streamed event.
func LogGatewayOutputTiming(resp *http.Response, protocol string) {
	if resp == nil || resp.Request == nil {
		return
	}
	LogGatewayOutputTimingContext(resp.Request.Context(), protocol)
}

// LogGatewayOutputTimingContext is used by the shared response-body wrapper so
// non-Anthropic protocol handlers also emit one final timing record.
func LogGatewayOutputTimingContext(ctx context.Context, protocol string) {
	if os.Getenv("SUB2API_GATEWAY_TIMING_LOG") != "1" {
		return
	}
	t := gatewayOutputTimingFromContext(ctx)
	if t == nil {
		return
	}
	if !t.logged.CompareAndSwap(false, true) {
		return
	}
	first := t.firstSSEAt.Load()
	if first == 0 {
		first = t.firstByteAt.Load()
	}
	slog.Info("gateway_output_timing",
		"protocol", protocol,
		"attempt_scope", "http_upstream_dispatch",
		"attempts", t.attempts.Load(),
		"retry_count", max(0, int(t.attempts.Load())-1),
		"pre_relay_ms", gatewayTimingMillis(t.startedAt.Load(), t.firstAttemptStart.Load()),
		"dns_ms", t.dnsMs.Load(),
		"dns_observed", t.dnsObserved.Load(),
		"tcp_ms", t.tcpMs.Load(),
		"tcp_observed", t.tcpObserved.Load(),
		"tls_ms", t.tlsMs.Load(),
		"tls_observed", t.tlsObserved.Load(),
		"conn_reused", t.connReused.Load() == 1,
		"upstream_ttft_ms", gatewayTimingMillis(t.wroteAt.Load(), first),
		"flush_delay_ms", gatewayTimingMillis(t.firstSSEAt.Load(), t.flushedAt.Load()),
		"retry_elapsed_ms", retryElapsedMillis(t),
	)
}

func retryElapsedMillis(t *gatewayOutputTiming) int64 {
	if t == nil || t.attempts.Load() < 2 {
		return 0
	}
	return t.retryElapsedMs.Load()
}
