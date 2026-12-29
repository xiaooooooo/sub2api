package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type promptColdStartTestStore struct {
	mu    sync.Mutex
	owner string
}

type promptBindingCASStore struct {
	mu    sync.Mutex
	calls int
}

func (s *promptBindingCASStore) PromptBinding(_ context.Context, _, _, replacement string, _ time.Duration) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return replacement, nil
}

func (s *promptColdStartTestStore) PromptBinding(context.Context, string, string, string, time.Duration) (string, error) {
	return "", nil
}

func (s *promptColdStartTestStore) PromptFailure(context.Context, string, int64, bool, []int64, int, time.Duration) (bool, error) {
	return false, nil
}

func (s *promptColdStartTestStore) AcquirePromptColdStart(_ context.Context, _ string, owner string, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner != "" {
		return false, nil
	}
	s.owner = owner
	return true, nil
}

func (s *promptColdStartTestStore) PromptColdStartActive(context.Context, string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owner != "", nil
}

func (s *promptColdStartTestStore) ReleasePromptColdStart(_ context.Context, _ string, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner == owner {
		s.owner = ""
	}
	return nil
}

func promptTestConfig() *config.Config {
	return &config.Config{PromptCache: config.PromptCacheConfig{Enabled: true, ToolsSort: true, DomainRouting: true, ModelPinning: true, StickyTTL: 600, MinTokens: 1024, AnthropicAuto: true, OpenAIAuto: true, ColdAnchor: true, Overflow: true, CircuitFailures: 2, Metrics: true}}
}
func promptTestAccount(id int64, domain string) Account {
	return Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 4, Priority: 1, GroupIDs: []int64{24}, Extra: map[string]any{"cache_domain": domain}}
}
func promptTestContext(router *promptRouter, body string, user int64, header string) context.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	c.Request.Header.Set("session_id", header)
	group := int64(24)
	router.begin(c, &APIKey{UserID: user, GroupID: &group}, "gpt-5.1", []byte(body), promptTestConfig(), nil, nil)
	return c.Request.Context()
}

func TestPromptCacheOverridesApplyFeatureFieldsInOrder(t *testing.T) {
	p := &promptRequest{cfg: config.PromptCacheConfig{AnthropicTTL: "5m", StickyTTL: 600, MinTokens: 1024, CircuitFailures: 3, ColdWaitMaxMS: 300}}
	p.applyOverrides(map[string]any{
		"enabled": true, "domain_routing": false, "model_pinning": false,
		"tools_sort": false, "anthropic_auto": false, "anthropic_ttl": "1h",
		"openai_auto": true, "overflow": false, "cold_anchor": false,
		"cold_wait": true, "cold_wait_max_ms": float64(450), "metrics": false,
		"sticky_ttl": float64(1200), "min_tokens": float64(2048),
		"circuit_failures": float64(5),
	}, "model-a")
	require.True(t, p.cfg.Enabled)
	require.False(t, p.cfg.DomainRouting)
	require.False(t, p.cfg.ModelPinning)
	require.False(t, p.cfg.ToolsSort)
	require.False(t, p.cfg.AnthropicAuto)
	require.Equal(t, "1h", p.cfg.AnthropicTTL)
	require.True(t, p.oneHour)
	require.True(t, p.cfg.OpenAIAuto)
	require.True(t, p.allowOpenAI)
	require.False(t, p.cfg.Overflow)
	require.False(t, p.cfg.ColdAnchor)
	require.True(t, p.cfg.ColdWait)
	require.Equal(t, 450, p.cfg.ColdWaitMaxMS)
	require.False(t, p.cfg.Metrics)
	require.Equal(t, 1200, p.cfg.StickyTTL)
	require.Equal(t, 2048, p.cfg.MinTokens)
	require.Equal(t, 5, p.cfg.CircuitFailures)

	p.applyOverrides(map[string]any{
		"enabled": false, "domain_routing": true, "openai_auto": false,
		"sticky_ttl": float64(0), "min_tokens": "invalid",
		"anthropic_ttl": "unsupported",
	}, "model-a")
	require.False(t, p.cfg.Enabled)
	require.True(t, p.cfg.DomainRouting)
	require.False(t, p.cfg.OpenAIAuto)
	require.False(t, p.allowOpenAI)
	require.Equal(t, 1200, p.cfg.StickyTTL)
	require.Equal(t, 2048, p.cfg.MinTokens)
	require.Equal(t, "1h", p.cfg.AnthropicTTL)
}

func TestPromptCacheConfigIntRejectsUnsupportedFloatValues(t *testing.T) {
	for _, value := range []float64{1.5, 1e300} {
		_, ok := promptCacheConfigInt(value)
		require.False(t, ok, "unsupported value %v must not be converted", value)
	}

	negative, ok := promptCacheConfigInt(float64(-1))
	require.True(t, ok)
	require.Equal(t, -1, negative)

	value, ok := promptCacheConfigInt(float64(1_000_000))
	require.True(t, ok)
	require.Equal(t, 1_000_000, value)
}

func TestPromptCacheGlobalDisabledOverridesChannelAndGroup(t *testing.T) {
	groupID := int64(24)
	channels := &ChannelService{}
	channels.cache.Store(&channelCache{channelByGroupID: map[int64]*Channel{
		groupID: {FeaturesConfig: map[string]any{
			"prompt_cache": map[string]any{
				"enabled":    true,
				"tools_sort": false,
				"sticky_ttl": float64(1800),
				"groups": map[string]any{
					"24": map[string]any{
						"enabled":        false,
						"domain_routing": false,
						"sticky_ttl":     float64(900),
					},
				},
			},
		}},
	}})
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	cfg := promptTestConfig()
	cfg.PromptCache.Enabled = false

	router := &promptRouter{}
	router.begin(c, &APIKey{UserID: 7, GroupID: &groupID}, "gpt-5.1", []byte(`{}`), cfg, channels, nil)
	require.Nil(t, promptFrom(c.Request.Context()))
}

func TestPromptCacheBytes(t *testing.T) {
	z := `{"function":{"parameters":{"z":3, "a":1}, "name":"z"},"type":"function"}`
	a := `{"name":"a","description":"first"}`
	body := func(x, y string) []byte {
		return []byte(`{"model":"a", "tools":[ ` + x + `, ` + y + ` ], "messages":[{"z":1, "a":"hello"}]}`)
	}
	out, changed := sortPromptToolArrays(body(z, a), false)
	require.True(t, changed)
	require.Equal(t, string(body(a, z)), string(out))
	require.Equal(t, z, gjson.GetBytes(out, "tools.1").Raw)
	updated, err := sjson.SetBytes(out, "model", "snapshot")
	require.NoError(t, err)
	require.Equal(t, gjson.GetBytes(out, "messages").Raw, gjson.GetBytes(updated, "messages").Raw)
	first := promptFrom(promptTestContext(&promptRouter{}, string(body(a, z)), 7, ""))
	second := promptFrom(promptTestContext(&promptRouter{}, string(body(z, a)), 7, ""))
	require.Equal(t, first.key, second.key)
	require.NotEqual(t, first.key, promptFrom(promptTestContext(&promptRouter{}, string(body(z, a)), 8, "")).key)
}

func TestPromptCachePreservesClientBreakpointPosition(t *testing.T) {
	z := `{"function":{"parameters":{"z":3, "a":1}, "name":"z"},"type":"function","cache_control":{"type":"ephemeral"}}`
	a := `{"name":"a","description":"first"}`
	body := func(x, y string) []byte {
		return []byte(`{"model":"claude-sonnet","tools":[ ` + x + `, ` + y + ` ],"messages":[{"content":"keep these bytes"}]}`)
	}
	unsorted := body(z, a)
	sorted := body(a, z)
	first := promptFrom(promptTestContext(&promptRouter{}, string(unsorted), 7, ""))
	second := promptFrom(promptTestContext(&promptRouter{}, string(sorted), 7, ""))
	require.True(t, first.markers)
	require.NotEqual(t, first.key, second.key)

	account := promptTestAccount(1, "anthropic-org")
	account.Platform = PlatformAnthropic
	prepared := preparePrompt(promptTestContext(&promptRouter{}, string(unsorted), 7, ""), &account, unsorted, "anthropic")
	require.Equal(t, string(unsorted), string(prepared))
	require.Equal(t, z, gjson.GetBytes(prepared, "tools.0").Raw)
	require.Equal(t, `{"content":"keep these bytes"}`, gjson.GetBytes(prepared, "messages.0").Raw)
	require.Equal(t, 1, strings.Count(string(prepared), `"cache_control"`))
}

func TestPromptCacheAnthropic(t *testing.T) {
	a := promptTestAccount(1, "a")
	a.Platform = PlatformAnthropic
	long := `{"tools":[{"name":"z"},{"name":"a"}],"system":"` + strings.Repeat("界", 3500) + `","messages":[{"role":"assistant","content":"history"},{"role":"user","content":"question"}]}`
	prepare := func(body string, hour bool) string {
		ctx := promptTestContext(&promptRouter{}, body, 1, "")
		p := promptFrom(ctx)
		p.applyOverrides(map[string]any{"anthropic_ttl": "1h", "supports_1h": hour}, "")
		return string(preparePrompt(ctx, &a, []byte(body), "anthropic"))
	}
	out := prepare(long, false)
	require.Equal(t, 3, strings.Count(out, "cache_control"))
	require.NotContains(t, out, "ttl")
	for _, path := range []string{"tools.1", "system.0", "messages.0.content.0"} {
		require.Equal(t, "ephemeral", gjson.Get(out, path+".cache_control.type").Str)
	}
	require.Equal(t, 3, strings.Count(prepare(long, true), `"ttl":"1h"`))
	require.Equal(t, "question", gjson.Get(out, "messages.1.content").Str)
	for _, marker := range []string{`"cache_control":null`, `"cache_control":false`, `"cache_control":{"type":"ephemeral"}`, `"cache_\u0063ontrol":{}`} {
		body := strings.Replace(long, `"name":"a"`, `"name":"a",`+marker, 1)
		require.Equal(t, body, prepare(body, true))
		require.Equal(t, 1, strings.Count(body, marker))
	}
	short := `{"system":"short","messages":[{"content":"` + strings.Repeat("x", 4500) + `"}]}`
	require.Equal(t, short, prepare(short, true))
}

func TestPromptCacheGlobalOneHourPreferenceRequiresExplicitChannelSupport(t *testing.T) {
	a := promptTestAccount(1, "a")
	a.Platform = PlatformAnthropic
	body := []byte(`{"system":"` + strings.Repeat("界", 3500) + `","messages":[{"role":"user","content":"question"}]}`)
	group := int64(24)
	prepare := func(features map[string]any) []byte {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
		cfg := promptTestConfig()
		cfg.PromptCache.AnthropicTTL = "1h"
		var channels *ChannelService
		if features != nil {
			channels = &ChannelService{}
			channels.cache.Store(&channelCache{channelByGroupID: map[int64]*Channel{
				group: {FeaturesConfig: map[string]any{"prompt_cache": features}},
			}})
		}
		(&promptRouter{}).begin(c, &APIKey{UserID: 1, GroupID: &group}, "claude-sonnet", body, cfg, channels, nil)
		return preparePrompt(c.Request.Context(), &a, body, "anthropic")
	}
	require.NotContains(t, string(prepare(nil)), `"ttl":"1h"`, "global TTL is a preference, not channel capability")
	require.Equal(t, 1, strings.Count(string(prepare(map[string]any{"supports_1h": true})), `"ttl":"1h"`))
	require.NotContains(t, string(prepare(map[string]any{"supports_1h": false})), `"ttl":"1h"`)
	require.Equal(t, 1, strings.Count(string(prepare(map[string]any{"anthropic_ttl": "1h"})), `"ttl":"1h"`))
	require.NotContains(t, string(prepare(map[string]any{
		"anthropic_ttl": "1h",
		"groups":        map[string]any{"24": map[string]any{"supports_1h": false}},
	})), `"ttl":"1h"`, "group capability override must take precedence")
}
func TestPromptCacheOpenAI(t *testing.T) {
	a := promptTestAccount(1, "a")
	long := `{"instructions":"` + strings.Repeat("a", 3800) + `","input":"hello"}`
	run := func(body string, allowed bool) string {
		ctx := promptTestContext(&promptRouter{}, body, 1, "session")
		p := promptFrom(ctx)
		p.applyOverrides(map[string]any{"openai_auto": allowed}, "")
		return string(preparePrompt(ctx, &a, []byte(body), "openai"))
	}
	require.Equal(t, long, run(long, false))
	require.Equal(t, "{}", run("{}", true))
	key := gjson.Get(run(long, true), "prompt_cache_key").Str
	require.NotEmpty(t, key)
	require.Equal(t, key, gjson.Get(run(strings.Replace(long, "hello", "new", 1), true), "prompt_cache_key").Str)
	explicit := `{"prompt_cache_key":"client","prompt_cache_retention":"24h",` + long[1:]
	require.Equal(t, explicit, run(explicit, true))
	for _, state := range []string{`{"cachedContent":"x"}`, `{"input":[{"encrypted_content":"x"}]}`, `{"previous_response_id":"resp_id"}`} {
		require.Nil(t, promptFrom(promptTestContext(&promptRouter{}, state, 1, "session")))
	}
}

func TestPromptCachePolicyDiagnostics(t *testing.T) {
	account := promptTestAccount(1, "primary")
	for _, tc := range []struct{ body, reason string }{
		{`{"previous_response_id":"resp_id","input":[{"encrypted_content":"opaque"}]}`, "previous_response_id"},
		{`{"conversation":null}`, "conversation"},
		{`{"cachedContent":"opaque"}`, "cachedContent"},
		{`{"cached_content":"opaque"}`, "cached_content"},
		{`{"input":[{"encrypted_content":"opaque"}]}`, "encrypted_content"},
		{`{"parts":[{"thoughtSignature":"opaque"}]}`, "thoughtSignature"},
		{`{"messages":[{"content":[{"signature":"opaque"}]}]}`, "signature"},
		{`{"input":[{"type":"item_reference","id":"opaque"}]}`, "item_reference"},
		{`{"prompt_cache_key":"client","input":"encrypted_content"}`, ""},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			ctx := promptTestContext(&promptRouter{}, tc.body, 7, "session")
			applied := tc.reason == ""
			require.Equal(t, applied, promptFrom(ctx) != nil)
			result := &ForwardResult{}
			result.Usage.CacheCreationInputTokens = 512
			FinishPromptAttempt(ctx, &account, result, nil)
			require.NotNil(t, result.PromptCache)
			raw, err := json.Marshal(result.PromptCache)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "opaque")
			fields := gjson.ParseBytes(raw)
			require.True(t, fields.Get("policy_applied").Exists())
			require.Equal(t, applied, fields.Get("policy_applied").Bool())
			require.Equal(t, !applied, fields.Get("skip_reason").Exists())
			require.Equal(t, tc.reason, fields.Get("skip_reason").Str)
			require.Equal(t, int64(512), fields.Get("cache_creation_tokens").Int())
		})
	}
}

func TestPromptCacheProtectedMetricsOverrides(t *testing.T) {
	group := int64(24)
	account := promptTestAccount(1, "primary")
	for _, tc := range []struct {
		name             string
		enabled, metrics bool
		channel, group   map[string]any
		want             bool
	}{
		{"global disabled", false, true, map[string]any{"enabled": true}, nil, false},
		{"global metrics off", true, false, nil, nil, false},
		{"channel disabled", true, true, map[string]any{"enabled": false}, nil, false},
		{"channel metrics off", true, true, map[string]any{"metrics": false}, nil, false},
		{"group metrics off", true, true, nil, map[string]any{"metrics": false}, false},
		{"group metrics on", true, false, nil, map[string]any{"metrics": true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := promptTestConfig()
			cfg.PromptCache.Enabled = tc.enabled
			cfg.PromptCache.Metrics = tc.metrics
			if tc.channel == nil {
				tc.channel = map[string]any{}
			}
			tc.channel["groups"] = map[string]any{"24": tc.group}
			channels := &ChannelService{}
			channels.cache.Store(&channelCache{channelByGroupID: map[int64]*Channel{
				group: {FeaturesConfig: map[string]any{"prompt_cache": tc.channel}},
			}})
			c := newOpenAIRejectedFieldTestContext(nil)
			router := &promptRouter{}
			defer router.begin(c, &APIKey{GroupID: &group}, "gpt-5.1", []byte(`{"conversation":"id"}`), cfg, channels, nil)()
			result := &OpenAIForwardResult{}
			FinishPromptAttempt(c.Request.Context(), &account, result, nil)
			require.Equal(t, tc.want, result.PromptCache != nil)
		})
	}
}

func TestPromptCacheProtectedResponsesStream(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","stream":true,"prompt_cache_key":"client","input":[{"type":"reasoning","encrypted_content":"opaque"}],"tools":[{"type":"function","name":"z"},{"type":"function","name":"a"}]}`)
	const stream = `data: {"type":"response.output_text.delta","delta":"ok"}

data: {"type":"response.completed","response":{"id":"resp_ok","status":"completed","output":[],"usage":{"input_tokens":4096,"input_tokens_details":{"cached_tokens":3072},"output_tokens":1}}}

data: [DONE]

`
	response := newOpenAIRejectedFieldTestResponse(http.StatusOK, stream)
	response.Header.Set("Content-Type", "text/event-stream")
	upstream := &httpUpstreamRecorder{responses: []*http.Response{response}}
	svc := newOpenAIRejectedFieldTestService(upstream)
	svc.cfg.PromptCache = promptTestConfig().PromptCache
	c := newOpenAIRejectedFieldTestContext(body)
	api := &APIKey{ID: 42, UserID: 7}
	c.Set("api_key", api)
	defer svc.BeginPromptCache(c, api, "gpt-5.4", body)()
	ctx := c.Request.Context()
	account := newOpenAIRejectedFieldTestAccount()
	result, err := svc.Forward(ctx, c, account, body)
	require.NoError(t, err)
	require.Len(t, upstream.bodies, 1)
	wire := gjson.ParseBytes(upstream.bodies[0])
	require.Equal(t, "client", wire.Get("prompt_cache_key").Str)
	require.Equal(t, "opaque", wire.Get("input.0.encrypted_content").Str)
	require.Equal(t, "z", wire.Get("tools.0.name").Str)
	require.NotNil(t, result.FirstTokenMs)
	usage := result.Usage
	FinishPromptAttempt(ctx, account, result, err)
	require.Equal(t, usage, result.Usage)
	require.NotNil(t, result.PromptCache)
	require.Equal(t, "encrypted_content", result.PromptCache.SkipReason)
	require.Equal(t, 4096, result.PromptCache.InputTokens)
	require.Equal(t, 3072, result.PromptCache.CacheReadTokens)
	require.Equal(t, result.FirstTokenMs, result.PromptCache.TTFT)
	require.False(t, result.PromptCache.ToolsSorted)
	require.False(t, result.PromptCache.AutoPromptCacheKey)

	// Billing accounts for uncached input separately from the provider snapshot.
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	billing := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{Applied: true}}
	recorder := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, billing,
		&openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	err = recorder.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: result, APIKey: api, User: &User{ID: api.UserID}, Account: account,
	})
	require.NoError(t, err)
	require.Equal(t, 1, billing.calls)
	require.Equal(t, 1, logs.calls)
	require.Equal(t, 1024, logs.lastLog.InputTokens)
	require.Equal(t, 3072, logs.lastLog.CacheReadTokens)
	require.NotNil(t, logs.lastLog.PromptCache)
	require.Equal(t, 4096, logs.lastLog.PromptCache.InputTokens)
	require.Equal(t, "encrypted_content", logs.lastLog.PromptCache.SkipReason)
}

func TestPromptCacheOpenAIAutoUsesGlobalSetting(t *testing.T) {
	a := promptTestAccount(1, "a")
	long := []byte(`{"instructions":"` + strings.Repeat("a", 3800) + `","input":"hello"}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	group := int64(24)
	cfg := promptTestConfig()
	cfg.PromptCache.OpenAIAuto = true
	(&promptRouter{}).begin(c, &APIKey{UserID: 1, GroupID: &group}, "gpt-5.1", long, cfg, nil, nil)

	prepared := preparePrompt(c.Request.Context(), &a, long, "openai")
	require.NotEmpty(t, gjson.GetBytes(prepared, "prompt_cache_key").Str)
	require.True(t, promptFrom(c.Request.Context()).allowOpenAI)
}

func TestPromptCacheResponsesWire(t *testing.T) {
	const z = `{"type":"function","name":"z","parameters":{"type":"object", "properties":{}}}`
	const a = `{"type":"function","name":"a"}`
	const success = `{"id":"resp_ok","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":1}}`
	for _, tc := range []struct {
		name                                                string
		allow, short, legacy, reject, explicit, passthrough bool
	}{
		{name: "unlisted"},
		{name: "unlisted with legacy relay", legacy: true},
		{name: "below threshold", allow: true, short: true},
		{name: "allowed", allow: true},
		{name: "client key", explicit: true},
		{name: "rejected auto key", allow: true, reject: true},
		{name: "passthrough rejected auto key", allow: true, reject: true, passthrough: true},
		{name: "passthrough unlisted", legacy: true, passthrough: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := strings.Repeat("x", 3800)
			if tc.short {
				prefix = "short"
			}
			body := []byte(`{"model":"gpt-5.4","instructions":"` + prefix + `","input":"hello","tools":[` + z + "," + a + `],"prompt_cache_retention":"24h"}`)
			if tc.explicit {
				body = append(body[:len(body)-1], `,"prompt_cache_key":"client"}`...)
			}
			c := newOpenAIRejectedFieldTestContext(body)
			group := int64(24)
			api := &APIKey{ID: 42, UserID: 7, GroupID: &group}
			c.Set("api_key", api)
			upstream := &httpUpstreamRecorder{}
			if tc.reject {
				upstream.responses = append(upstream.responses, newOpenAIRejectedFieldTestResponse(400, `{"error":{"code":"unsupported_parameter","param":"prompt_cache_key"}}`))
			}
			upstream.responses = append(upstream.responses, newOpenAIRejectedFieldTestResponse(http.StatusOK, success))
			svc := newOpenAIRejectedFieldTestService(upstream)
			svc.cfg.PromptCache = promptTestConfig().PromptCache
			// Keep this table focused on the channel allowlist. The global switch is
			// covered by TestPromptCacheOpenAIAutoUsesGlobalSetting.
			svc.cfg.PromptCache.OpenAIAuto = false
			svc.cfg.GatewayPauses = &config.GatewayPauses{}
			if tc.legacy {
				svc.cfg.Gateway.OpenAIRelaySessionHosts = []string{"compat.example"}
			}
			if tc.allow {
				svc.channelService = &ChannelService{}
				svc.channelService.cache.Store(&channelCache{channelByGroupID: map[int64]*Channel{group: {FeaturesConfig: map[string]any{"prompt_cache": map[string]any{"openai_auto": true}}}}})
			}
			defer svc.BeginPromptCache(c, api, "gpt-5.4", body)()
			ctx := c.Request.Context()
			account := newOpenAIRejectedFieldTestAccount()
			account.Extra["openai_passthrough"] = tc.passthrough
			result, err := svc.Forward(ctx, c, account, body)
			require.NoError(t, err)
			FinishPromptAttempt(ctx, account, result, err)
			require.NotNil(t, result.PromptCache)
			require.True(t, result.PromptCache.ToolsSorted)
			require.Equal(t, tc.allow && !tc.short && !tc.reject, result.PromptCache.AutoPromptCacheKey)
			if tc.reject {
				require.Len(t, upstream.bodies, 2)
				require.True(t, strings.HasPrefix(gjson.GetBytes(upstream.bodies[0], "prompt_cache_key").Str, "pc_"))
				require.Len(t, svc.cfg.GatewayPauses.Snapshot(), 1)
				firstSession := upstream.requests[0].Header.Get("session_id")
				require.NotEmpty(t, firstSession)
				require.Equal(t, firstSession, upstream.requests[1].Header.Get("session_id"))

				// A new request during the pause must skip the rejected parameter.
				next := newOpenAIRejectedFieldTestContext(body)
				next.Set("api_key", api)
				defer svc.BeginPromptCache(next, api, "gpt-5.4", body)()
				upstream.responses = append(upstream.responses, newOpenAIRejectedFieldTestResponse(http.StatusOK, success))
				_, err = svc.Forward(next.Request.Context(), next, account, body)
				require.NoError(t, err)
				require.Len(t, upstream.bodies, 3)
				require.Equal(t, upstream.bodies[1], upstream.bodies[2])
				require.Equal(t, firstSession, upstream.requests[2].Header.Get("session_id"))
			} else {
				require.Len(t, upstream.bodies, 1)
			}
			wire := upstream.lastBody
			require.Equal(t, z, gjson.GetBytes(wire, "tools.1").Raw)
			require.Equal(t, "24h", gjson.GetBytes(wire, "prompt_cache_retention").Str)
			key := gjson.GetBytes(wire, "prompt_cache_key")
			switch {
			case tc.explicit:
				require.Equal(t, "client", key.Str)
			case tc.allow && !tc.short && !tc.reject:
				require.Equal(t, promptFrom(ctx).hint, key.Str)
			case tc.legacy && !tc.passthrough:
				require.NotEmpty(t, key.Str)
			default:
				require.False(t, key.Exists())
			}
		})
	}
}

func TestPromptCacheGeminiNativeWire(t *testing.T) {
	const z = `{"parameters":{"type":"object", "properties":{}}, "name":"z"}`
	const a = `{"name":"a"}`
	for _, field := range []string{"functionDeclarations", "function_declarations"} {
		t.Run(field, func(t *testing.T) {
			payload := func(left, right string) []byte {
				return []byte(`{"contents":[{"parts":[{"text":"hello"}]}],"tools":[{"` + field + `":[ ` + left + ", " + right + ` ]}]}`)
			}
			body, want := payload(z, a), payload(a, z)
			upstream := &httpUpstreamRecorder{resp: newOpenAIRejectedFieldTestResponse(http.StatusOK, `{"candidates":[{"content":{"parts":[{"text":"hello"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`)}
			svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: promptTestConfig()}
			account := promptTestAccount(1, "gemini-org")
			account.Platform = PlatformGemini
			account.Credentials = map[string]any{"api_key": "test"}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", nil)
			const model = "gemini-2.5-flash"
			defer (&promptRouter{}).begin(c, &APIKey{UserID: 7}, model, body, svc.cfg, nil, nil)()
			ctx := c.Request.Context()
			result, err := svc.ForwardNative(ctx, c, &account, model, "generateContent", false, body)
			require.NoError(t, err)
			require.Equal(t, string(want), string(upstream.lastBody))
			_, prefix := promptPrefix(want, "7", model, true)
			require.Equal(t, prefix, promptFrom(ctx).prefix)
			FinishPromptAttempt(ctx, &account, result, err)
			require.NotNil(t, result.PromptCache)
			require.True(t, result.PromptCache.ToolsSorted)
			require.Equal(t, 10, result.PromptCache.InputTokens)
		})
	}
}

func TestPromptCacheGeminiCompatWire(t *testing.T) {
	const model = "gemini-2.5-flash"
	const success = `{"candidates":[{"content":{"parts":[{"text":"hello"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`
	const payload = `{"model":"gemini-2.5-flash","tools":[{"name":"z"},{"name":"a"}],"messages":[{"role":"user","content":"hello"}],"max_tokens":128,"temperature":0}`
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("sort=%t", enabled), func(t *testing.T) {
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				newOpenAIRejectedFieldTestResponse(400, `{"error":{"message":"invalid thought_signature"}}`),
				newOpenAIRejectedFieldTestResponse(200, success),
			}}
			svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: promptTestConfig()}
			svc.cfg.PromptCache.ToolsSort = enabled
			account := promptTestAccount(1, "gemini-org")
			account.Platform = PlatformGemini
			account.Credentials = map[string]any{"api_key": "test"}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			defer (&promptRouter{}).begin(c, &APIKey{UserID: 7}, model, []byte(payload), svc.cfg, nil, nil)()
			ctx := c.Request.Context()
			result, err := svc.Forward(ctx, c, &account, []byte(payload))
			require.NoError(t, err)
			require.Len(t, upstream.bodies, 2)
			first := "z"
			if enabled {
				first = "a"
			}
			for _, wire := range upstream.bodies {
				require.Equal(t, first, gjson.GetBytes(wire, "tools.0.functionDeclarations.0.name").Str)
				require.Equal(t, "128", gjson.GetBytes(wire, "generationConfig.maxOutputTokens").Raw)
				require.Equal(t, "0", gjson.GetBytes(wire, "generationConfig.temperature").Raw)
			}
			FinishPromptAttempt(ctx, &account, result, err)
			require.Equal(t, enabled, result.PromptCache.ToolsSorted)
		})
	}
}

func TestPromptCacheGemini429Failover(t *testing.T) {
	const model = "gemini-2.5-flash"
	const limited = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"rate limited"}}`
	const success = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}`
	for _, native := range []bool{false, true} {
		for _, loaded := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%t/loaded=%t", native, loaded), func(t *testing.T) {
				path := "/v1/messages"
				body := []byte(`{"model":"gemini-2.5-flash","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`)
				if native {
					path = "/v1beta/models/gemini-2.5-flash:generateContent"
					body = []byte(`{"contents":[{"parts":[{"text":"hello"}]}]}`)
				}
				upstream := &httpUpstreamRecorder{responses: []*http.Response{
					newOpenAIRejectedFieldTestResponse(http.StatusTooManyRequests, limited),
					newOpenAIRejectedFieldTestResponse(http.StatusOK, success),
				}}
				repo := &openAIPassthroughFailoverRepo{}
				svc := &GeminiMessagesCompatService{httpUpstream: upstream, accountRepo: repo, cfg: promptTestConfig()}
				svc.cfg.Gateway.MaxSameAccountRetriesGemini = 1
				account := promptTestAccount(1, "gemini-org")
				account.Platform = PlatformGemini
				account.Credentials = map[string]any{"api_key": "test"}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, path, nil)
				defer (&promptRouter{}).begin(c, &APIKey{UserID: 7}, model, body, svc.cfg, nil, nil)()
				ctx := c.Request.Context()
				promptFrom(ctx).loaded = loaded

				var err error
				if native {
					_, err = svc.ForwardNative(ctx, c, &account, model, "generateContent", false, body)
				} else {
					_, err = svc.Forward(ctx, c, &account, body)
				}
				require.Len(t, repo.rateLimitCalls, 1)
				if loaded {
					require.Len(t, upstream.bodies, 1)
					var failover *UpstreamFailoverError
					require.ErrorAs(t, err, &failover)
					require.Equal(t, http.StatusTooManyRequests, failover.StatusCode)
					require.False(t, failover.RetryableOnSameAccount)
					require.False(t, c.Writer.Written())
					return
				}
				require.NoError(t, err)
				require.Len(t, upstream.bodies, 2)
				require.Equal(t, http.StatusOK, c.Writer.Status())
			})
		}
	}
}

func TestPromptCacheProtectedWebSocketTurnMetrics(t *testing.T) {
	// BeginPromptCache selects the connection policy from the first frame.
	frames := []string{
		`{"type":"response.create","model":"gpt-5.1","input":[{"type":"reasoning","encrypted_content":"opaque"}]}`,
		`{"type":"response.create","model":"gpt-5.1","input":"next"}`,
	}
	upstream := &httpUpstreamRecorder{}
	for i := range frames {
		event := fmt.Sprintf(`data: {"type":"response.completed","response":{"id":"resp_%d","model":"gpt-5.1","status":"completed","usage":{"input_tokens":%d,"output_tokens":1}}}

`, i+1, 100+i)
		resp := newOpenAIRejectedFieldTestResponse(http.StatusOK, event)
		resp.Header.Set("Content-Type", "text/event-stream")
		upstream.responses = append(upstream.responses, resp)
	}
	svc := &OpenAIGatewayService{cfg: promptTestConfig(), httpUpstream: upstream}
	svc.cfg.Gateway.MaxLineSize = defaultMaxLineSize
	account := promptTestAccount(1, "primary")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	api := &APIKey{ID: 42, UserID: 7}
	c.Set("api_key", api)
	defer svc.BeginPromptCache(c, api, "gpt-5.1", []byte(frames[0]))()
	ctx := withOpenAIWSPromptCacheState(c.Request.Context())
	var metrics []*PromptCacheMetrics
	for i, frame := range frames {
		body := []byte(frame)
		turnCtx := openAIWSPromptCacheTurnContext(ctx, body)
		require.Nil(t, promptFrom(turnCtx))
		result, err := svc.proxyOpenAIWSHTTPBridgeTurn(turnCtx, c, &account, "test-token", body, len(body),
			"gpt-5.1", "", "", "", "", i+1, nil, func([]byte) error { return nil })
		require.NoError(t, err)
		FinishPromptAttempt(ctx, &account, result, err)
		require.NotNil(t, result.PromptCache)
		require.Equal(t, "encrypted_content", result.PromptCache.SkipReason)
		metrics = append(metrics, result.PromptCache)
	}
	require.Len(t, upstream.bodies, 2)
	require.Equal(t, 100, metrics[0].InputTokens)
	require.Equal(t, 101, metrics[1].InputTokens)
}

func TestPromptCacheOpenAIWebSocketTurnsReuseStableKey(t *testing.T) {
	a := promptTestAccount(1, "a")
	longPrefix := strings.Repeat("a", 3800)
	first := []byte(fmt.Sprintf("{\"model\":\"gpt-5.1\",\"instructions\":\"%s\",\"input\":\"first\"}", longPrefix))
	ctx := promptTestContext(&promptRouter{}, string(first), 1, "session")
	p := promptFrom(ctx)
	p.applyOverrides(map[string]any{"openai_auto": true}, "gpt-5.1")

	firstPrepared := preparePrompt(ctx, &a, first, "openai")
	firstKey := gjson.GetBytes(firstPrepared, "prompt_cache_key").String()
	require.NotEmpty(t, firstKey)

	second := []byte(fmt.Sprintf("{\"model\":\"gpt-5.1\",\"instructions\":\"%s\",\"input\":\"second\"}", longPrefix))
	secondPrepared := preparePrompt(ctx, &a, second, "openai")
	require.Equal(t, firstKey, gjson.GetBytes(secondPrepared, "prompt_cache_key").String())
}

func TestPromptCachePriorityAndSwitch(t *testing.T) {
	group := int64(24)
	r := &promptRouter{}
	model := "gpt-5.1"
	accounts := []Account{promptTestAccount(1, "main"), promptTestAccount(2, "main"), promptTestAccount(3, "backup"), promptTestAccount(4, "main")}
	accounts[3].Credentials = map[string]any{"model_mapping": map[string]any{model: "gpt-5.2"}}
	start := func() (context.Context, *promptRequest) {
		ctx := promptTestContext(r, "{}", 7, "route")
		return ctx, promptFrom(ctx)
	}
	ctx, p := start()
	p.primary = promptTarget(&accounts[0], model)
	p.exchange(ctx, p.primary)
	initialGroups := p.tiers(ctx, accountPriorityTiers(accounts), model, nil)
	require.Len(t, initialGroups, 1, "a healthy sticky domain must not expose other domains")
	require.ElementsMatch(t, []int64{1, 2}, []int64{initialGroups[0][0].ID, initialGroups[0][1].ID})
	require.NotContains(t, p.members, int64(4), "an account that cannot serve the model must not join the cache domain")
	ctx, p = start()
	groups := p.tiers(ctx, accountPriorityTiers(accounts), model, nil)
	require.Len(t, groups, 1, "other domains must wait for a full-domain 429")
	require.Len(t, groups[0], 2)
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
	slots := schedulerTestConcurrencyCache{acquireResults: map[int64]bool{}, loadMap: map[int64]*AccountLoadInfo{1: {AccountID: 1, LoadRate: 100, CurrentConcurrency: 4}}}
	svc := &OpenAIGatewayService{accountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts}, cache: &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:s": 3}}, cfg: newSchedulerTestSubscriptionPriorityConfig(), rateLimitService: newOpenAIAdvancedSchedulerRateLimitService("true", "false", "true"), concurrencyService: NewConcurrencyService(slots)}
	selectKey := func(excluded map[int64]struct{}) int64 {
		res, _, err := svc.SelectAccountWithScheduler(ctx, &group, "", "s", model, excluded, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, res)
		if res.ReleaseFunc != nil {
			res.ReleaseFunc()
		}
		return res.Account.ID
	}
	require.Equal(t, int64(2), selectKey(nil))
	// Account 1 is at capacity, so capacity fallback uses the backup domain
	// instead of queueing on a full key, even when 429 overflow is disabled.
	p.cfg.Overflow = false
	require.Equal(t, int64(3), selectKey(map[int64]struct{}{2: {}}))
	require.False(t, p.capacityFallback)
	require.Nil(t, p.attempted)
	require.Equal(t, "main", p.exchange(ctx, promptBinding{}).Domain)
	p.cfg.Overflow = true
	FinishPromptAttempt(ctx, &accounts[0], nil, &UpstreamFailoverError{StatusCode: 429})
	FinishPromptAttempt(ctx, &accounts[1], nil, &UpstreamFailoverError{StatusCode: 429})
	require.Equal(t, int64(3), selectKey(map[int64]struct{}{1: {}, 2: {}}))
	accounts[2].Priority = 0
	require.Equal(t, int64(3), selectKey(nil))
	accounts[2].Priority = 1
	failed := &UpstreamFailoverError{StatusCode: 429, RetryableOnSameAccount: true}
	FinishPromptAttempt(ctx, &accounts[0], nil, failed)
	require.False(t, failed.RetryableOnSameAccount)
	result := &OpenAIForwardResult{}
	result.Usage.InputTokens = 55
	FinishPromptAttempt(ctx, &accounts[2], result, nil)
	result.Usage.InputTokens = 0
	require.True(t, result.PromptCache.OverflowUsed)
	require.Equal(t, 55, result.PromptCache.InputTokens)
	require.Equal(t, "main", p.exchange(ctx, promptBinding{}).Domain)
	for i := 0; i < 2; i++ {
		ctx, p = start()
		p.tiers(ctx, accountPriorityTiers(accounts), model, nil)
		for j := 0; j < 2; j++ {
			FinishPromptAttempt(ctx, &accounts[j], nil, &UpstreamFailoverError{StatusCode: 503})
		}
		require.Equal(t, i == 1, p.tripped)
		FinishPromptAttempt(ctx, &accounts[2], &OpenAIForwardResult{}, nil)
	}
	require.Equal(t, "backup", p.exchange(ctx, promptBinding{}).Domain)
}

func TestPromptCacheBindingCannotDemoteHigherPriority(t *testing.T) {
	accounts := []Account{promptTestAccount(1, "priority-one"), promptTestAccount(2, "priority-two")}
	accounts[0].Priority = 1
	accounts[1].Priority = 2
	ctx := promptTestContext(&promptRouter{}, `{}`, 7, "priority-recovery")
	p := promptFrom(ctx)
	p.loaded = true
	p.binding = promptTarget(&accounts[1], p.model)
	p.primary = p.binding
	groups := p.tiers(ctx, accountPriorityTiers(accounts), p.model, nil)
	require.Len(t, groups, 2)
	require.Equal(t, []int64{1}, []int64{groups[0][0].ID})
	require.Equal(t, []int64{2}, []int64{groups[1][0].ID})
}

func TestPromptCacheUnavailableBoundDomainFallsBackWithoutRebinding(t *testing.T) {
	accounts := []Account{promptTestAccount(1, "new-domain")}
	ctx := promptTestContext(&promptRouter{}, "{}", 7, "stale-binding")
	p := promptFrom(ctx)
	p.loaded = true
	p.binding = promptBinding{Domain: "deleted-domain", Model: p.model, Scope: PlatformOpenAI + "/api"}
	p.primary = p.binding
	store := &promptBindingCASStore{}
	p.store = store
	groups := p.tiers(ctx, accountPriorityTiers(accounts), p.model, nil)
	require.Len(t, groups, 1)
	require.Equal(t, []int64{accounts[0].ID}, []int64{groups[0][0].ID})

	result := &OpenAIForwardResult{}
	FinishPromptAttempt(ctx, &accounts[0], result, nil)
	require.Zero(t, store.calls, "temporary fallback cannot permanently replace the bound domain")
	require.Equal(t, "deleted-domain", p.binding.Domain)
	require.True(t, result.PromptCache.OverflowUsed)
}

func TestPromptCacheRecoveredBindingDoesNotRebindOnTemporaryOverflow(t *testing.T) {
	accounts := []Account{promptTestAccount(1, "main"), promptTestAccount(2, "backup")}
	ctx := promptTestContext(&promptRouter{}, "{}", 7, "stale-recovery")
	p := promptFrom(ctx)
	p.loaded = true
	p.binding = promptBinding{Domain: "deleted-domain", Model: p.model, Scope: PlatformOpenAI + "/api"}
	p.primary = p.binding
	groups := p.tiers(ctx, accountPriorityTiers(accounts[:1]), p.model, nil)
	require.Len(t, groups, 1)
	require.Equal(t, [][]int64{{accounts[0].ID}}, accountIDsByPromptTier(groups))

	// The original domain returns to the account snapshot. The stale marker must
	// clear before a later temporary overflow succeeds on the backup domain.
	accounts[0].Extra["cache_domain"] = "deleted-domain"
	groups = p.tiers(ctx, accountPriorityTiers(accounts), p.model, nil)
	require.Len(t, groups, 1)
	require.Equal(t, [][]int64{{accounts[0].ID}}, accountIDsByPromptTier(groups))

	p.retryableFailures = map[int64]struct{}{accounts[0].ID: {}}
	groups = p.tiers(ctx, accountPriorityTiers(accounts), p.model, nil)
	require.Equal(t, [][]int64{{accounts[0].ID}, {accounts[1].ID}}, accountIDsByPromptTier(groups))
	result := &ForwardResult{}
	FinishPromptAttempt(ctx, &accounts[1], result, nil)
	require.True(t, result.PromptCache.OverflowUsed)
	require.Equal(t, "deleted-domain", p.binding.Domain)
}

func TestPromptCacheFirst503TemporarilySelectsBackup(t *testing.T) {
	group := int64(24)
	accounts := []Account{promptTestAccount(1, "main"), promptTestAccount(2, "backup")}
	ctx := promptTestContext(&promptRouter{}, "{}", 7, "first-503")
	p := promptFrom(ctx)
	p.loaded = true
	p.binding = promptTarget(&accounts[0], p.model)
	p.primary = p.binding

	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
	svc := &OpenAIGatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: accounts},
		cfg:                newSchedulerTestSubscriptionPriorityConfig(),
		concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: map[int64]bool{}}),
	}
	selectAccount := func(excluded map[int64]struct{}) *Account {
		selection, _, err := svc.SelectAccountWithScheduler(ctx, &group, "", "", p.model, excluded, OpenAIUpstreamTransportAny, false)
		require.NoError(t, err)
		require.NotNil(t, selection)
		require.NotNil(t, selection.Account)
		if selection.ReleaseFunc != nil {
			selection.ReleaseFunc()
		}
		return selection.Account
	}

	failedAccount := selectAccount(nil)
	require.Equal(t, int64(1), failedAccount.ID)
	FinishPromptAttempt(ctx, failedAccount, nil, &UpstreamFailoverError{StatusCode: 503})
	require.False(t, p.tripped, "one 503 is below the configured circuit threshold")

	backupAccount := selectAccount(map[int64]struct{}{failedAccount.ID: {}})
	require.Equal(t, int64(2), backupAccount.ID)
	result := &OpenAIForwardResult{}
	FinishPromptAttempt(ctx, backupAccount, result, nil)
	require.NotNil(t, result.PromptCache)
	require.True(t, result.PromptCache.OverflowUsed)
	require.Equal(t, "main", p.binding.Domain, "a one-off 503 overflow must not permanently rebind the session")
}

func TestPromptCacheColdAnchorRebindsAfterCircuitTrips(t *testing.T) {
	r := &promptRouter{}
	ctx := promptTestContext(r, "{}", 7, "cold-route")
	p := promptFrom(ctx)
	p.loaded = true
	p.primary = promptBinding{Domain: "main", Model: "gpt-5.1", Scope: PlatformOpenAI + "/api"}
	p.members = []int64{1, 2}
	p.tripped = true
	backup := promptTestAccount(3, "backup")

	result := &OpenAIForwardResult{}
	FinishPromptAttempt(ctx, &backup, result, nil)

	require.True(t, result.PromptCache.OverflowUsed)
	require.Equal(t, "backup", p.exchange(ctx, promptBinding{}).Domain)
}

func TestPromptCacheConcurrentAnchor(t *testing.T) {
	r := &promptRouter{}
	accounts := []Account{promptTestAccount(1, "x"), promptTestAccount(2, "y")}
	results := make(chan string, 32)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := promptTestContext(r, "{}", 1, "")
			p := promptFrom(ctx)
			groups := p.tiers(ctx, accountPriorityTiers(accounts), p.model, nil)
			results <- p.primary.Domain
			FinishPromptAttempt(ctx, &groups[0][0], &ForwardResult{}, nil)
		}()
	}
	wg.Wait()
	close(results)
	domain := <-results
	require.NotEmpty(t, domain)
	for got := range results {
		require.Equal(t, domain, got)
	}
	leader := &promptRequest{router: r, cfg: promptTestConfig().PromptCache, primary: promptBinding{Domain: "x"}}
	leader.cfg.ColdWait = true
	leader.cfg.ColdWaitMaxMS = 10
	follower := &promptRequest{
		router:  leader.router,
		cfg:     leader.cfg,
		primary: leader.primary,
	}
	leader.coldStart(context.Background())
	defer leader.release()
	start := time.Now()
	follower.coldStart(context.Background())
	require.Less(t, time.Since(start), time.Second)
	require.GreaterOrEqual(t, time.Since(start), 9*time.Millisecond)
}

func TestPromptCacheColdWaitCoordinatesAcrossRouters(t *testing.T) {
	store := &promptColdStartTestStore{}
	newRequest := func() *promptRequest {
		return &promptRequest{
			cfg:     config.PromptCacheConfig{ColdWait: true, ColdWaitMaxMS: 300},
			router:  &promptRouter{},
			store:   store,
			prefix:  "stable-prefix",
			primary: promptBinding{Domain: "org-a", Model: "model-a", Scope: "openai/api"},
		}
	}

	leader := newRequest()
	leader.coldStart(context.Background())
	require.NotNil(t, leader.release)

	follower := newRequest()
	done := make(chan struct{})
	go func() {
		follower.coldStart(context.Background())
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("follower returned while another router held the cold-start lease")
	case <-time.After(30 * time.Millisecond):
	}
	leader.release()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("follower did not continue after the lease was released")
	}
}

func TestPromptCache429OverflowOrderAndRebind(t *testing.T) {
	accounts := []Account{promptTestAccount(1, "main"), promptTestAccount(2, "main"), promptTestAccount(3, "backup")}
	ctx := promptTestContext(&promptRouter{}, "{}", 7, "route-429")
	p := promptFrom(ctx)
	p.cfg.CircuitFailures = 1
	p.loaded = true
	p.primary = promptTarget(&accounts[0], p.model)
	p.binding = p.exchange(ctx, p.primary)
	p.members = []int64{1, 2}

	selectGroups := func(excluded map[int64]struct{}) [][]Account {
		eligible := make([]Account, 0, len(accounts))
		for _, account := range accounts {
			if _, skip := excluded[account.ID]; !skip {
				eligible = append(eligible, account)
			}
		}
		return p.tiers(ctx, accountPriorityTiers(eligible), p.model, excluded)
	}
	groups := selectGroups(nil)
	require.Len(t, groups, 1, "backup domain must remain unavailable before a full-domain 429")
	require.Equal(t, []int64{1, 2}, []int64{groups[0][0].ID, groups[0][1].ID})

	failed := &UpstreamFailoverError{StatusCode: 429, RetryableOnSameAccount: true}
	FinishPromptAttempt(ctx, &accounts[0], nil, failed)
	require.False(t, failed.RetryableOnSameAccount)
	require.False(t, p.tripped)
	require.Equal(t, "main", p.binding.Domain)

	afterFirst429 := selectGroups(map[int64]struct{}{1: {}})
	require.Len(t, afterFirst429, 1)
	require.Equal(t, int64(2), afterFirst429[0][0].ID)
	FinishPromptAttempt(ctx, &accounts[1], nil, &UpstreamFailoverError{StatusCode: 429})
	afterDomain429 := selectGroups(map[int64]struct{}{1: {}, 2: {}})
	require.Len(t, afterDomain429, 1)
	require.Equal(t, int64(3), afterDomain429[0][0].ID)
	backupResult := &ForwardResult{}
	FinishPromptAttempt(ctx, &accounts[2], backupResult, nil)
	require.True(t, backupResult.PromptCache.OverflowUsed)
	require.Equal(t, "main", p.binding.Domain)

	ctx = promptTestContext(&promptRouter{}, "{}", 7, "route-hard-fail")
	p = promptFrom(ctx)
	p.cfg.CircuitFailures = 1
	p.loaded = true
	p.primary = promptTarget(&accounts[0], p.model)
	p.binding = p.exchange(ctx, p.primary)
	p.members = []int64{1, 2}
	FinishPromptAttempt(ctx, &accounts[0], nil, &UpstreamFailoverError{StatusCode: 503})
	FinishPromptAttempt(ctx, &accounts[1], nil, &UpstreamFailoverError{StatusCode: 503})
	require.True(t, p.tripped)
	FinishPromptAttempt(ctx, &accounts[2], &ForwardResult{}, nil)
	require.Equal(t, "backup", p.binding.Domain)
}
func BenchmarkPromptCache(b *testing.B) {
	for _, size := range []int{50000, 100000} {
		for _, enabled := range []bool{false, true} {
			b.Run(fmt.Sprintf("%d_tokens/enabled=%t", size, enabled), func(b *testing.B) {
				body := bytes.Join([][]byte{[]byte(`{"system":"stable","tools":[{"name":"z"},{"name":"a"}],"messages":[{"content":"`), bytes.Repeat([]byte("data"), size), []byte(`"},{"content":"next"}]}`)}, nil)
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				request := httptest.NewRequest("POST", "/v1/messages", nil)
				svc := &GatewayService{cfg: promptTestConfig()}
				svc.cfg.PromptCache.Enabled = enabled
				a := promptTestAccount(1, "org")
				a.Platform = PlatformAnthropic
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					c.Request = request
					end := svc.BeginPromptCache(c, &APIKey{UserID: 4}, "claude", body)
					preparePrompt(c.Request.Context(), &a, body, "anthropic")
					end()
				}
			})
		}
	}
}
