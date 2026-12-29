package service

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/cespare/xxhash/v2"
)

func promptTarget(a *Account, model string) promptBinding {
	domain, _ := a.Extra["cache_domain"].(string)
	domain = strings.TrimSpace(domain)
	scope := a.Platform + "/api"
	if domain == "" || len(domain) > 128 {
		domain = strconv.FormatInt(a.ID, 10)
		scope += "/account"
	}
	mapped, matched := a.ResolveMappedModel(model)
	switch {
	case a.IsBedrock():
		scope += "/bedrock/" + bedrockRuntimeRegion(a)
		if resolved, ok := ResolveBedrockModelID(a, model); ok {
			mapped = resolved
		}
	case a.IsVertexServiceAccount():
		if a.Platform == PlatformAnthropic && !matched {
			mapped = normalizeVertexAnthropicModelID(claude.NormalizeModelID(model))
		}
		scope += "/vertex/" + a.VertexProjectID() + "/" + a.VertexLocation(mapped)
	case a.Platform == PlatformOpenAI:
		mapped = normalizeOpenAIModelForUpstream(a, mapped)
	}
	return promptBinding{domain, mapped, scope}
}
func (p *promptRequest) matches(b promptBinding) bool {
	return p.primary.Domain == b.Domain && p.primary.Scope == b.Scope && (!p.cfg.ModelPinning || p.primary.Model == b.Model)
}
func promptRouting(ctx context.Context, group *int64) *promptRequest {
	p := promptFrom(ctx)
	if p == nil || !p.cfg.DomainRouting || p.group != derefGroupID(group) {
		return nil
	}
	return p
}

func (p *promptRequest) markAttempted(id int64) {
	if p == nil || id <= 0 {
		return
	}
	if p.attempted == nil {
		p.attempted = make(map[int64]struct{})
	}
	p.attempted[id] = struct{}{}
}

// The scheduler still decides eligibility, concurrency, weights and queueing.
// Partition only within an existing priority, never promote a lower tier.
func (p *promptRequest) tiers(ctx context.Context, groups [][]Account, model string, excluded map[int64]struct{}) [][]Account {
	if p == nil || len(groups) == 0 {
		return groups
	}
	if model != "" {
		p.model = model
	}
	targets := make(map[int64]promptBinding)
	for _, group := range groups {
		for i := range group {
			a := &group[i]
			if !promptAccount(a) {
				return groups
			}
			targets[a.ID] = promptTarget(a, p.model)
		}
	}
	if !p.loaded {
		p.loaded = true
		p.binding = p.exchange(ctx, promptBinding{})
		p.primary = p.binding
		if p.primary.Domain == "" && p.cfg.ColdAnchor {
			// Rendezvous hashing assigns one vote per unique cache domain and
			// resolved model scope, regardless of how many keys that domain has.
			var best uint64
			for _, group := range groups {
				seen := make(map[promptBinding]struct{})
				for i := range group {
					a := &group[i]
					if _, skip := excluded[a.ID]; skip || !a.IsModelSupported(p.model) {
						continue
					}
					b := targets[a.ID]
					if _, duplicate := seen[b]; duplicate {
						continue
					}
					seen[b] = struct{}{}
					weight := xxhash.Sum64String(p.key + b.wire())
					if p.primary.Domain == "" || weight > best {
						best = weight
						p.primary = b
					}
				}
				if p.primary.Domain != "" {
					break
				}
			}
			p.coldStart(ctx)
		}
	}
	if p.primary.Domain == "" {
		return groups
	}
	if len(p.members) == 0 {
		for _, group := range groups {
			for i := range group {
				a := &group[i]
				if _, skip := excluded[a.ID]; skip || !a.IsModelSupported(p.model) {
					continue
				}
				if p.matches(targets[a.ID]) {
					p.members = append(p.members, a.ID)
				}
			}
		}
	}
	domainRateLimited := len(p.members) > 0
	for _, id := range p.members {
		if _, rateLimited := p.retryableFailures[id]; !rateLimited {
			domainRateLimited = false
			break
		}
	}
	boundPriority, boundPrioritySet := 0, false
	boundPresent := false
	for _, group := range groups {
		for i := range group {
			a := &group[i]
			if !a.IsModelSupported(p.model) || !p.matches(targets[a.ID]) {
				continue
			}
			boundPresent = true
			if !boundPrioritySet || a.Priority < boundPriority {
				boundPriority, boundPrioritySet = a.Priority, true
			}
		}
	}
	var result [][]Account
	for _, group := range groups {
		var home, other []Account
		for i := range group {
			a := &group[i]
			if _, skip := excluded[a.ID]; skip || !a.IsModelSupported(p.model) {
				continue
			}
			if p.capacityFallback {
				if _, tried := p.attempted[a.ID]; tried {
					continue
				}
			}
			b := targets[a.ID]
			// Account priority outranks a stale lower-priority cache binding.
			// Keep the lower-domain binding intact so it remains the fallback when
			// the higher-priority tier is unavailable.
			if boundPrioritySet && a.Priority < boundPriority {
				home = append(home, *a)
				continue
			}
			if p.matches(b) {
				home = append(home, *a)
				continue
			}
			// Never silently swap snapshots inside a bound domain. A provider
			// fallback is temporary and only permitted by the overflow policy.
			if b.Scope == p.primary.Scope && b.Domain == p.primary.Domain && !p.tripped {
				continue
			}
			if (p.cfg.Overflow && (domainRateLimited || !boundPresent)) || p.capacityFallback || p.transientFailure || p.tripped {
				other = append(other, *a)
			}
		}
		// Keep the bound cache domain ahead of same-priority fallback domains.
		// They must remain separate scheduler passes so load ranking cannot pick
		// a lower-affinity domain while a home-domain account still has capacity.
		if len(home) > 0 {
			result = append(result, home)
		}
		if len(other) > 0 {
			result = append(result, other)
		}
	}
	return result
}

type promptFailure struct {
	count int
	last  time.Time
}

// A single bad credential must not evict an organization shared by healthy
// keys. Keep the failure window bounded, separate from the routing TTL.
func (p *promptRequest) outcome(ctx context.Context, id int64, hard bool) bool {
	if store, ok := p.store.(PromptFailureStore); ok {
		key := promptHash(p.key, p.primary.wire())
		bounded, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
		tripped, err := store.PromptFailure(bounded, key, id, hard, p.members, p.cfg.CircuitFailures, time.Minute)
		cancel()
		if err == nil {
			// Redis is authoritative while reachable. Discard any local fallback
			// history so a later Redis outage cannot revive stale failures.
			p.clearLocalOutcomes()
			return tripped
		}
	}
	return p.outcomeLocal(id, hard)
}

func (p *promptRequest) clearLocalOutcomes() {
	r := p.router
	r.mu.Lock()
	if r.failures == nil {
		r.mu.Unlock()
		return
	}
	delete(r.failures, p.primary)
	r.mu.Unlock()
}

func (p *promptRequest) outcomeLocal(id int64, hard bool) bool {
	r := p.router
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failures == nil {
		r.failures = make(map[promptBinding]map[int64]promptFailure)
	}
	failed := r.failures[p.primary]
	if !hard {
		delete(failed, id)
		if len(failed) == 0 {
			delete(r.failures, p.primary)
		}
		return false
	}
	now := time.Now()
	if failed == nil {
		if len(r.failures) >= 4096 {
			for key := range r.failures {
				delete(r.failures, key)
				break
			}
		}
		failed = make(map[int64]promptFailure)
		r.failures[p.primary] = failed
	}
	item := failed[id]
	if now.Sub(item.last) > time.Minute {
		item.count = 0
	}
	item.count++
	item.last = now
	failed[id] = item
	for _, member := range p.members {
		if failed[member].count < p.cfg.CircuitFailures || now.Sub(failed[member].last) > time.Minute {
			return false
		}
	}
	return item.count >= p.cfg.CircuitFailures
}

type PromptCacheMetrics struct {
	// Nil preserves historical records that predate policy diagnostics.
	PolicyApplied       *bool  `json:"policy_applied,omitempty"`
	SkipReason          string `json:"skip_reason,omitempty"`
	CacheDomain         string `json:"cache_domain"`
	ResolvedModel       string `json:"resolved_model"`
	StickyHit           bool   `json:"sticky_hit"`
	OverflowUsed        bool   `json:"overflow_used"`
	ToolsSorted         bool   `json:"tools_sorted"`
	AutoCacheBreakpoint bool   `json:"auto_cache_breakpoint"`
	AutoPromptCacheKey  bool   `json:"auto_prompt_cache_key"`
	InputTokens         int    `json:"input_tokens"`
	CacheReadTokens     int    `json:"cache_read_tokens"`
	CacheCreationTokens int    `json:"cache_creation_tokens"`
	TTFT                *int   `json:"ttft_ms"`
}

// Freeze the provider's raw usage before asynchronous billing or synthetic
// cache discounts can change the reported input/cache split.
func FinishPromptAttempt(ctx context.Context, a *Account, result any, err error) {
	if ctx == nil || !promptAccount(a) {
		return
	}
	var target promptBinding
	var m PromptCacheMetrics
	p := promptFrom(ctx)
	if p != nil {
		target = promptTarget(a, p.model)
		m = p.takePromptMetrics()
	} else {
		skip, ok := ctx.Value(promptContextKey{}).(skippedPromptPolicy)
		if !ok || err != nil {
			return
		}
		target = promptTarget(a, skip.model)
		m.SkipReason = skip.reason
	}
	if err != nil {
		var upstream *UpstreamFailoverError
		var timeout net.Error
		hard := errors.As(err, &timeout) && timeout.Timeout() && ctx.Err() == nil
		if errors.As(err, &upstream) {
			status := upstream.StatusCode
			hard = status == 401 || status == 403 || status >= 500 && status <= 599
			if status >= 500 && status <= 599 && p.loaded && p.matches(target) {
				p.transientFailure = true
			}
			if status == 429 && p.loaded {
				upstream.RetryableOnSameAccount = false
				if p.matches(target) {
					if p.retryableFailures == nil {
						p.retryableFailures = make(map[int64]struct{})
					}
					p.retryableFailures[a.ID] = struct{}{}
				}
			}
		}
		if errors.As(err, &timeout) && timeout.Timeout() && ctx.Err() == nil && p.loaded && p.matches(target) {
			p.transientFailure = true
		}
		if p.loaded && p.matches(target) {
			p.tripped = p.outcome(ctx, a.ID, hard)
		}
		return
	}
	m.CacheDomain = target.Domain
	m.ResolvedModel = target.Model
	var dest **PromptCacheMetrics
	switch v := result.(type) {
	case *ForwardResult:
		if v == nil {
			return
		}
		dest = &v.PromptCache
		m.TTFT = v.FirstTokenMs
		m.InputTokens = v.Usage.InputTokens
		m.CacheReadTokens = v.Usage.CacheReadInputTokens
		m.CacheCreationTokens = v.Usage.CacheCreationInputTokens
		if v.UpstreamModel != "" {
			m.ResolvedModel = v.UpstreamModel
		}
	case *OpenAIForwardResult:
		if v == nil {
			return
		}
		dest = &v.PromptCache
		m.TTFT = v.FirstTokenMs
		m.InputTokens = v.Usage.InputTokens
		m.CacheReadTokens = v.Usage.CacheReadInputTokens
		m.CacheCreationTokens = v.Usage.CacheCreationInputTokens
		if v.UpstreamModel != "" {
			m.ResolvedModel = v.UpstreamModel
		}
	default:
		return
	}
	target.Model = m.ResolvedModel
	if p != nil && p.loaded {
		m.StickyHit = p.binding.Domain != "" && p.matches(target)
		m.OverflowUsed = p.primary.Domain != "" && !p.matches(target)
		if p.matches(target) {
			p.outcome(ctx, a.ID, false)
		}
		if p.binding.Domain == "" {
			// A cold-start anchor is only persisted after a successful request
			// on the anchored domain, unless its circuit has tripped and a
			// fallback succeeded. A temporary 429 overflow must not replace it.
			if p.primary.Domain == "" || p.matches(target) || p.tripped && m.OverflowUsed {
				p.binding = p.exchange(ctx, target)
			}
		} else if p.tripped && m.OverflowUsed {
			p.binding = p.exchange(ctx, target)
		}
	}
	if p == nil || p.cfg.Metrics {
		applied := p != nil
		m.PolicyApplied = &applied
		*dest = &m
		slog.InfoContext(ctx, "gateway.prompt_cache",
			"policy_applied", applied, "skip_reason", m.SkipReason,
			"cache_domain", m.CacheDomain, "resolved_model", m.ResolvedModel,
			"sticky_hit", m.StickyHit, "overflow_used", m.OverflowUsed, "tools_sorted", m.ToolsSorted,
			"auto_cache_breakpoint", m.AutoCacheBreakpoint, "auto_prompt_cache_key", m.AutoPromptCacheKey,
			"input_tokens", m.InputTokens, "cache_read_tokens", m.CacheReadTokens,
			"cache_creation_tokens", m.CacheCreationTokens, "ttft_ms", m.TTFT)
	}
}
