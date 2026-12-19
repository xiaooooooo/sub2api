package service

import (
	"net/http"
	"net/url"
	"strings"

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
	if s == nil || s.cfg == nil || len(s.cfg.Gateway.OpenAIRelaySessionHosts) == 0 || account == nil || !account.IsOpenAIApiKey() || account.UsesOpenAICodexProtocol() {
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
	for _, host := range s.cfg.Gateway.OpenAIRelaySessionHosts {
		if strings.EqualFold(strings.TrimSpace(host), endpoint.Hostname()) {
			updated, id, decision := prepareOpenAIRelaySession(apiKeyID, explicitOpenAIHeaderSessionID(c), body, preserveBody)
			c.Set(openAIRelayCacheKeyInjected, decision == "injected")
			c.Set(openAIRelayCacheDecision, decision)
			return updated, id
		}
	}
	return body, ""
}

func prepareOpenAIRelaySession(apiKeyID int64, seed string, body []byte, preserveBody bool) (wire []byte, id string, decision string) {
	fields, direct, ok := scanOpenAISessionRootFields(body)
	if !ok || !direct || !shouldAutoInjectPromptCacheKeyForCompat(fields.model.String()) {
		return body, "", "unsupported"
	}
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
