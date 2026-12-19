package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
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
	svc.cfg.Gateway.OpenAIRelaySessionHosts = []string{"EXAMPLE.COM"}
	hdr, wire := build(1, body, false)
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
	require.Equal(t, explicit, wire)
	hdr, wire = build(1, body, true)
	require.Equal(t, body, wire)
	require.Equal(t, id, hdr.Get("session_id"))
	_, wire = build(0, body, false)
	require.Equal(t, body, wire)
	c.Request.URL.Path = "/v1/responses/compact"
	_, wire = build(1, body, false)
	require.Equal(t, body, wire)
}

func TestOpenAIRelaySessionPrefix(t *testing.T) {
	first := []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":"one"}]}`)
	later := []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":"one"},{"role":"user","content":"two"}]}`)
	_, a := prepareOpenAIRelaySession(10, "", first, false)
	_, b := prepareOpenAIRelaySession(10, "", later, false)
	require.NotEmpty(t, a)
	require.Equal(t, a, b)
	_, other := prepareOpenAIRelaySession(11, "", later, false)
	require.NotEqual(t, a, other)
	_, unsupported := prepareOpenAIRelaySession(10, "thread", []byte(`{"model":"gpt-4o"}`), false)
	require.Empty(t, unsupported)
}

func TestOpenAIOutputTimingWithoutCacheProbe(t *testing.T) {
	t.Setenv(cacheDiagnosticAccountEnv, "")
	for _, pass := range []bool{false, true} {
		core, logs := observer.New(zap.InfoLevel)
		ctx := logger.IntoContext(context.Background(), zap.New(core))
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Set("api_key", &APIKey{ID: 1})
		SetOpsLatencyMs(c, OpenAIAccountSlotMsKey, 37)
		account := &Account{ID: 184, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Credentials: map[string]any{"api_key": "test", "base_url": "https://example.com/v1"}, Extra: map[string]any{"openai_passthrough": pass, "openai_responses_supported": true}}
		data := ": heartbeat\n\n" + `data: {"type":"response.output_text.delta","delta":"private"}` + "\n\n" + `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n"
		upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data))}}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
		result, err := svc.Forward(ctx, c, account, []byte(`{"model":"gpt-5.4","input":"test","stream":true}`))
		require.NoError(t, err)
		require.NotNil(t, result.firstVisibleMs)
		require.Positive(t, *result.SchedulingTTFTMs())
		require.Equal(t, 10, result.Usage.InputTokens)
		entries := logs.FilterMessage("openai.first_visible_output").All()
		require.Len(t, entries, 1)
		fields := entries[0].ContextMap()
		require.Equal(t, pass, fields["passthrough"])
		require.Equal(t, int64(37), fields["account_slot_ms"])
		require.Contains(t, fields, "visible_to_flush_ms")
		require.NotContains(t, fields, "connection_reused")
	}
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

func TestOpenAIOutputTimingTrace(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	core, logs := observer.New(zap.InfoLevel)
	ctx := logger.IntoContext(t.Context(), zap.New(core))
	start := time.Now()
	req, timing := traceOpenAIOutput(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), nil)
	trace := httptrace.ContextClientTrace(req.Context())
	trace.GetConn("example.com:443")
	trace.GotConn(httptrace.GotConnInfo{Reused: true})
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	trace.GotFirstResponseByte()
	timing.response(&http.Response{StatusCode: 503}, time.Now())
	timing.log(ctx, c, 42, start, false)
	require.Empty(t, logs.FilterMessage("openai.first_visible_output").All())
	entries := logs.FilterMessage("openai.stream_without_visible_flush").All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	require.Equal(t, true, fields["connection_reused"])
	require.Contains(t, fields, "pre_connection_ms")
	require.Contains(t, fields, "connection_ms")
	require.Contains(t, fields, "write_request_ms")
	require.Contains(t, fields, "written_to_first_byte_ms")
}

func TestOpenAITTFTExpiresIndependently(t *testing.T) {
	stats := newOpenAIAccountRuntimeStats()
	slow, fast := 65000, 850
	stats.report(178, false, &slow)
	stat := stats.loadOrCreate(178)
	stat.ttft.Store(&openAITTFTSample{observed: time.Now().Add(-openAITTFTSampleTTL), ms: float64(slow)})
	rate, _, ok := stats.snapshot(178)
	require.False(t, ok)
	require.Positive(t, rate)
	stats.report(178, true, &fast)
	_, ms, ok := stats.snapshot(178)
	require.True(t, ok)
	require.Equal(t, float64(fast), ms)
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
