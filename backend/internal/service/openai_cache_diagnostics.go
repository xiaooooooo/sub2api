package service

import (
	"context"
	"hash/maphash"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

const cacheDiagnosticAccountEnv = "SUB2API_OPENAI_CACHE_DIAGNOSTICS_ACCOUNT_ID"

// Process-local fingerprints are only used for equality. Never log them or
// retain the source JSON, session header, cache key or tool definitions.
var cacheDiagnosticSeed = maphash.MakeSeed()
var openAICacheHistory = cacheDiagnosticHistory{entries: make(map[cacheDiagnosticScope]cacheDiagnosticSample)}

type cacheDiagnosticScope struct {
	account, apiKey, group int64
	session, model         uint64
}

type cacheFingerprint struct {
	key, instructions, tools, options, breakpoints, format, previousResponse, model uint64
	input                                                                           uint64
	items                                                                           int
	hasKey                                                                          bool
}

func cacheDigest(value string) uint64 { return maphash.String(cacheDiagnosticSeed, value) }

// Compare only the old items when the client appends a turn. Also fingerprint
// the full new history so the next turn can use it without retaining any items.
func fingerprintCacheRequest(body []byte, previous cacheFingerprint) (cacheFingerprint, bool) {
	// Walk the large input array only once while locating top-level fields.
	// Keep the first occurrence, as gjson.Get does, and ignore unknown keys.
	fields := make(map[string]gjson.Result, 11)
	gjson.ParseBytes(body).ForEach(func(k, v gjson.Result) bool {
		name := k.String()
		switch name {
		case "model", "tools", "instructions", "text", "response_format", "previous_response_id", "input",
			"prompt_cache_key", "prompt_cache_options", "prompt_cache_retention", "prompt_cache_breakpoint":
			if _, seen := fields[name]; !seen {
				fields[name] = v
			}
		}
		return true
	})
	key := strings.TrimSpace(fields["prompt_cache_key"].String())
	f := cacheFingerprint{
		key: cacheDigest(key), hasKey: key != "", model: cacheDigest(fields["model"].String()),
		tools: cacheDigest(fields["tools"].Raw), instructions: cacheDigest(fields["instructions"].Raw),
		options:          cacheDigest(fields["prompt_cache_options"].Raw + "|" + fields["prompt_cache_retention"].Raw),
		format:           cacheDigest(fields["text"].Get("format").Raw + "|" + fields["response_format"].Raw),
		previousResponse: cacheDigest(fields["previous_response_id"].Raw),
	}
	var history, marks maphash.Hash
	history.SetSeed(cacheDiagnosticSeed)
	marks.SetSeed(cacheDiagnosticSeed)
	// maphash guarantees WriteString and WriteByte never fail.
	_, _ = marks.WriteString(fields["prompt_cache_breakpoint"].Raw)
	input := fields["input"]
	if !input.IsArray() {
		f.items = -1
		f.input = cacheDigest(input.Raw)
		f.breakpoints = marks.Sum64()
		return f, previous.items != f.items || previous.input != f.input
	}
	changed := previous.items != 0
	input.ForEach(func(_, item gjson.Result) bool {
		_, _ = history.WriteString(item.Raw)
		_ = history.WriteByte(0)
		if mark := item.Get("prompt_cache_breakpoint"); mark.Exists() {
			_, _ = marks.WriteString(strconv.Itoa(f.items))
			_, _ = marks.WriteString(mark.Raw)
			_ = marks.WriteByte(0)
		}
		f.items++
		if f.items == previous.items {
			changed = history.Sum64() != previous.input
		}
		return true
	})
	f.input = history.Sum64()
	f.breakpoints = marks.Sum64()
	return f, changed
}

func (f cacheFingerprint) changes(old cacheFingerprint, historyChanged bool) []string {
	var fields []string
	if f.key != old.key {
		fields = append(fields, "prompt_cache_key")
	}
	if f.instructions != old.instructions {
		fields = append(fields, "instructions")
	}
	if f.tools != old.tools {
		fields = append(fields, "tools")
	}
	if f.options != old.options {
		fields = append(fields, "cache_options")
	}
	if f.breakpoints != old.breakpoints {
		fields = append(fields, "breakpoints")
	}
	if f.format != old.format {
		fields = append(fields, "output_format")
	}
	if f.previousResponse != old.previousResponse {
		fields = append(fields, "previous_response_id")
	}
	if f.model != old.model {
		fields = append(fields, "model")
	}
	if historyChanged {
		fields = append(fields, "input")
	}
	return fields
}

type cacheDiagnosticHistory struct {
	nextSequence uint64
	mu           sync.Mutex
	entries      map[cacheDiagnosticScope]cacheDiagnosticSample
}

type cacheDiagnosticSample struct {
	sequence          uint64
	started           time.Time
	inbound, outbound cacheFingerprint
	input, cached     int
}

type cacheDiagnostic struct {
	scope                 cacheDiagnosticScope
	prior, current        cacheDiagnosticSample
	inChanged, outChanged bool
	readDrop              *bool // nil if there was no comparable baseline
}

func (h *cacheDiagnosticHistory) begin(c *gin.Context, account *Account, body []byte) *cacheDiagnostic {
	target := os.Getenv(cacheDiagnosticAccountEnv)
	if target == "" || account == nil || account.ID <= 0 || target != strconv.FormatInt(account.ID, 10) || !account.IsOpenAIApiKey() || account.IsOpenAIPassthroughEnabled() {
		return nil
	}
	session := ExtractClientSessionID(c)
	if session == "" || GetOpenAIClientTransport(c) != OpenAIClientTransportHTTP || !strings.HasSuffix(strings.TrimRight(c.Request.URL.Path, "/"), "/responses") {
		return nil
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 {
		return nil
	}
	scope := cacheDiagnosticScope{account: account.ID, apiKey: key.ID, session: cacheDigest(session), model: cacheDigest(gjson.GetBytes(body, "model").String())}
	if key.GroupID != nil {
		scope.group = *key.GroupID
	}
	d := &cacheDiagnostic{scope: scope}
	h.mu.Lock()
	// Requests can share a clock tick. Use the snapshot order to distinguish
	// them even if an earlier stream finishes after a later one.
	h.nextSequence++
	d.current.sequence = h.nextSequence
	d.current.started = time.Now()
	d.prior = h.entries[scope]
	h.mu.Unlock()
	d.current.inbound, d.inChanged = fingerprintCacheRequest(body, d.prior.inbound)
	return d
}

// Keep only the most recent successful request per scope. If two requests
// overlap, don't compare against a baseline that changed while in flight.
func (h *cacheDiagnosticHistory) record(d *cacheDiagnostic, usage *OpenAIUsage) bool {
	if usage == nil || usage.InputTokens <= 0 {
		return false
	}
	d.current.input, d.current.cached = usage.InputTokens, usage.CacheReadInputTokens
	h.mu.Lock()
	defer h.mu.Unlock()
	latest, found := h.entries[d.scope]
	if found && latest.sequence >= d.current.sequence {
		return false
	}
	if !found && len(h.entries) >= 512 {
		var oldest cacheDiagnosticScope
		for scope, sample := range h.entries {
			if oldest.account == 0 || sample.started.Before(h.entries[oldest].started) {
				oldest = scope
			}
		}
		delete(h.entries, oldest)
	}
	h.entries[d.scope] = d.current
	if !found || latest.sequence != d.prior.sequence || d.current.started.Sub(latest.started) > 5*time.Minute {
		return false
	}
	dropped := latest.cached-d.current.cached >= 5000
	d.readDrop = &dropped
	return dropped
}

func (d *cacheDiagnostic) logDrop(ctx context.Context) {
	prev, cur := d.prior, d.current
	logger.FromContext(ctx).Info("openai.cache_read_drop",
		zap.Int64("account_id", d.scope.account),
		zap.Int("previous_input_tokens", prev.input), zap.Int("input_tokens", cur.input),
		zap.Int("previous_cached_tokens", prev.cached), zap.Int("cached_tokens", cur.cached),
		zap.Bool("has_cache_key", cur.outbound.hasKey),
		zap.Strings("client_changes", cur.inbound.changes(prev.inbound, d.inChanged)),
		zap.Strings("upstream_request_changes", cur.outbound.changes(prev.outbound, d.outChanged)),
		zap.Strings("gateway_edits", cur.outbound.changes(cur.inbound, cur.inbound.input != cur.outbound.input)),
	)
}
