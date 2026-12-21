package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestHTTPContinuationForward(t *testing.T) {
	for _, mode := range []string{"success", "unsupported", "sse_error", "changed", "edited_reply", "owner", "api_key", "settings", "disabled", "account", "session", "tools", "explicit", "third_turn"} {
		t.Run(mode, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			defer svc.httpContinuations.Close()
			if mode != "disabled" {
				svc.cfg.Gateway.OpenAIHTTPContinuationTargets = []string{"example.com/gpt-6.3-astra"}
			}
			tuning := svc.cfg.GatewayDefaults()
			tuning.IncrementalEnabled = mode != "disabled"
			if mode != "disabled" {
				tuning.IncrementalTargets = []string{"example.com/gpt-6.3-astra"}
			}
			svc.cfg.PublishTuning(tuning)
			account := &Account{ID: 156, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Credentials: map[string]any{"api_key": "test", "base_url": "https://example.com/v1"}, Extra: map[string]any{"openai_responses_supported": true}}
			session := "probe"
			owner := int64(2)
			keyID := int64(1)
			input := []map[string]string{{"role": "user", "content": strings.Repeat("history", 1024)}}
			if mode == "success" {
				input[0]["content"] = strings.Repeat("abcdefgh", 720000)
			}
			req := map[string]any{"model": "gpt-6.3-astra", "stream": true, "store": false}
			turn := func(id string) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				c.Set("api_key", &APIKey{ID: keyID})
				SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
				SetOpenAIHTTPResponseOwner(c, owner, keyID)
				c.Request.Header.Set("session-id", session)
				data := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" + `data: {"type":"response.completed","response":{"id":"` + id + `","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n"
				upstream.resp = &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data))}
				req["input"] = input
				body, err := json.Marshal(req)
				require.NoError(t, err)
				result, err := svc.Forward(t.Context(), c, account, body)
				require.NoError(t, err)
				require.Equal(t, id, result.ResponseID)
				if mode == "success" && id == "resp_second" {
					require.Greater(t, len(body), 5760000)
					require.Less(t, len(upstream.lastBody), 256)
					t.Logf("full_json_bytes=%d incremental_json_bytes=%d", len(body), len(upstream.lastBody))
				}
				require.True(t, rec.Flushed)
				require.NotContains(t, rec.Body.String(), "previous_response_not_found")
			}
			turn("resp_first")
			input = append(input, map[string]string{"role": "assistant", "content": "ok"}, map[string]string{"role": "user", "content": "next"})
			switch mode {
			case "unsupported":
				upstream.responses = []*http.Response{{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"previous_response_not_found"}}`))}}
			case "sse_error":
				upstream.responses = []*http.Response{{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(`data: {"type":"error","code":"previous_response_not_found"}` + "\n\n"))}}
			case "changed":
				input[0]["content"] += "x"
			case "edited_reply":
				input[1]["content"] = "different reply"
			case "api_key":
				keyID++
			case "settings":
				req["instructions"] = "changed instructions"
			case "owner":
				owner++
			case "account":
				account.ID++
			case "session":
				session = "other"
			case "tools":
				req["tools"] = []any{}
			case "explicit":
				req["previous_response_id"] = "resp_custom"
			}
			turn("resp_second")
			expected := ""
			switch mode {
			case "success", "third_turn", "unsupported", "sse_error":
				expected = "resp_first"
			case "explicit":
				expected = "resp_custom"
			}
			require.Equal(t, expected, gjson.GetBytes(upstream.bodies[1], "previous_response_id").Str)
			if expected == "resp_first" {
				require.Equal(t, int64(1), gjson.GetBytes(upstream.bodies[1], "input.#").Int())
			}
			if mode == "unsupported" || mode == "sse_error" {
				require.Equal(t, uint64(1), svc.continuationStats.fallbacks)
				require.Zero(t, svc.continuationStats.successes)
				require.Len(t, upstream.bodies, 3)
				require.False(t, gjson.GetBytes(upstream.lastBody, "previous_response_id").Exists())
			}
			if mode == "third_turn" {
				input = append(input, map[string]string{"role": "assistant", "content": "ok"}, map[string]string{"role": "user", "content": "last"})
				turn("resp_third")
				require.Equal(t, uint64(2), svc.continuationStats.attempts)
				require.Equal(t, uint64(2), svc.continuationStats.successes)
				require.Equal(t, "resp_second", gjson.GetBytes(upstream.lastBody, "previous_response_id").Str)
			} else if mode != "success" {
				require.Equal(t, int64(3), gjson.GetBytes(upstream.lastBody, "input.#").Int())
			}
		})
	}
}

func TestRecentOpenAIOverload(t *testing.T) {
	defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
	svc := &OpenAIGatewayService{cfg: &config.Config{}, rateLimitService: newOpenAIAdvancedSchedulerRateLimitService("true")}
	scheduler, ok := svc.getOpenAIAccountScheduler(t.Context()).(*defaultOpenAIAccountScheduler)
	require.True(t, ok)
	cfg := openAIStickyEscapeConfig{enabled: true, errorRate: 1}
	stat := scheduler.stats.loadOrCreate(4)
	account := &Account{ID: 4, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	failure := &UpstreamFailoverError{StatusCode: 400, RequestScopedTransient: true, ResponseBody: []byte(`{"error":{"code":"invalid_request_error"}}`)}
	svc.ReportOpenAIAccountScheduleResult(account, "model", false, nil, failure)
	require.False(t, scheduler.stats.recentlyOverloaded(4))
	failure.ResponseBody = []byte(`{"error":{"code":"server_is_overloaded"}}`)
	svc.ReportOpenAIAccountScheduleResult(account, "model", false, nil, failure)
	require.False(t, scheduler.stats.recentlyOverloaded(5))
	reason, _, _, escape := scheduler.shouldEscapeStickyAccount(4, cfg)
	require.True(t, escape)
	require.Equal(t, "recent_overload", reason)
	stat.lastOverloadAt.Store(time.Now().Add(-time.Minute).UnixNano())
	_, _, _, escape = scheduler.shouldEscapeStickyAccount(4, cfg)
	require.False(t, escape)
}
