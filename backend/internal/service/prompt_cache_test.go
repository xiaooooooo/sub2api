package service

import (
	"bytes"
	"context"
	"fmt"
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

func TestPromptCacheChannelCanEnableGlobalDisabledAndGroupOverridesChannel(t *testing.T) {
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

	channelOnly := &ChannelService{}
	channelOnly.cache.Store(&channelCache{channelByGroupID: map[int64]*Channel{
		groupID: {FeaturesConfig: map[string]any{
			"prompt_cache": map[string]any{"enabled": true, "tools_sort": false, "sticky_ttl": float64(1800)},
		}},
	}})
	c, _ = gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	end := router.begin(c, &APIKey{UserID: 7, GroupID: &groupID}, "gpt-5.1", []byte(`{}`), cfg, channelOnly, nil)
	defer end()
	p := promptFrom(c.Request.Context())
	require.NotNil(t, p)
	require.True(t, p.cfg.Enabled)
	require.False(t, p.cfg.ToolsSort)
	require.Equal(t, 1800, p.cfg.StickyTTL)
}

func TestPromptCacheBytes(t *testing.T) {
	z := `{"function":{"parameters":{"z":3, "a":1}, "name":"z"},"type":"function"}`
	a := `{"name":"a","description":"first"}`
	body := func(x, y string) []byte {
		return []byte(`{"model":"a", "tools":[ ` + x + `, ` + y + ` ], "messages":[{"z":1, "a":"hello"}]}`)
	}
	out, changed := sortedPromptTools(body(z, a))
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

func TestPromptCacheSortsToolsWhenCacheControlAlreadyExists(t *testing.T) {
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
	require.Equal(t, first.key, second.key)

	account := promptTestAccount(1, "anthropic-org")
	account.Platform = PlatformAnthropic
	prepared := preparePrompt(promptTestContext(&promptRouter{}, string(unsorted), 7, ""), &account, unsorted, "anthropic")
	require.Equal(t, string(sorted), string(prepared))
	require.Equal(t, z, gjson.GetBytes(prepared, "tools.1").Raw)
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
		want, changed := sortedPromptTools([]byte(body))
		require.True(t, changed)
		require.Equal(t, string(want), prepare(body, true))
		require.Equal(t, 1, strings.Count(body, marker))
	}
	short := `{"system":"short","messages":[{"content":"` + strings.Repeat("x", 4500) + `"}]}`
	require.Equal(t, short, prepare(short, true))
}

func TestPromptCacheAnthropicUsesGlobalOneHourTTL(t *testing.T) {
	a := promptTestAccount(1, "a")
	a.Platform = PlatformAnthropic
	body := []byte(`{"system":"` + strings.Repeat("界", 3500) + `","messages":[{"role":"user","content":"question"}]}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	group := int64(24)
	cfg := promptTestConfig()
	cfg.PromptCache.AnthropicTTL = "1h"
	(&promptRouter{}).begin(c, &APIKey{UserID: 1, GroupID: &group}, "claude-sonnet", body, cfg, nil, nil)

	prepared := preparePrompt(c.Request.Context(), &a, body, "anthropic")
	require.Equal(t, 1, strings.Count(string(prepared), `"ttl":"1h"`))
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
	require.Equal(t, int64(1), selectKey(map[int64]struct{}{2: {}}))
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
	follower := *leader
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
