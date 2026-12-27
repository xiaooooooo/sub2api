package service

import (
	"bytes"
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
// see exactly the same bytes. Passthrough only normalizes session headers.
func (s *OpenAIGatewayService) relaySession(c *gin.Context, account *Account, target string, body []byte, preserveBody bool) ([]byte, string) {
	// A retry on a different host shares the same Gin context.
	if c != nil {
		c.Set(openAIRelayCacheKeyInjected, false)
		c.Set(openAIRelayCacheDecision, "skipped")
	}
	if s == nil || s.cfg == nil || c == nil || account == nil || !account.IsOpenAIApiKey() || account.UsesOpenAICodexProtocol() {
		return body, ""
	}
	promptActive := false
	if c.Request != nil && promptFrom(c.Request.Context()) != nil {
		if !preserveBody {
			prepared := preparePrompt(c.Request.Context(), account, body, "openai")
			promptActive = !bytes.Equal(prepared, body)
			body = prepared
		}
		promptActive = promptActive || gjson.GetBytes(body, "prompt_cache_key").Exists()
	}
	tuning := s.cfg.Tuning()
	if !tuning.CacheEnabled && !promptActive {
		return body, ""
	}
	apiKeyID := getAPIKeyIDFromContext(c)
	if apiKeyID <= 0 || c.Request == nil || c.Request.URL == nil || !strings.HasSuffix(strings.TrimRight(c.Request.URL.Path, "/"), "/responses") {
		return body, ""
	}
	endpoint, err := url.Parse(target)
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
	updated, id, decision := prepareOpenAIRelaySession(apiKeyID, explicitOpenAIHeaderSessionID(c), body, fields, preserveBody || paused)
	if paused {
		decision = "paused"
	}
	c.Set(openAIRelayCacheKeyInjected, decision == "injected")
	c.Set(openAIRelayCacheDecision, decision)
	return updated, id
}

func relayCacheTarget(accountID int64, endpoint *url.URL, model string) config.PauseTarget {
	return config.PauseTarget{Feature: "cache", AccountID: accountID, Host: strings.ToLower(endpoint.Scheme + "://" + endpoint.Host), Model: model}
}

func (s *OpenAIGatewayService) pauseRelayCacheKey(accountID int64, endpoint *url.URL, body []byte) {
	target := relayCacheTarget(accountID, endpoint, gjson.GetBytes(body, "model").String())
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
