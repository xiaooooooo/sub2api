package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSPromptCacheTurnPolicyOverridesAndInheritsFields(t *testing.T) {
	for _, withPreviousResponseID := range []bool{false, true} {
		name := "without_previous_response_id"
		if withPreviousResponseID {
			name = "with_previous_response_id"
		}
		t.Run(name, func(t *testing.T) {
			first := []byte(`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":"A","prompt_cache_retention":"24h","input":"first"}`)
			ctx := withOpenAIWSPromptCacheState(promptTestContext(&promptRouter{}, string(first), 7, "ws-policy"))
			account := promptTestAccount(1, "domain-a")

			apply := func(raw string) []byte {
				frame := []byte(raw)
				turnCtx := openAIWSPromptCacheTurnContext(ctx, frame)
				return preparePrompt(turnCtx, &account, frame, "openai")
			}
			assertPolicy := func(body []byte, keyRaw, retentionRaw string) {
				require.Equal(t, keyRaw, gjson.GetBytes(body, "prompt_cache_key").Raw)
				require.Equal(t, retentionRaw, gjson.GetBytes(body, "prompt_cache_retention").Raw)
			}

			assertPolicy(apply(string(first)), `"A"`, `"24h"`)
			assertPolicy(apply(`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":"B","input":"second"}`), `"B"`, `"24h"`)

			retentionFrame := `{"type":"response.create","model":"gpt-5.1","prompt_cache_retention":"in_memory","input":"third"}`
			missingFrame := `{"type":"response.create","model":"gpt-5.1","input":"fourth"}`
			if withPreviousResponseID {
				retentionFrame = `{"type":"response.create","model":"gpt-5.1","previous_response_id":"resp_previous","prompt_cache_retention":"in_memory","input":"third"}`
				missingFrame = `{"type":"response.create","model":"gpt-5.1","previous_response_id":"resp_previous","input":"fourth"}`
			}
			assertPolicy(apply(retentionFrame), `"B"`, `"in_memory"`)
			assertPolicy(apply(missingFrame), `"B"`, `"in_memory"`)

			assertPolicy(apply(`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":null,"input":"null override"}`), "null", `"in_memory"`)
			assertPolicy(apply(`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":"","prompt_cache_retention":"","input":"empty override"}`), `""`, `""`)
			assertPolicy(apply(missingFrame), `"B"`, `"in_memory"`)
		})
	}
}

func TestProxyOpenAIWSHTTPBridgeTurnUsesCurrentPromptCacheKey(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const completed = `data: {"type":"response.completed","response":{"id":"resp_ws_cache","model":"gpt-5.1","status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}

`
	response := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(completed)),
		}
	}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{response(), response()}}
	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
		httpUpstream: upstream,
	}
	account := promptTestAccount(1, "domain-a")
	first := []byte(`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":"A","prompt_cache_retention":"24h","input":"first"}`)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	group := int64(24)
	end := (&promptRouter{}).begin(c, &APIKey{ID: 42, UserID: 7, GroupID: &group}, "gpt-5.1", first, promptTestConfig(), nil, nil)
	defer end()
	ctx := withOpenAIWSPromptCacheState(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)

	runTurn := func(raw []byte) {
		turnCtx := openAIWSPromptCacheTurnContext(ctx, raw)
		body := preparePrompt(turnCtx, &account, raw, "openai")
		_, err := svc.proxyOpenAIWSHTTPBridgeTurn(
			turnCtx, c, &account, "test-token", body, len(body),
			"gpt-5.1", "", "", "", "", 1, nil, func([]byte) error { return nil },
		)
		require.NoError(t, err)
	}

	runTurn(first)
	second := []byte(`{"type":"response.create","model":"gpt-5.1","previous_response_id":"resp_ws_cache","prompt_cache_key":"B","prompt_cache_retention":"in_memory","input":"second"}`)
	runTurn(second)

	require.Len(t, upstream.bodies, 2)
	require.Equal(t, `"A"`, gjson.GetBytes(upstream.bodies[0], "prompt_cache_key").Raw)
	require.Equal(t, `"24h"`, gjson.GetBytes(upstream.bodies[0], "prompt_cache_retention").Raw)
	require.Equal(t, `"B"`, gjson.GetBytes(upstream.bodies[1], "prompt_cache_key").Raw)
	require.Equal(t, `"in_memory"`, gjson.GetBytes(upstream.bodies[1], "prompt_cache_retention").Raw)
}

func TestProxyOpenAIWSHTTPBridgeTurnKeepsAutomaticPromptCacheMetrics(t *testing.T) {
	const completed = `data: {"type":"response.completed","response":{"id":"resp_ws_auto_cache","model":"gpt-5.1","status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}

`
	response := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(completed)),
		}
	}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{response(), response()}}
	cfg := promptTestConfig()
	cfg.Gateway.MaxLineSize = defaultMaxLineSize
	svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream}
	account := promptTestAccount(1, "domain-a")
	first := []byte(`{"type":"response.create","model":"gpt-5.1","instructions":"` + strings.Repeat("stable prefix ", 300) + `","input":"first"}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	group := int64(24)
	apiKey := &APIKey{ID: 42, UserID: 7, GroupID: &group}
	c.Set("api_key", apiKey)
	defer svc.BeginPromptCache(c, apiKey, "gpt-5.1", first)()
	ctx := withOpenAIWSPromptCacheState(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)

	for turn := 1; turn <= 2; turn++ {
		turnCtx := openAIWSPromptCacheTurnContext(ctx, first)
		body := preparePrompt(turnCtx, &account, first, "openai")
		require.True(t, promptFrom(ctx).promptMetricsSnapshot().AutoPromptCacheKey)
		result, err := svc.proxyOpenAIWSHTTPBridgeTurn(
			turnCtx, c, &account, "test-token", body, len(body),
			"gpt-5.1", "", "", "", "", turn, nil, func([]byte) error { return nil },
		)
		require.NoError(t, err)
		FinishPromptAttempt(turnCtx, &account, result, err)
		require.NotNil(t, result.PromptCache)
		require.True(t, result.PromptCache.AutoPromptCacheKey, "turn %d must retain the ingress automatic-key metric", turn)
	}
	require.Len(t, upstream.bodies, 2)
	for _, body := range upstream.bodies {
		require.Equal(t, promptFrom(ctx).hint, gjson.GetBytes(body, "prompt_cache_key").String())
	}
}

func TestProxyOpenAIWSHTTPBridgeTurnRetriesRejectedAutomaticPromptCacheKey(t *testing.T) {
	const completed = `data: {"type":"response.completed","response":{"id":"resp_ws_auto_retry","model":"gpt-5.1","status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}

`
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				newOpenAIRejectedFieldTestResponse(status, `{"error":{"code":"unsupported_parameter","param":"prompt_cache_key"}}`),
			}}
			for i := 0; i < 4; i++ {
				upstream.responses = append(upstream.responses, &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(completed)),
				})
			}
			cfg := promptTestConfig()
			cfg.Gateway.MaxLineSize = defaultMaxLineSize
			cfg.GatewayPauses = &config.GatewayPauses{}
			svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream}
			account := promptTestAccount(1, "domain-a")
			first := []byte(`{"type":"response.create","model":"gpt-5.1","instructions":"` + strings.Repeat("stable prefix ", 300) + `","input":"first"}`)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			group := int64(24)
			apiKey := &APIKey{ID: 42, UserID: 7, GroupID: &group}
			c.Set("api_key", apiKey)
			defer svc.BeginPromptCache(c, apiKey, "gpt-5.1", first)()
			ctx := withOpenAIWSPromptCacheState(c.Request.Context())
			c.Request = c.Request.WithContext(ctx)
			runTurn := func(raw []byte, turn int, autoPrepared bool) {
				t.Helper()
				turnCtx := openAIWSPromptCacheTurnContext(ctx, raw)
				body := preparePrompt(turnCtx, &account, raw, "openai")
				require.Equal(t, autoPrepared, promptFrom(ctx).promptMetricsSnapshot().AutoPromptCacheKey)
				result, err := svc.proxyOpenAIWSHTTPBridgeTurn(
					turnCtx, c, &account, "test-token", body, len(body),
					"gpt-5.1", "", "", "", "", turn, nil, func([]byte) error { return nil },
				)
				require.NoError(t, err)
				FinishPromptAttempt(turnCtx, &account, result, err)
				require.NotNil(t, result.PromptCache)
				require.False(t, result.PromptCache.AutoPromptCacheKey)
			}

			runTurn(first, 1, true)
			require.Len(t, upstream.bodies, 2)
			require.Equal(t, promptFrom(ctx).hint, gjson.GetBytes(upstream.bodies[0], "prompt_cache_key").String())
			require.False(t, gjson.GetBytes(upstream.bodies[1], "prompt_cache_key").Exists(), "the rejected automatic key must be absent from the retry wire body")
			require.Len(t, cfg.GatewayPauses.Snapshot(), 1)

			runTurn(first, 2, true)
			require.Len(t, upstream.bodies, 3)
			require.False(t, gjson.GetBytes(upstream.bodies[2], "prompt_cache_key").Exists(), "a later turn must honor the target pause after ingress prepares it")

			// An explicit key keeps its source even when its value matches the automatic key.
			explicit := []byte(fmt.Sprintf(`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":%q,"input":"explicit"}`, promptFrom(ctx).hint))
			runTurn(explicit, 3, false)
			runTurn([]byte(`{"type":"response.create","model":"gpt-5.1","input":"inherit explicit"}`), 4, false)
			require.Len(t, upstream.bodies, 5)
			for _, body := range upstream.bodies[3:] {
				require.Equal(t, promptFrom(ctx).hint, gjson.GetBytes(body, "prompt_cache_key").String())
			}
		})
	}
}

func TestOpenAIWSPromptCachePolicyReachesUpstreamAcrossTurns(t *testing.T) {
	gin.SetMode(gin.TestMode)
	turns := []struct {
		payload      string
		keyRaw       string
		retentionRaw string
	}{
		{`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":"A","prompt_cache_retention":"24h","input":"first"}`, `"A"`, `"24h"`},
		{`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":"B","input":"second"}`, `"B"`, `"24h"`},
		{`{"type":"response.create","model":"gpt-5.1","prompt_cache_retention":"in_memory","input":"third"}`, `"B"`, `"in_memory"`},
		{`{"type":"response.create","model":"gpt-5.1","input":"fourth"}`, `"B"`, `"in_memory"`},
		{`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":null,"prompt_cache_retention":null,"input":"null override"}`, `null`, `null`},
		{`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":"","prompt_cache_retention":"","input":"empty override"}`, `""`, `""`},
		{`{"type":"response.create","model":"gpt-5.1","input":"restore remembered values"}`, `"B"`, `"in_memory"`},
	}
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			cfg := passthroughLifecycleConfig()
			cfg.PromptCache = promptTestConfig().PromptCache
			cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
			cfg.Gateway.OpenAIWS.IngressInterTurnIdleTimeoutSeconds = 3
			upstream := newStagedPassthroughConn()
			svc := newPassthroughLifecycleService(cfg, upstream)
			account := passthroughLifecycleAccount()
			account.Extra["openai_apikey_responses_websockets_v2_mode"] = mode
			if mode == OpenAIWSIngressModeCtxPool {
				cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
				cfg.Gateway.OpenAIWS.MinIdlePerAccount = 0
				cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
				cfg.Gateway.OpenAIWS.QueueLimitPerConn = 8
				pool := newOpenAIWSConnPool(cfg)
				pool.setClientDialerForTest(&stagedPassthroughDialer{conn: upstream})
				defer pool.Close()
				svc.openaiWSPool = pool
			}
			controlCtx, cancelControl := context.WithCancelCause(context.Background())
			defer cancelControl(context.Canceled)
			serverErr := make(chan error, 1)
			turnErr := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := coderws.Accept(w, r, &coderws.AcceptOptions{CompressionMode: coderws.CompressionContextTakeover})
				if err != nil {
					serverErr <- err
					return
				}
				defer func() { _ = conn.CloseNow() }()
				_, firstMessage, err := ReadOpenAIWSClientMessage(controlCtx, conn, 3*time.Second, coderws.StatusPolicyViolation, "missing first frame")
				if err != nil {
					serverErr <- err
					return
				}
				ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ginCtx.Request = r.Clone(controlCtx)
				group := int64(24)
				apiKey := &APIKey{ID: 42, UserID: 7, GroupID: &group}
				ginCtx.Set("api_key", apiKey)
				defer svc.BeginPromptCache(ginCtx, apiKey, "gpt-5.1", firstMessage)()
				hooks := &OpenAIWSIngressHooks{AfterTurn: func(_ int, _ *OpenAIForwardResult, err error) {
					turnErr <- err
				}}
				serverErr <- svc.ProxyResponsesWebSocketFromClient(ginCtx.Request.Context(), ginCtx, conn, account, "sk-test", firstMessage, hooks)
			}))
			defer server.Close()
			client := dialPassthroughLifecycleClientWithPayload(t, server, turns[0].payload)
			defer func() { _ = client.CloseNow() }()
			for i, turn := range turns {
				if i > 0 {
					writeCtx, cancelWrite := context.WithTimeout(context.Background(), 3*time.Second)
					err := client.Write(writeCtx, coderws.MessageText, []byte(turn.payload))
					cancelWrite()
					require.NoError(t, err)
				}
				body := requirePassthroughUpstreamWrite(t, upstream, 3*time.Second)
				require.Equal(t, turn.keyRaw, gjson.GetBytes(body, "prompt_cache_key").Raw, "turn %d key", i+1)
				require.Equal(t, turn.retentionRaw, gjson.GetBytes(body, "prompt_cache_retention").Raw, "turn %d retention", i+1)
				upstream.Send(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_cache_turn_%d","model":"gpt-5.1","usage":{"input_tokens":1,"output_tokens":1}}}`, i+1))
				completed, err := readPassthroughLifecycleFrame(t, client, 3*time.Second)
				require.NoError(t, err)
				require.Equal(t, "response.completed", gjson.GetBytes(completed, "type").String())
				select {
				case err := <-turnErr:
					require.NoError(t, err)
				case <-time.After(3 * time.Second):
					t.Fatal("completed turn did not finish its lifecycle")
				}
			}
			require.NoError(t, client.Close(coderws.StatusNormalClosure, "done"))
			select {
			case err := <-serverErr:
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("prompt cache websocket session did not exit")
			}
		})
	}
}
