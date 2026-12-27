package service

import (
	"context"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
)

type openAIWSPromptCacheStateContextKey struct{}
type openAIWSPromptCacheTurnPolicyContextKey struct{}

type openAIWSPromptCacheState struct {
	mu sync.Mutex

	explicitKeyRaw string
	hasExplicitKey bool
	retentionRaw   string
	hasRetention   bool
}

// openAIWSPromptCacheTurnPolicy describes the cache fields to apply to one
// response.create frame. Raw JSON values preserve explicit null and empty
// strings for that frame. Only valid non-empty strings are retained for
// frames that omit a field later in the session.
type openAIWSPromptCacheTurnPolicy struct {
	explicitKeyRaw string
	hasExplicitKey bool
	retentionRaw   string
	hasRetention   bool
}

func withOpenAIWSPromptCacheState(ctx context.Context) context.Context {
	if ctx == nil || promptFrom(ctx) == nil {
		return ctx
	}
	if _, ok := ctx.Value(openAIWSPromptCacheStateContextKey{}).(*openAIWSPromptCacheState); ok {
		return ctx
	}
	return context.WithValue(ctx, openAIWSPromptCacheStateContextKey{}, &openAIWSPromptCacheState{})
}

func openAIWSPromptCacheTurnContext(ctx context.Context, rawClientPayload []byte) context.Context {
	if ctx == nil || promptFrom(ctx) == nil {
		return ctx
	}
	state, ok := ctx.Value(openAIWSPromptCacheStateContextKey{}).(*openAIWSPromptCacheState)
	if !ok || state == nil {
		return ctx
	}

	key := gjson.GetBytes(rawClientPayload, "prompt_cache_key")
	retention := gjson.GetBytes(rawClientPayload, "prompt_cache_retention")
	state.mu.Lock()
	if key.Type == gjson.String && strings.TrimSpace(key.String()) != "" {
		state.explicitKeyRaw = strings.Clone(key.Raw)
		state.hasExplicitKey = true
	}
	if retention.Type == gjson.String && strings.TrimSpace(retention.String()) != "" {
		state.retentionRaw = strings.Clone(retention.Raw)
		state.hasRetention = true
	}

	policy := openAIWSPromptCacheTurnPolicy{}
	if key.Exists() {
		policy.explicitKeyRaw = strings.Clone(key.Raw)
		policy.hasExplicitKey = true
	} else if state.hasExplicitKey {
		policy.explicitKeyRaw = state.explicitKeyRaw
		policy.hasExplicitKey = true
	}
	if retention.Exists() {
		policy.retentionRaw = strings.Clone(retention.Raw)
		policy.hasRetention = true
	} else if state.hasRetention {
		policy.retentionRaw = state.retentionRaw
		policy.hasRetention = true
	}
	state.mu.Unlock()

	return context.WithValue(ctx, openAIWSPromptCacheTurnPolicyContextKey{}, policy)
}

func openAIWSPromptCacheTurnPolicyFromContext(ctx context.Context) (openAIWSPromptCacheTurnPolicy, bool) {
	if ctx == nil {
		return openAIWSPromptCacheTurnPolicy{}, false
	}
	policy, ok := ctx.Value(openAIWSPromptCacheTurnPolicyContextKey{}).(openAIWSPromptCacheTurnPolicy)
	return policy, ok
}
