package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestOpenAICacheForwardSchemaPreservesPrefix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv(cacheDiagnosticAccountEnv, "42")
	timeSeed := time.Now().String()
	core, logs := observer.New(zap.InfoLevel)
	ctx := logger.IntoContext(context.Background(), zap.New(core))
	account := &Account{ID: 42, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://example.com"}, Extra: map[string]any{"openai_responses_supported": true}}
	const common = `{"model":"gpt-6.3-astra","instructions":"stable","prompt_cache_key":"test-key","prompt_cache_options":{"enabled":true},"tools":[{"type":"function","name":"demo","parameters":{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"number"}}}}],"input":[{"type":"message","role":"user","content":"first","prompt_cache_breakpoint":{"type":"message_end"}}`
	for i, tail := range []string{
		`]}`,
		`,{"type":"message","role":"user","content":"next"}],"text":{"format":{"type":"json_schema","name":"answer","schema":{"type":"object","minProperties":1}}}}`,
		`],"response_format":{"type":"json_schema","json_schema":{"name":"answer","schema":{"type":"object","minProperties":1}}}}`,
	} {
		body := []byte(common + tail)
		response := `{"usage":{"input_tokens":12000,"input_tokens_details":{"cached_tokens":10000},"output_tokens":10}}`
		contentType := "application/json"
		cached := 10000
		if i == 1 {
			body = []byte(strings.Replace(string(body), `"model":`, `"stream":true,"model":`, 1))
			contentType = "text/event-stream"
			cached = 3000
			response = `data: {"type":"response.output_text.delta","delta":"private-output"}` + "\n\n" +
				`data: {"type":"response.completed","response":{"id":"resp_example","status":"completed","usage":{"input_tokens":12500,"input_tokens_details":{"cached_tokens":3000},"output_tokens":10}}}` + "\n\n"
		}
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: 200, Header: http.Header{"Content-Type": {contentType}},
			Body: io.NopCloser(strings.NewReader(response)),
		}}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Request.Header.Set("User-Agent", "Codex Desktop/1.0")
		c.Request.Header.Set("Session_id", "test-thread-"+t.Name()+timeSeed)
		c.Set("api_key", &APIKey{ID: 11})
		SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
		SetOpsLatencyMs(c, OpsAuthLatencyMsKey, 17)
		SetOpsLatencyMs(c, OpsRoutingLatencyMsKey, 23)
		result, err := svc.Forward(ctx, c, account, body)
		require.NoError(t, err)
		require.Equal(t, cached, result.Usage.CacheReadInputTokens)
		out := upstream.lastBody
		for _, path := range []string{"text.format.schema", "response_format.json_schema.schema"} {
			if gjson.GetBytes(body, path).Exists() {
				require.JSONEq(t, `{"type":"object"}`, gjson.GetBytes(out, path).Raw)
			}
		}
		for _, path := range []string{"tools", "input", "instructions", "prompt_cache_key", "prompt_cache_options"} {
			require.Equal(t, gjson.GetBytes(body, path).Raw, gjson.GetBytes(out, path).Raw, path)
		}
	}
	timings := logs.FilterMessage("openai.first_visible_output").All()
	require.Len(t, timings, 1)
	timing := timings[0].ContextMap()
	require.Equal(t, true, timing["inbound_cache_key_present"])
	require.Equal(t, true, timing["cache_probe_active"])
	require.Contains(t, timing, "headers_to_text_ms")
	require.NotContains(t, timing, "headers_to_tool_ms")
	require.Equal(t, int64(17), timing["auth_ms"])
	require.Equal(t, int64(23), timing["routing_ms"])
	require.Equal(t, int64(0), timing["prior_attempts_ms"])
	require.NotContains(t, timing, "connection_reused", "mock transport has no connection trace")
	for _, key := range []string{"prepare_ms", "headers_ms", "headers_to_visible_ms", "visible_to_flush_ms", "forward_to_flush_ms"} {
		require.GreaterOrEqual(t, timing[key], int64(0), key)
	}
	timingJSON, err := json.Marshal(timing)
	require.NoError(t, err)
	for _, secret := range []string{"private-output", "test-key", "test-thread", "demo", "first message", "stable"} {
		require.NotContains(t, string(timingJSON), secret)
	}
	drops := logs.FilterMessage("openai.cache_read_drop").All()
	require.Len(t, drops, 1)
	fields := drops[0].ContextMap()
	for _, field := range []string{"client_changes", "upstream_request_changes", "gateway_edits"} {
		require.Equal(t, []any{"output_format"}, fields[field], field)
	}
	encoded, err := json.Marshal(fields)
	require.NoError(t, err)
	for _, secret := range []string{"test-key", "test-thread", "demo", "first", "stable"} {
		require.NotContains(t, string(encoded), secret)
	}
}

func BenchmarkOpenAICacheFingerprintLargeInput(b *testing.B) {
	item := `{"role":"user","content":"` + strings.Repeat("a", 1024) + `"}`
	body := []byte(`{"model":"example","input":[` + strings.Repeat(item+",", 399) + item + `],"tools":[]}`)
	prior, _ := fingerprintCacheRequest(body, cacheFingerprint{})
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		fingerprintCacheRequest(body, prior)
	}
}

func TestOpenAICacheFingerprintChanges(t *testing.T) {
	const body = `{"prompt_cache_key":"one","tools":[{"name":"demo"}],"instructions":"system","input":[{"content":"first","prompt_cache_breakpoint":{"type":"message_end"}}]}`
	old, _ := fingerprintCacheRequest([]byte(body), cacheFingerprint{})
	for _, tc := range []struct {
		from, to string
		want     []string
	}{
		{`}]}`, `},{"content":"second"}]}`, nil},
		{"first", "edited", []string{"input"}},
		{"message_end", "message_start", []string{"breakpoints", "input"}},
		{"one", "two", []string{"prompt_cache_key"}},
		{"demo", "other", []string{"tools"}},
		{"system", "new", []string{"instructions"}},
	} {
		next, changed := fingerprintCacheRequest([]byte(strings.Replace(body, tc.from, tc.to, 1)), old)
		require.Equal(t, tc.want, next.changes(old, changed), tc.from)
	}
}

func TestOpenAICacheDiagnosticIsolation(t *testing.T) {
	h := cacheDiagnosticHistory{entries: make(map[cacheDiagnosticScope]cacheDiagnosticSample)}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("Session_id", "one")
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	account := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	key := &APIKey{ID: 1}
	c.Set("api_key", key)
	begin := func() *cacheDiagnostic { return h.begin(c, account, []byte(`{"model":"gpt-6.3-astra","input":[]}`)) }
	t.Setenv(cacheDiagnosticAccountEnv, "")
	require.Nil(t, begin())
	t.Setenv(cacheDiagnosticAccountEnv, "43")
	require.Nil(t, begin())
	t.Setenv(cacheDiagnosticAccountEnv, "42")
	first := begin()
	require.NotNil(t, first)
	high := &OpenAIUsage{InputTokens: 20000, CacheReadInputTokens: 18000}
	low := &OpenAIUsage{InputTokens: 21000, CacheReadInputTokens: 3000}
	require.False(t, h.record(first, high))
	require.Nil(t, first.readDrop)
	key.ID = 2
	require.False(t, h.record(begin(), low))
	key.ID = 1
	c.Request.Header.Set("Session_id", "two")
	require.False(t, h.record(begin(), low))
	c.Request.Header.Set("Session_id", "one")
	stale, newer := begin(), begin()
	// All three requests start in the same tick. Only the latest may
	// update the baseline, even if the older stream finishes last.
	stale.current.started = first.current.started
	newer.current.started = first.current.started
	require.True(t, h.record(newer, low))
	require.True(t, *newer.readDrop)
	require.False(t, h.record(stale, high))
	require.Nil(t, stale.readDrop)
	require.Equal(t, 3000, begin().prior.cached)
	later := begin()
	later.current.started = newer.current.started.Add(time.Minute)
	require.False(t, h.record(later, high))
	require.False(t, *later.readDrop)
	expired := begin()
	expired.current.started = later.current.started.Add(6 * time.Minute)
	require.False(t, h.record(expired, low))
	require.Nil(t, expired.readDrop)
}
