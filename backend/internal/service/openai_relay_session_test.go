package service

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestOpenAIRelaySessionWireBody(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("session-id", "same-client-id")
	c.Request.Header.Set("conversation_id", "conflicting-client-id")
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	account := &Account{ID: 42, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Credentials: map[string]any{"base_url": "https://example.com/v1"}}
	body := []byte(`{"model":"gpt-5.4","input":"first"}`)
	build := func(key int64, data []byte, passthrough bool) (http.Header, []byte) {
		c.Set("api_key", &APIKey{ID: key})
		var req *http.Request
		var err error
		if passthrough {
			req, err = svc.buildUpstreamRequestOpenAIPassthrough(t.Context(), c, account, data, "token")
		} else {
			req, err = svc.buildUpstreamRequest(t.Context(), c, account, data, "token", true, "", false)
		}
		require.NoError(t, err)
		wire, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.NoError(t, req.Body.Close())
		require.Equal(t, int64(len(wire)), req.ContentLength)
		replay, err := req.GetBody()
		require.NoError(t, err)
		copied, err := io.ReadAll(replay)
		require.NoError(t, err)
		require.NoError(t, replay.Close())
		require.Equal(t, wire, copied)
		return req.Header, wire
	}
	_, wire := build(1, body, false)
	require.Equal(t, body, wire)
	require.False(t, c.GetBool(openAIRelayCacheKeyInjected))
	svc.cfg.Gateway.OpenAIRelaySessionHosts = []string{"EXAMPLE.COM"}
	hdr, wire := build(1, body, false)
	require.True(t, c.GetBool(openAIRelayCacheKeyInjected))
	id := gjson.GetBytes(wire, "prompt_cache_key").String()
	require.NotEmpty(t, id)
	require.NotEqual(t, "same-client-id", id)
	require.Empty(t, hdr.Get("session-id"))
	require.Equal(t, id, hdr.Get("session_id"))
	require.Equal(t, id, hdr.Get("conversation_id"))
	_, wire = build(1, []byte(`{"model":"gpt-5.4","input":"second"}`), false)
	require.Equal(t, id, gjson.GetBytes(wire, "prompt_cache_key").String())
	_, wire = build(2, body, false)
	require.NotEqual(t, id, gjson.GetBytes(wire, "prompt_cache_key").String())
	explicit := []byte(`{"model":"gpt-5.4","prompt_cache_key":"client-key","input":"first"}`)
	_, wire = build(1, explicit, false)
	require.Equal(t, "existing", c.GetString(openAIRelayCacheDecision))
	require.Equal(t, explicit, wire)
	require.False(t, c.GetBool(openAIRelayCacheKeyInjected))
	hdr, wire = build(1, body, true)
	require.False(t, c.GetBool(openAIRelayCacheKeyInjected))
	require.Equal(t, body, wire)
	require.Equal(t, id, hdr.Get("session_id"))
	build(1, body, false)
	require.True(t, c.GetBool(openAIRelayCacheKeyInjected))
	_, wire = build(0, body, false)
	require.Equal(t, "skipped", c.GetString(openAIRelayCacheDecision))
	require.False(t, c.GetBool(openAIRelayCacheKeyInjected))
	require.Equal(t, body, wire)
	c.Request.URL.Path = "/v1/responses/compact"
	_, wire = build(1, body, false)
	require.Equal(t, body, wire)
}

func TestOpenAIPassthroughAppliesPromptCachePreparation(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set("api_key", &APIKey{ID: 10})
	svc := &OpenAIGatewayService{cfg: &config.Config{
		PromptCache: config.PromptCacheConfig{Enabled: true, OpenAIAuto: true, MinTokens: 1024, StickyTTL: 600},
	}}
	account := &Account{ID: 42, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Credentials: map[string]any{"base_url": "https://example.com/v1"}}
	body := []byte(`{"model":"gpt-5.4","instructions":"` + strings.Repeat("stable prefix ", 300) + `","input":"question"}`)
	group := int64(24)
	end := svc.BeginPromptCache(c, &APIKey{ID: 10, UserID: 1, GroupID: &group}, "gpt-5.4", body)
	defer end()
	promptFrom(c.Request.Context()).applyOverrides(map[string]any{"openai_auto": true}, "gpt-5.4")

	req, err := svc.buildUpstreamRequestOpenAIPassthrough(c.Request.Context(), c, account, body, "token")
	require.NoError(t, err)
	wire, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.NoError(t, req.Body.Close())
	require.NotEmpty(t, gjson.GetBytes(wire, "prompt_cache_key").String())
}

func TestOpenAIRelaySessionPrefix(t *testing.T) {
	first := []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":"one"}]}`)
	later := []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":"one"},{"role":"user","content":"two"}]}`)
	c := newOpenAIRejectedFieldTestContext(first)
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	svc.cfg.PublishTuning(config.GatewayTuning{CacheEnabled: true, CacheAuto: true})
	account := newOpenAIRejectedFieldTestAccount()
	const endpoint = "https://new.example/v1/responses"
	c.Set("api_key", &APIKey{ID: 10})
	_, a := svc.relaySession(c.Request.Context(), c, account, endpoint, first, false)
	_, b := svc.relaySession(c.Request.Context(), c, account, endpoint, later, false)
	require.NotEmpty(t, a)
	require.Equal(t, a, b)
	c.Set("api_key", &APIKey{ID: 11})
	_, other := svc.relaySession(c.Request.Context(), c, account, endpoint, later, false)
	require.NotEqual(t, a, other)
	_, unsupported := svc.relaySession(c.Request.Context(), c, account, endpoint, []byte(`{"model":"gpt-4o"}`), false)
	require.Empty(t, unsupported)
	_, insecure := svc.relaySession(c.Request.Context(), c, account, "http://new.example/v1/responses", first, false)
	require.Empty(t, insecure)
}

func TestOpenAIRelaySessionKeepsLegacyInjectionWithPromptContext(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","input":"first"}`)
	c := newOpenAIRejectedFieldTestContext(body)
	c.Set("api_key", &APIKey{ID: 42, UserID: 7})
	svc := &OpenAIGatewayService{cfg: &config.Config{
		PromptCache: config.PromptCacheConfig{Enabled: true, MinTokens: 1024},
		Gateway:     config.GatewayConfig{OpenAIRelaySessionHosts: []string{"compat.example"}},
	}}
	svc.cfg.PublishTuning(config.GatewayTuning{CacheEnabled: true, CacheHosts: []string{"compat.example"}})
	account := newOpenAIRejectedFieldTestAccount()
	group := int64(24)
	end := svc.BeginPromptCache(c, &APIKey{ID: 42, UserID: 7, GroupID: &group}, "gpt-5.4", body)
	defer end()

	wire, id := svc.relaySession(c.Request.Context(), c, account, "https://compat.example/v1/responses", body, false)
	require.NotEmpty(t, id)
	require.Equal(t, id, gjson.GetBytes(wire, "prompt_cache_key").String())
	require.Equal(t, "injected", c.GetString(openAIRelayCacheDecision))
}

func TestOpenAIRelaySessionPassthroughPreservesBodyWithPromptContext(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","input":"first"}`)
	c := newOpenAIRejectedFieldTestContext(body)
	c.Set("api_key", &APIKey{ID: 42, UserID: 7})
	svc := &OpenAIGatewayService{cfg: &config.Config{
		PromptCache: config.PromptCacheConfig{Enabled: true, MinTokens: 1024},
	}}
	svc.cfg.PublishTuning(config.GatewayTuning{CacheEnabled: true, CacheHosts: []string{"compat.example"}})
	account := newOpenAIRejectedFieldTestAccount()
	group := int64(24)
	end := svc.BeginPromptCache(c, &APIKey{ID: 42, UserID: 7, GroupID: &group}, "gpt-5.4", body)
	defer end()

	wire, _ := svc.relaySession(c.Request.Context(), c, account, "https://compat.example/v1/responses", body, true)
	require.Equal(t, body, wire)
	require.Equal(t, "preserved", c.GetString(openAIRelayCacheDecision))
}

func TestOpenAIOutputTimingWithoutCacheProbe(t *testing.T) {
	t.Setenv(cacheDiagnosticAccountEnv, "")
	for _, pass := range []bool{false, true} {
		core, logs := observer.New(zap.InfoLevel)
		ctx := logger.IntoContext(context.Background(), zap.New(core))
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Set("api_key", &APIKey{ID: 1})
		c.Set(OpenAIHandlerStartKey, time.Now())
		SetOpsLatencyMs(c, OpenAIAccountSlotMsKey, 37)
		account := &Account{ID: 184, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Credentials: map[string]any{"api_key": "test", "base_url": "https://example.com/v1"}, Extra: map[string]any{"openai_passthrough": pass, "openai_responses_supported": true}}
		data := ": heartbeat\n\n" + `data: {"type":"response.output_text.delta","delta":"private"}` + "\n\n" + `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":8},"output_tokens":1}}}` + "\n\n"
		data = `data: {"type":"response.output_item.added","item":{"type":"reasoning"}}` + "\n\n" +
			`data: {"type":"response.function_call_arguments.delta","delta":"{}"}` + "\n\n" + data
		upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data))}}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
		svc.cfg.Gateway.OpenAIRelaySessionHosts = []string{"example.com"}
		c.Request.Header.Set("session-id", "same-client-id")
		result, err := svc.Forward(ctx, c, account, []byte(`{"model":"gpt-5.4","input":"test","stream":true}`))
		require.NoError(t, err)
		require.NotNil(t, result.firstVisibleMs)
		require.Positive(t, *result.SchedulingTTFTMs())
		require.Equal(t, 10, result.Usage.InputTokens)
		entries := logs.FilterMessage("openai.first_visible_output").All()
		require.Len(t, entries, 1)
		fields := entries[0].ContextMap()
		require.Equal(t, pass, fields["passthrough"])
		require.Equal(t, "gpt-5.4", fields["upstream_model"])
		require.EqualValues(t, 10, fields["prompt_input_tokens"])
		require.EqualValues(t, 8, fields["prompt_cached_tokens"])
		require.Contains(t, fields, "handler_to_text_ms")
		require.Equal(t, false, fields["cache_probe_active"])
		require.Equal(t, false, fields["inbound_cache_key_present"])
		require.Equal(t, false, fields["relay_cache_key_rejected"])
		if pass {
			require.Equal(t, "preserved", fields["relay_cache_decision"])
		} else {
			require.Equal(t, "injected", fields["relay_cache_decision"])
		}
		for _, name := range []string{"headers_to_first_sse_ms", "headers_to_reasoning_ms", "headers_to_tool_ms", "headers_to_text_ms"} {
			require.Contains(t, fields, name)
		}
		require.Equal(t, !pass, fields["relay_cache_key_injected"])
		require.Equal(t, int64(*result.SchedulingTTFTMs()), fields["scheduling_ttft_ms"])
		require.Equal(t, int64(37), fields["account_slot_ms"])
		require.Contains(t, fields, "visible_to_flush_ms")
		require.NotContains(t, fields, "connection_reused")
	}
}

func TestOpenAIRelayStreamRejectionTiming(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","stream":true,"input":"first"}`)
	c := newOpenAIRejectedFieldTestContext(body)
	c.Set("api_key", &APIKey{ID: 42})
	c.Request.Header.Set("session_id", "thread")
	core, logs := observer.New(zap.InfoLevel)
	ctx := logger.IntoContext(t.Context(), zap.New(core))
	data := `data: {"type":"response.output_text.delta","delta":"ok"}` + "\n\n" +
		`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n"
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		newOpenAIRejectedFieldTestResponse(400, `{"error":{"code":"unsupported_parameter","param":"prompt_cache_key"}}`),
		{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data))},
	}}
	svc := newOpenAIRejectedFieldTestService(upstream)
	svc.cfg.GatewayPauses = &config.GatewayPauses{}
	svc.cfg.Gateway.OpenAIRelaySessionHosts = []string{"compat.example"}
	_, err := svc.Forward(ctx, c, newOpenAIRejectedFieldTestAccount(), body)
	require.NoError(t, err)
	require.Len(t, upstream.bodies, 2)
	entries := logs.FilterMessage("openai.first_visible_output").All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	require.NotContains(t, fields, "prompt_cached_tokens")
	require.Equal(t, true, fields["relay_cache_key_rejected"])
	require.Equal(t, false, fields["relay_cache_key_injected"])
	require.Equal(t, "preserved", fields["relay_cache_decision"])
	pauses := svc.cfg.GatewayPauses.Snapshot()
	require.Len(t, pauses, 1)
	account := newOpenAIRejectedFieldTestAccount()
	endpoint := pauses[0].Host + "/v1/responses"
	check := func(data []byte, expected string) {
		wire, _ := svc.relaySession(c.Request.Context(), c, account, endpoint, data, false)
		require.Equal(t, expected, c.GetString(openAIRelayCacheDecision))
		if expected != "injected" {
			require.Equal(t, data, wire)
		}
	}
	check(body, "paused")
	check([]byte(`{"model":"gpt-5.4","prompt_cache_key":"user"}`), "existing")
	check([]byte(`{"model":"gpt-5.3","input":"second"}`), "injected")
	account.ID++
	check(body, "injected")
	account.ID--
	svc.cfg.GatewayPauses.Record(pauses[0].PauseTarget, time.Now().Add(-time.Second))
	check(body, "injected")
	require.Empty(t, svc.cfg.GatewayPauses.Snapshot())
}

func TestOpenAIRelayCacheKeyRejectionIsScopedToAccount(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","stream":false,"input":"first"}`)
	c := newOpenAIRejectedFieldTestContext(body)
	c.Set("api_key", &APIKey{ID: 42})
	c.Request.Header.Set("session_id", "thread")
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		newOpenAIRejectedFieldTestResponse(http.StatusBadRequest, `{"error":{"code":"unsupported_parameter","param":"prompt_cache_key"}}`),
		newOpenAIRejectedFieldTestResponse(http.StatusServiceUnavailable, `{"error":{"message":"temporarily unavailable"}}`),
		newOpenAIRejectedFieldTestResponse(http.StatusOK, `{"output":[],"usage":{"input_tokens":1,"output_tokens":1}}`),
	}}
	svc := newOpenAIRejectedFieldTestService(upstream)
	svc.cfg.Gateway.OpenAIRelaySessionHosts = []string{"compat.example"}
	svc.cfg.GatewayPauses = &config.GatewayPauses{}
	first := newOpenAIRejectedFieldTestAccount()
	_, err := svc.Forward(t.Context(), c, first, body)
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.True(t, failover.ShouldRetryNextAccount())
	require.Len(t, upstream.bodies, 2)
	key := gjson.GetBytes(upstream.bodies[0], "prompt_cache_key").String()
	require.NotEmpty(t, key)
	require.False(t, gjson.GetBytes(upstream.bodies[1], "prompt_cache_key").Exists())

	second := newOpenAIRejectedFieldTestAccount()
	second.ID++
	_, err = svc.Forward(t.Context(), c, second, body)
	require.NoError(t, err)
	require.Len(t, upstream.bodies, 3)
	require.Equal(t, key, gjson.GetBytes(upstream.bodies[2], "prompt_cache_key").String())
	require.Equal(t, "injected", c.GetString(openAIRelayCacheDecision))
}

func TestOpenAIOutputTimingThresholds(t *testing.T) {
	for size, bucket := range map[int64]string{-1: "unknown", 999999: "lt_1mb", 1000000: "1_to_3_5mb", 3500000: "3_5_to_5_5mb", 5500000: "ge_5_5mb"} {
		require.Equal(t, bucket, openAIRequestSizeBucket(size))
	}
	start := time.Now()
	for _, offset := range []time.Duration{-time.Millisecond, 0} {
		core, logs := observer.New(zap.InfoLevel)
		ctx := logger.IntoContext(t.Context(), zap.New(core))
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Set(OpenAIHandlerStartKey, start)
		sample := &openAIConnSample{acquired: start}
		written := start.Add(time.Second + offset)
		sample.written.Store(&written)
		timing := &openAIOutputTiming{flushedAt: start.Add(5*time.Second + offset)}
		timing.conn.Store(sample)
		timing.log(ctx, c, 42, start, false)
		fields := logs.All()[0].ContextMap()
		require.Equal(t, offset == 0, fields["slow_write"])
		require.Equal(t, offset == 0, fields["slow_visible_flush"])
	}
}

func TestOpenAIOutputTimingFirstEvent(t *testing.T) {
	var events openAIStreamEvents
	events.observe("keepalive", "{}")
	require.True(t, events.first.IsZero())
	events.observe("response.output_text.delta", `{"delta":""}`)
	require.True(t, events.text.IsZero())
	events.observe("response.completed", `{"response":{"output":[{"type":"message","content":[{"type":"output_text","text":"answer"}]}]}}`)
	require.False(t, events.cacheReported)
	events.observe("response.done", `{"response":{"usage":{"input_tokens_details":{"cached_tokens":0}}}}`)
	require.True(t, events.cacheReported)
	firstText := events.text
	require.False(t, firstText.IsZero())
	events.observe("response.output_text.delta", `{"delta":"later"}`)
	require.Equal(t, firstText, events.text)
}

func TestOpenAIOutputTimingSchedulingTTFT(t *testing.T) {
	dispatch := time.Now()
	timing := &openAIOutputTiming{
		firstDispatch: dispatch.Add(-5 * time.Second),
		dispatch:      dispatch,
		visibleAt:     dispatch.Add(16 * time.Second),
		flushedAt:     dispatch.Add(25 * time.Second),
	}
	firstToken := 4000
	result := &OpenAIForwardResult{FirstTokenMs: &firstToken, firstVisibleMs: timing.firstVisibleMs()}
	require.Equal(t, 16000, *result.SchedulingTTFTMs())
	require.Equal(t, 4000, *result.FirstTokenMs)

	for _, missing := range []*openAIOutputTiming{nil, {dispatch: dispatch}, {visibleAt: dispatch}} {
		result.firstVisibleMs = missing.firstVisibleMs()
		require.Same(t, result.FirstTokenMs, result.SchedulingTTFTMs())
	}
	require.Nil(t, (&OpenAIForwardResult{}).SchedulingTTFTMs())
}

func TestOpenAIOutputTimingWriteDiscount(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		acquired, written, first, visible, want int
	}{
		{"reused connection", 34, 9654, 12608, 13134, 3514},
		{"slow upload", 200, 20200, 22800, 23000, 3000},
		{"slow upstream", 200, 300, 20500, 21000, 20900},
		{"early response", 100, 12000, 9000, 16000, 16000},
		{"missing write", 100, 0, 14000, 16000, 16000},
		{"missing first byte", 100, 12000, 0, 16000, 16000},
		{"before dispatch", -100, 12000, 14000, 16000, 16000},
		{"before acquisition", 500, 100, 14000, 16000, 16000},
		{"after output", 100, 17000, 0, 16000, 16000},
		{"minimum sample", 0, 100, 100, 100, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dispatch := time.Now()
			at := func(ms int) time.Time { return dispatch.Add(time.Duration(ms) * time.Millisecond) }
			timing := &openAIOutputTiming{dispatch: dispatch, visibleAt: at(tc.visible)}
			sample := &openAIConnSample{acquired: at(tc.acquired)}
			if tc.written > 0 {
				written := at(tc.written)
				sample.written.Store(&written)
			}
			if tc.first > 0 {
				first := at(tc.first)
				sample.firstByte.Store(&first)
			}
			timing.conn.Store(sample)
			result := &OpenAIForwardResult{FirstTokenMs: &tc.visible, firstVisibleMs: timing.firstVisibleMs()}
			require.Equal(t, tc.want, *result.SchedulingTTFTMs())
			require.Equal(t, tc.visible, *result.FirstTokenMs)
		})
	}
}

func TestOpenAIOutputTimingShardTrace(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	var previous string
	for i := range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader("request"))
		require.NoError(t, err)
		req, timing := traceOpenAIOutput(req, nil)
		writes := make(chan string, 1)
		req = TraceOpenAIShard(req, 2, func(id string, elapsed time.Duration, _ time.Time) {
			if elapsed < 0 {
				t.Error("negative write duration")
			}
			writes <- id
		})
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		timing.response(resp, time.Now())
		require.NoError(t, resp.Body.Close())
		var id string
		select {
		case id = <-writes:
		case <-time.After(2 * time.Second):
			t.Fatal("missing HTTP/2 write callback")
		}
		require.Regexp(t, "^[0-9a-f]+$", id)
		if i > 0 {
			require.Equal(t, previous, id)
		}
		previous = id
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		core, logs := observer.New(zap.InfoLevel)
		timing.log(logger.IntoContext(t.Context(), zap.New(core)), c, 42, timing.dispatch, false)
		fields := logs.All()[0].ContextMap()
		require.Equal(t, id, fields["connection_id"])
		require.Equal(t, i > 0, fields["connection_reused"])
		require.Contains(t, fields, "connection_observed_ms")
		require.Equal(t, "HTTP/2.0", fields["upstream_protocol"])
		require.Equal(t, int32(2), fields["upstream_shard"])
		require.Equal(t, int64(len("request")), fields["wire_bytes"])
		compressed := req.Clone(req.Context())
		compressed.ContentLength = 3
		require.Equal(t, int64(len("request")), OpenAIOriginalRequestBytes(compressed))
	}
}

func TestOpenAIOutputTimingWriteBeforeHeaders(t *testing.T) {
	conn, peer := net.Pipe()
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	t.Cleanup(func() { require.NoError(t, peer.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	writes := 0
	req = TraceOpenAIShard(req, 1, func(string, time.Duration, time.Time) { writes++ })
	trace := httptrace.ContextClientTrace(req.Context())
	acquire := func() { trace.GotConn(httptrace.GotConnInfo{Conn: conn}) }
	write := func(err error) { trace.WroteRequest(httptrace.WroteRequestInfo{Err: err}) }
	acquire()
	write(nil)
	require.Equal(t, 1, writes)
	acquire()
	write(&net.OpError{Op: "write", Err: os.ErrDeadlineExceeded})
	require.Equal(t, 2, writes)
	acquire()
	write(&net.OpError{Op: "read", Err: os.ErrDeadlineExceeded})
	acquire()
	trace.GotFirstResponseByte()
	write(nil)
	acquire()
	cancel()
	write(&net.OpError{Op: "write", Err: os.ErrDeadlineExceeded})
	require.Equal(t, 2, writes)
}

func TestOpenAIOutputTimingTrace(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	core, logs := observer.New(zap.InfoLevel)
	ctx := logger.IntoContext(t.Context(), zap.New(core))
	start := time.Now()
	req, timing := traceOpenAIOutput(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), nil)
	trace := httptrace.ContextClientTrace(req.Context())
	trace.DNSStart(httptrace.DNSStartInfo{Host: "example.com"})
	trace.DNSDone(httptrace.DNSDoneInfo{})
	trace.ConnectStart("tcp", "example.com:443")
	trace.ConnectDone("tcp", "example.com:443", nil)
	trace.TLSHandshakeStart()
	trace.TLSHandshakeDone(tls.ConnectionState{}, nil)
	trace.GetConn("example.com:443")
	trace.GotConn(httptrace.GotConnInfo{Reused: true})
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	trace.GotFirstResponseByte()
	timing.response(&http.Response{StatusCode: 503}, time.Now())
	c.Set(OpenAIScheduleDecisionKey, OpenAIAccountScheduleDecision{Layer: "session_sticky", StickySessionHit: true})
	timing.log(ctx, c, 42, start, false)
	require.Empty(t, logs.FilterMessage("openai.first_visible_output").All())
	entries := logs.FilterMessage("openai.stream_without_visible_flush").All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	require.Equal(t, "session_sticky", fields["schedule_layer"])
	require.Equal(t, true, fields["sticky_session_hit"])
	require.Equal(t, true, fields["connection_reused"])
	require.Contains(t, fields, "pre_connection_ms")
	require.Contains(t, fields, "connection_ms")
	require.Contains(t, fields, "dns_ms")
	require.Contains(t, fields, "tcp_ms")
	require.Contains(t, fields, "tls_ms")
	require.Contains(t, fields, "write_request_ms")
	require.Contains(t, fields, "written_to_first_byte_ms")
	require.Contains(t, fields, "upstream_ttft_ms")
}

func TestOpenAIOutputTimingAdminUsage(t *testing.T) {
	start := time.Now()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set(OpenAIHandlerStartKey, start)
	timing := &openAIOutputTiming{
		status: 200, dispatch: start.Add(100 * time.Millisecond), headersAt: start.Add(5 * time.Second),
		visibleAt: start.Add(5584 * time.Millisecond), flushedAt: start.Add(5586 * time.Millisecond),
	}
	conn := &openAIConnSample{acquired: start.Add(200 * time.Millisecond)}
	timing.conn.Store(conn)
	write := start.Add(264 * time.Millisecond)
	conn.written.Store(&write)
	require.Nil(t, timing.streamTiming(c))
	conn.firstByte.Store(&start)
	require.Nil(t, timing.streamTiming(c))
	first := start.Add(4883 * time.Millisecond)
	conn.firstByte.Store(&first)
	require.Nil(t, timing.streamTiming(c).HeadersToReasoningMs)
	timing.events.first = timing.headersAt
	timing.events.reasoning = timing.headersAt.Add(23 * time.Millisecond)
	c.Set(openAIRelayCacheDecision, "injected")
	got := timing.streamTiming(c)
	firstSSE, reasoning := int64(0), int64(23)
	require.Equal(t, &OpenAIStreamTiming{
		WriteRequestMs: 64, WrittenToFirstByteMs: 4619, HandlerToFlushMs: 5586,
		HeadersToFirstSSEMs: &firstSSE, HeadersToReasoningMs: &reasoning,
		HeadersToVisibleMs: 584, VisibleToFlushMs: 2, CacheKeyDecision: "injected",
	}, got)
	timing.cacheKeyRejected = true
	c.Set(openAIRelayCacheDecision, "preserved")
	require.Equal(t, "rejected", timing.streamTiming(c).CacheKeyDecision)

	repo := &openAIRecordUsageLogRepoStub{inserted: true}
	billing := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
	svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(repo, billing, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	err := svc.RecordUsage(t.Context(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{RequestID: "test-stream", Stream: true, Model: "gpt-5.1", streamTiming: got},
		APIKey: &APIKey{ID: 10, Group: &Group{RateMultiplier: 1}}, User: &User{ID: 20}, Account: &Account{ID: 30, Type: AccountTypeAPIKey},
	})
	require.NoError(t, err)
	require.NotNil(t, repo.lastLog)
	row := *repo.lastLog
	require.Zero(t, row.CreatedAt.Nanosecond()%1000)
	row.CreatedAt = row.CreatedAt.Round(time.Microsecond).UTC()
	require.Equal(t, got, row.RecentStreamTiming())
	row.APIKeyID++
	require.Nil(t, row.RecentStreamTiming())
	row.APIKeyID--
	row.CreatedAt = row.CreatedAt.Add(time.Microsecond)
	require.Nil(t, row.RecentStreamTiming())
}

func TestOpenAITTFTExpiresIndependently(t *testing.T) {
	stats := newOpenAIAccountRuntimeStats()
	slow, fast := 65000, 850
	stats.report(178, false, &slow)
	stat := stats.loadOrCreate(178)
	stat.ttft.Store(&openAITTFTSample{observed: time.Now().Add(-openAITTFTSampleTTL), ms: float64(slow), lastMs: float64(slow)})
	rate, sample := stats.snapshot(178)
	require.Zero(t, sample.ms)
	require.Positive(t, rate)
	stats.report(178, true, &fast)
	_, sample = stats.snapshot(178)
	require.Zero(t, sample.previousMs)
	require.Equal(t, float64(fast), sample.ms)
}

type conditionalOpenAICache struct {
	schedulerTestGatewayCache
	mu sync.Mutex
}

func (c *conditionalOpenAICache) CompareAndBindSessionAccountID(_ context.Context, _ int64, key string, id int64, _ []int64, _ time.Duration) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if current := c.sessionBindings[key]; current != 0 && current != id {
		return false, nil
	}
	c.sessionBindings[key] = id
	return true, nil
}

func TestOpenAIStickyConcurrentAdmissionAndFailure(t *testing.T) {
	cache := &conditionalOpenAICache{}
	cache.sessionBindings = make(map[string]int64)
	svc := &OpenAIGatewayService{cache: cache, cfg: &config.Config{}}
	svc.cfg.Gateway.OpenAIWS.SessionHashDualWriteOld = true
	ctx := withOpenAILegacySessionHash(t.Context(), "old")
	var wg sync.WaitGroup
	for id := int64(1); id <= 32; id++ {
		wg.Go(func() {
			if err := svc.BindStickySessionAfterProfitAdmission(ctx, nil, "thread", id); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	owner := cache.sessionBindings["openai:thread"]
	require.Positive(t, owner)
	require.Equal(t, owner, cache.sessionBindings["openai:old"])
	for _, failure := range []*UpstreamFailoverError{
		{StatusCode: 400, ResponseBody: []byte(`{"error":{"code":"model_not_found"}}`)},
		{StatusCode: 404, ResponseBody: []byte(`{"error":{"code":"unsupported_endpoint"}}`)},
		{StatusCode: 401, ResponseBody: []byte(`{"error":{"code":"model_not_found"}}`)},
		{StatusCode: 503, RequestScopedTransient: true},
		{StatusCode: 500, Scope: GatewayFailureScopeRequest},
		{StatusCode: 400, Stage: GatewayFailureStageRequestCompatibility},
	} {
		require.True(t, skipOpenAIHealthFailure(failure))
		svc.ReleaseOpenAIFailedBinding(ctx, nil, "thread", owner, failure)
		require.NoError(t, svc.bindOpenAIStickySessionDuringSelection(ctx, nil, "thread", 99))
		require.Equal(t, owner, cache.sessionBindings["openai:thread"])
	}
	require.True(t, skipOpenAIHealthFailure(context.Canceled))
	failure := &UpstreamFailoverError{StatusCode: 401, Scope: GatewayFailureScopeAccount, Stage: GatewayFailureStageAccountAuth}
	require.False(t, skipOpenAIHealthFailure(failure))
	svc.ReleaseOpenAIFailedBinding(ctx, nil, "thread", owner, failure)
	require.NoError(t, svc.bindOpenAIStickySessionDuringSelection(ctx, nil, "thread", 99))
	svc.ReleaseOpenAIFailedBinding(ctx, nil, "thread", owner, failure)
	require.Equal(t, int64(99), cache.sessionBindings["openai:thread"])
	require.Equal(t, int64(99), cache.sessionBindings["openai:old"])
}
