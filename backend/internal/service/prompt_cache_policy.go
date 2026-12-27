package service

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type promptContextKey struct{}
type promptRequest struct {
	cfg                           config.PromptCacheConfig
	router                        *promptRouter
	store                         PromptBindingStore
	group                         int64
	key, prefix, hint, model      string
	markers, oneHour, allowOpenAI bool
	explicitKey, retention        string
	binding, primary              promptBinding
	loaded, tripped               bool
	rateLimited                   map[int64]struct{}
	members                       []int64
	metrics                       PromptCacheMetrics
	release                       func()
}

func promptFrom(ctx context.Context) *promptRequest {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(promptContextKey{}).(*promptRequest)
	return p
}
func promptAccount(a *Account) bool {
	return a != nil && (a.IsAPIKeyOrBedrock() || a.IsVertexServiceAccount())
}

func promptCacheShouldFailover429(ctx context.Context, account *Account, statusCode int) bool {
	p := promptFrom(ctx)
	return statusCode == http.StatusTooManyRequests && p != nil && p.loaded && promptAccount(account)
}
func (p *promptRequest) applyOverrides(values map[string]any, model string) {
	applyBool := func(key string, dest *bool) {
		if value, ok := values[key].(bool); ok {
			*dest = value
		}
	}
	applyBool("enabled", &p.cfg.Enabled)
	applyBool("domain_routing", &p.cfg.DomainRouting)
	applyBool("model_pinning", &p.cfg.ModelPinning)
	applyBool("tools_sort", &p.cfg.ToolsSort)
	applyBool("anthropic_auto", &p.cfg.AnthropicAuto)
	applyBool("overflow", &p.cfg.Overflow)
	applyBool("cold_anchor", &p.cfg.ColdAnchor)
	applyBool("cold_wait", &p.cfg.ColdWait)
	applyBool("metrics", &p.cfg.Metrics)
	if value, ok := values["openai_auto"].(bool); ok {
		p.cfg.OpenAIAuto = value
		p.allowOpenAI = value
	}
	if value, ok := values["anthropic_ttl"].(string); ok && (value == "5m" || value == "1h") {
		p.cfg.AnthropicTTL = value
		p.oneHour = value == "1h"
	}
	if value, ok := values["supports_1h"].(bool); ok {
		p.oneHour = value
	}
	if value, ok := promptCacheConfigInt(values["sticky_ttl"]); ok && value >= 1 && value <= 86400 {
		p.cfg.StickyTTL = value
	}
	if value, ok := promptCacheConfigInt(values["min_tokens"]); ok && value >= 1 && value <= 1000000 {
		p.cfg.MinTokens = value
	}
	if value, ok := promptCacheConfigInt(values["circuit_failures"]); ok && value >= 1 && value <= 100 {
		p.cfg.CircuitFailures = value
	}
	if value, ok := promptCacheConfigInt(values["cold_wait_max_ms"]); ok && value >= 1 && value <= 500 {
		p.cfg.ColdWaitMaxMS = value
	}
	if thresholds, ok := values["model_min_tokens"].(map[string]any); ok {
		if value, ok := promptCacheConfigInt(thresholds[model]); ok && value >= 1 && value <= 1000000 {
			p.cfg.MinTokens = value
		}
	}
}

func promptCacheConfigInt(value any) (int, bool) {
	maxInt := int64(^uint(0) >> 1)
	minInt := -maxInt - 1
	switch value := value.(type) {
	case int:
		return value, true
	case int64:
		if value < minInt || value > maxInt {
			return 0, false
		}
		return int(value), true
	case float64:
		if value < float64(minInt) || value >= float64(maxInt)+1 {
			return 0, false
		}
		if value == float64(int(value)) {
			return int(value), true
		}
	}
	return 0, false
}
func (s *GatewayService) BeginPromptCache(c *gin.Context, api *APIKey, model string, body []byte) func() {
	return s.promptRouter.begin(c, api, model, body, s.cfg, s.channelService, s.cache)
}
func (s *OpenAIGatewayService) BeginPromptCache(c *gin.Context, api *APIKey, model string, body []byte) func() {
	return s.promptRouter.begin(c, api, model, body, s.cfg, s.channelService, s.cache)
}
func (router *promptRouter) begin(c *gin.Context, api *APIKey, model string, body []byte, cfg *config.Config, channels *ChannelService, cache GatewayCache) func() {
	noop := func() {}
	if cfg == nil || api == nil || c == nil || c.Request == nil {
		return noop
	}
	root := parseRawJSONView(body)
	// References and opaque reasoning state are owned by one upstream account.
	if root.Get("previous_response_id").Exists() || root.Get("conversation").Exists() || root.Get("cachedContent").Exists() || root.Get("cached_content").Exists() || promptFieldPresent(body, "encrypted_content") || promptFieldPresent(body, "thoughtSignature") || promptFieldPresent(body, "signature") || root.Get("input.#(type==\"item_reference\")").Exists() {
		return noop
	}
	p := &promptRequest{cfg: cfg.PromptCache, router: router, group: derefGroupID(api.GroupID), model: model, oneHour: cfg.PromptCache.AnthropicTTL == "1h"}
	p.store, _ = cache.(PromptBindingStore)
	// Never call loadCache on the request path: a cold snapshot must not trigger SQL.
	if channels != nil {
		snapshot, _ := channels.cache.Load().(*channelCache)
		if snapshot != nil && snapshot.channelByGroupID[p.group] != nil {
			values, _ := snapshot.channelByGroupID[p.group].FeaturesConfig["prompt_cache"].(map[string]any)
			p.applyOverrides(values, model)
			groups, _ := values["groups"].(map[string]any)
			override, _ := groups[strconv.FormatInt(p.group, 10)].(map[string]any)
			p.applyOverrides(override, model)
		}
	}
	if !p.cfg.Enabled {
		return noop
	}
	if p.cfg.StickyTTL <= 0 || p.cfg.StickyTTL > 86400 {
		p.cfg.StickyTTL = 600
	}
	if p.cfg.MinTokens <= 0 || p.cfg.MinTokens > 1000000 {
		p.cfg.MinTokens = 1024
	}
	if p.cfg.CircuitFailures <= 0 {
		p.cfg.CircuitFailures = 3
	}
	p.markers = promptFieldPresent(body, "cache_control")
	p.explicitKey = strings.Clone(root.Get("prompt_cache_key").Raw)
	p.retention = strings.Clone(root.Get("prompt_cache_retention").Raw)
	user := strconv.FormatInt(api.UserID, 10)
	p.hint, p.prefix = promptPrefix(body, user, model, p.cfg.ToolsSort)
	session := strings.TrimSpace(c.GetHeader("session_id"))
	if session == "" {
		session = strings.TrimSpace(c.GetHeader("x-claude-session-id"))
	}
	if session == "" {
		session = root.Get("prompt_cache_key").Str
	}
	if session == "" {
		session = "prefix:" + p.prefix
	} else {
		session = "session:" + session
	}
	p.key = promptHash(user, strconv.FormatInt(p.group, 10), model, session)
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), promptContextKey{}, p))
	return func() {
		if p.release != nil {
			p.release()
		}
	}
}
func (p *promptRequest) ttl() time.Duration { return time.Duration(p.cfg.StickyTTL) * time.Second }

// Called on the provider payload, before signing, compression and request creation.
func preparePrompt(ctx context.Context, a *Account, body []byte, protocol string) []byte {
	p := promptFrom(ctx)
	if p == nil || !promptAccount(a) {
		return body
	}
	if p.cfg.ToolsSort {
		var changed bool
		body, changed = sortedPromptTools(body)
		p.metrics.ToolsSorted = p.metrics.ToolsSorted || changed
	}
	switch protocol {
	case "anthropic":
		if !p.cfg.AnthropicAuto || p.markers || promptFieldPresent(body, "cache_control") || !longPrompt(body, p.cfg.MinTokens, true) {
			return body
		}
		hour := p.oneHour && p.cfg.AnthropicTTL == "1h" && (!a.IsBedrock() || isBedrockClaude45OrNewer(promptTarget(a, p.model).Model))
		body, p.metrics.AutoCacheBreakpoint = addPromptBreakpoints(body, hour)
	case "openai":
		if a.Platform != PlatformOpenAI || a.UsesOpenAICodexProtocol() {
			return body
		}
		if p.retention != "" && gjson.GetBytes(body, "prompt_cache_retention").Raw != p.retention {
			body, _ = sjson.SetRawBytes(body, "prompt_cache_retention", []byte(p.retention))
		}
		if p.explicitKey != "" {
			if gjson.GetBytes(body, "prompt_cache_key").Raw != p.explicitKey {
				body, _ = sjson.SetRawBytes(body, "prompt_cache_key", []byte(p.explicitKey))
			}
			return body
		}
		if !p.cfg.OpenAIAuto || !p.allowOpenAI || gjson.GetBytes(body, "prompt_cache_key").Exists() || !longPrompt(body, p.cfg.MinTokens, false) {
			return body
		}
		if updated, err := sjson.SetBytes(body, "prompt_cache_key", p.hint); err == nil {
			body = updated
			p.metrics.AutoPromptCacheKey = true
		}
	}
	return body
}
