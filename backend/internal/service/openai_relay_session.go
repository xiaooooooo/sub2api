package service

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	openAIRelayCacheKeyInjected = "openai_relay_cache_key_injected"
	openAIRelayCacheDecision    = "openai_relay_cache_decision"
	openAIInboundCacheKey       = "openai_inbound_cache_key_present"
)

// relaySession prepares the wire body before NewRequest so retries and gzip
// see exactly the same bytes. Passthrough disables legacy key injection.
func (s *OpenAIGatewayService) relaySession(ctx context.Context, c *gin.Context, account *Account, target string, body []byte, preserveBody bool) ([]byte, string) {
	// A retry on a different host shares the same Gin context.
	if c != nil {
		c.Set(openAIRelayCacheKeyInjected, false)
		c.Set(openAIRelayCacheDecision, "skipped")
	}
	if s == nil || s.cfg == nil || c == nil || c.Request == nil || account == nil || !account.IsOpenAIApiKey() || account.UsesOpenAICodexProtocol() {
		return body, ""
	}
	if ctx == nil {
		ctx = c.Request.Context()
	}
	p := promptFrom(ctx)
	promptActive := false
	injected := false
	pausedSeed := ""
	endpoint, err := url.Parse(target)
	if p != nil {
		// WS ingress may already have prepared the same body before this HTTP build.
		// Keep its metric only while that automatic key is still on the wire.
		autoKeyPrepared := p.promptMetricsSnapshot().AutoPromptCacheKey &&
			promptExplicitKeyForTurn(ctx, p) == "" &&
			gjson.GetBytes(body, "prompt_cache_key").Str == p.hint
		if err == nil && p.allowOpenAI {
			target := relayCacheTarget(account.ID, endpoint, gjson.GetBytes(body, "model").Str)
			if p.rejectedPromptKeyTarget() == target || s.cfg.GatewayPauses.Active(target) {
				if autoKeyPrepared {
					if updated, deleteErr := sjson.DeleteBytes(body, "prompt_cache_key"); deleteErr == nil {
						body = updated
						autoKeyPrepared = false
					}
				}
				if p.eligibleForAutoKeyWithExplicitKey(account, body, promptExplicitKeyForTurn(ctx, p)) {
					// Keep the same isolated session even when the body key is rejected.
					pausedSeed = p.hint
				}
			}
		}
		p.updatePromptMetrics(func(metrics *PromptCacheMetrics) { metrics.AutoPromptCacheKey = autoKeyPrepared })
		body = preparePromptWithKeyPolicy(ctx, account, body, "openai", pausedSeed != "")
		injected = p.promptMetricsSnapshot().AutoPromptCacheKey
		if injected {
			c.Set(openAIRelayCacheKeyInjected, true)
			c.Set(openAIRelayCacheDecision, "injected")
		}
		// Keep the caller's preserveBody choice. An automatic or explicit key is
		// already present in body and prepareOpenAIRelaySession will preserve it.
		// When no Prompt Cache key is present, the legacy relay policy still needs
		// to be able to inject its configured key for ordinary forward requests.
		promptActive = injected || pausedSeed != "" || gjson.GetBytes(body, "prompt_cache_key").Exists()
	}
	tuning := s.cfg.Tuning()
	if !tuning.CacheEnabled && !promptActive {
		return body, ""
	}
	apiKeyID := getAPIKeyIDFromContext(c)
	if apiKeyID <= 0 || c.Request.URL == nil || !strings.HasSuffix(strings.TrimRight(c.Request.URL.Path, "/"), "/responses") {
		return body, ""
	}
	if err != nil || !isCustomOpenAITierEndpoint(target) || !strings.HasSuffix(strings.TrimRight(endpoint.Path, "/"), "/responses") {
		return body, ""
	}
	auto := promptActive || tuning.CacheAuto && endpoint.Scheme == "https" && endpoint.Hostname() != "" && endpoint.User == nil
	if !auto && !slices.ContainsFunc(tuning.CacheHosts, func(host string) bool {
		return strings.EqualFold(strings.TrimSpace(host), endpoint.Hostname())
	}) {
		return body, ""
	}
	fields, direct, ok := scanOpenAISessionRootFields(body)
	if !ok || !direct || !shouldAutoInjectPromptCacheKeyForCompat(fields.model.String()) {
		c.Set(openAIRelayCacheDecision, "unsupported")
		return body, ""
	}
	paused := !preserveBody && !fields.promptCacheKey.Exists() && s.cfg.GatewayPauses.Active(relayCacheTarget(account.ID, endpoint, fields.model.String()))
	seed := explicitOpenAIHeaderSessionID(c)
	if seed == "" {
		seed = pausedSeed
	}
	updated, id, decision := prepareOpenAIRelaySession(apiKeyID, seed, body, fields, preserveBody || paused)
	if paused || pausedSeed != "" {
		decision = "paused"
	} else if injected {
		decision = "injected"
	}
	c.Set(openAIRelayCacheKeyInjected, decision == "injected")
	c.Set(openAIRelayCacheDecision, decision)
	return updated, id
}

func relayCacheTarget(accountID int64, endpoint *url.URL, model string) config.PauseTarget {
	return config.PauseTarget{Feature: "cache", AccountID: accountID, Host: strings.ToLower(endpoint.Scheme + "://" + endpoint.Host), Model: model}
}

func (s *OpenAIGatewayService) pauseRelayCacheKey(ctx context.Context, c *gin.Context, accountID int64, endpoint *url.URL, body []byte) {
	target := relayCacheTarget(accountID, endpoint, gjson.GetBytes(body, "model").String())
	if ctx == nil && c != nil && c.Request != nil {
		ctx = c.Request.Context()
	}
	if p := promptFrom(ctx); p != nil {
		p.setRejectedPromptKeyTarget(target)
	}
	s.cfg.GatewayPauses.Record(target, time.Now().Add(24*time.Hour))
}

func prepareOpenAIRelaySession(apiKeyID int64, seed string, body []byte, fields openAISessionRootFields, preserveBody bool) (wire []byte, id string, decision string) {
	if seed == "" && fields.promptCacheKey.Type == gjson.String {
		seed = strings.TrimSpace(fields.promptCacheKey.String())
	}
	if seed == "" {
		seed, _ = deriveOpenAIBodySessionHashes(body, false)
	}
	id = isolateOpenAISessionID(apiKeyID, seed)
	if fields.promptCacheKey.Exists() {
		return body, id, "existing"
	}
	if preserveBody {
		return body, id, "preserved"
	}
	if id == "" {
		return body, id, "no_session"
	}
	updated, err := sjson.SetBytes(body, "prompt_cache_key", id)
	if err != nil {
		return body, "", "injection_failed"
	}
	return updated, id, "injected"
}

func applyOpenAIRelaySession(headers http.Header, id string) {
	if id == "" {
		return
	}
	// A raw client alias may outrank session_id on the next relay.
	for _, name := range explicitOpenAIHeaderSessionNames {
		headers.Del(name)
	}
	headers.Set("session_id", id)
	headers.Set("conversation_id", id)
}
