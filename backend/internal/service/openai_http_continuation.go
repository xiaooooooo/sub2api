package service

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const httpContinuationKey = "openai_http_continuation"

var errHTTPContinuationRejected = errors.New("upstream rejected automatic continuation")
var continuationResponseID = regexp.MustCompile("^resp_[a-zA-Z0-9_-]{1,200}$")

type httpContinuationStats struct {
	mu                             sync.Mutex
	attempts, successes, fallbacks uint64
}

// Process totals count requests, not transport retries. Only a completed
// incremental response counts as a success, even if a full retry succeeds.
func (stats *httpContinuationStats) record(accountID int64, state *httpContinuation) {
	if !state.attempted {
		return
	}
	stats.mu.Lock()
	stats.attempts++
	succeeded := state.incremental && state.success
	if succeeded {
		stats.successes++
	} else {
		state.saved = 0
	}
	if state.fallback {
		stats.fallbacks++
	}
	attempts, successes, fallbacks := stats.attempts, stats.successes, stats.fallbacks
	stats.mu.Unlock()
	logger.LegacyPrintf("service.openai_gateway",
		"http_continuation account_id=%d incremental_success=%t fallback=%t completed=%t saved_json_bytes=%d attempts_total=%d successes_total=%d fallbacks_total=%d success_pct=%.2f",
		accountID, succeeded, state.fallback, state.success, state.saved, attempts, successes, fallbacks, 100*float64(successes)/float64(attempts))
}

// One Forward call, including its same-account retries. Only completed outputs
// may populate the shared cache. It stores a digest and an opaque ID, never text.
type httpContinuation struct {
	cache                                     *sessionMemoryCache
	scope, prefix, completedKey, completedID  string
	incremental, attempted, fallback, success bool
	saved                                     int
}

func currentContinuation(c *gin.Context) *httpContinuation {
	if c == nil {
		return nil
	}
	raw, _ := c.Get(httpContinuationKey)
	state, _ := raw.(*httpContinuation)
	return state
}

func (s *OpenAIGatewayService) beginHTTPContinuation(c *gin.Context, account *Account, stream bool) func() {
	if !stream || s.cfg == nil || !s.cfg.Tuning().IncrementalEnabled ||
		account.Type != AccountTypeAPIKey || account.ID <= 0 || c == nil || c.Request == nil ||
		c.Request.URL.Path != "/v1/responses" || GetOpenAIClientTransport(c) != OpenAIClientTransportHTTP {
		return func() {}
	}
	state := &httpContinuation{cache: &s.httpContinuations}
	c.Set(httpContinuationKey, state)
	return func() {
		c.Set(httpContinuationKey, nil)
		s.continuationStats.record(account.ID, state)
	}
}

func continuationDigest(fields ...any) string {
	encoded, _ := json.Marshal(fields)
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

// Accept plain text messages only. Unknown metadata, tool results, reasoning
// items and multipart content require the complete original payload.
func continuationText(item gjson.Result) (string, bool) {
	if !item.IsObject() {
		return "", false
	}
	valid := true
	item.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "type":
			valid = v.Str == "message"
		case "role":
			valid = v.Str == "user" || v.Str == "assistant" || v.Str == "system" || v.Str == "developer"
		case "content":
		default:
			valid = false
		}
		return valid
	})
	content := item.Get("content")
	if content.IsArray() && content.Get("#").Int() == 1 {
		part := content.Get("0")
		kind := part.Get("type").Str
		assistantText := kind == "output_text" && item.Get("role").Str == "assistant"
		if len(part.Map()) != 2 || (kind != "input_text" && !assistantText) {
			return "", false
		}
		content = part.Get("text")
	}
	return content.Str, valid && item.Get("role").Str != "" && content.Type == gjson.String && content.Str != ""
}

func (s *OpenAIGatewayService) continuationBody(c *gin.Context, account *Account, target string, body []byte) []byte {
	state := currentContinuation(c)
	if state == nil || state.fallback {
		return body
	}
	state.incremental = false
	state.saved = 0
	state.completedKey = ""
	state.completedID = ""
	state.prefix = ""
	raw, _ := c.Get(openAIHTTPResponseOwnerContextKey)
	owner, ok := raw.(openAIHTTPResponseOwner)
	session := explicitOpenAIHeaderSessionID(c)
	if !ok || owner.userID <= 0 || owner.apiKeyID <= 0 || session == "" {
		return body
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" {
		return body
	}
	obj := gjson.ParseBytes(body)
	model := obj.Get("model").Str
	tuning := s.cfg.Tuning()
	if !tuning.IncrementalEnabled || model == "" || !slices.Contains(tuning.IncrementalTargets, strings.ToLower(u.Host)+"/"+model) || obj.Get("store").Type != gjson.False || obj.Get("stream").Type != gjson.True {
		return body
	}
	options := map[string]string{}
	valid := true
	obj.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "input":
		case "model", "stream", "store", "instructions", "prompt_cache_key", "max_output_tokens", "temperature", "top_p", "text", "reasoning", "service_tier", "user", "safety_identifier":
			options[k.Str] = v.Raw
		default:
			valid = false
		}
		return valid
	})
	input := obj.Get("input")
	if !valid || !input.IsArray() {
		return body
	}
	items := input.Array()
	n := len(items)
	if n == 0 || items[n-1].Get("role").Str != "user" {
		return body
	}
	state.scope = continuationDigest(target, account.ID, getOpenAIGroupIDFromContext(c), owner.userID, owner.apiKeyID, session, options)
	if _, disabled := state.cache.Load("disabled/" + state.scope); disabled {
		return body
	}
	// Capture the exact prior input before hashing the assistant/user suffix.
	h := sha256.New()
	var lookup string
	for i, item := range items {
		text, ok := continuationText(item)
		if !ok {
			return body
		}
		if i == n-2 && i > 0 && item.Get("role").Str == "assistant" {
			lookup = continuationDigest(state.scope, h.Sum(nil), text)
		}
		_, _ = h.Write([]byte(item.Raw))
	}
	state.prefix = string(h.Sum(nil))
	if lookup == "" {
		return body
	}
	cached, hit := state.cache.Load(lookup)
	if !hit {
		return body
	}
	binding, ok := cached.(openAICompatSessionResponseBinding)
	if !ok || !continuationResponseID.MatchString(binding.ResponseID) {
		return body
	}
	delta, err := sjson.SetRawBytes(body, "input", []byte("["+items[n-1].Raw+"]"))
	if err != nil {
		return body
	}
	delta, err = sjson.SetBytes(delta, "previous_response_id", binding.ResponseID)
	if err != nil || len(delta) >= len(body) {
		return body
	}
	state.incremental = true
	state.attempted = true
	state.saved = len(body) - len(delta)
	return delta
}

func (state *httpContinuation) observeCompleted(data []byte) {
	if state == nil || state.prefix == "" {
		return
	}
	response := gjson.GetBytes(data, "response")
	id := response.Get("id").Str
	if response.Get("status").Str != "completed" || !continuationResponseID.MatchString(id) {
		return
	}
	state.completedID = id
	text := continuationMessage(response.Get("output"))
	if state.fallback || text == "" {
		return
	}
	state.completedKey = continuationDigest(state.scope, []byte(state.prefix), text)
}

func continuationMessage(output gjson.Result) string {
	item := output.Get("0")
	content := item.Get("content")
	if output.Get("#").Int() != 1 || item.Get("type").Str != "message" ||
		item.Get("role").Str != "assistant" || content.Get("#").Int() != 1 || content.Get("0.type").Str != "output_text" {
		return ""
	}
	return content.Get("0.text").Str
}

func (state *httpContinuation) finish(id string) {
	if state == nil {
		return
	}
	state.success = id != "" && id == state.completedID
	if state.success && state.completedKey != "" && !state.fallback {
		state.cache.Store(state.completedKey, openAICompatSessionResponseBinding{ResponseID: id, ExpiresAt: time.Now().Add(5 * time.Minute)})
	}
}

func (state *httpContinuation) reject(status int, data []byte) bool {
	if state == nil || !state.incremental || state.fallback {
		return false
	}
	problem := gjson.GetBytes(data, "response.error")
	if !problem.Exists() {
		problem = gjson.GetBytes(data, "error")
	}
	if !problem.Exists() {
		problem = gjson.ParseBytes(data)
	}
	msg := problem.Get("message").Str
	code := problem.Get("code").Str
	unsupportedParam := status == 400 && code == "unsupported_parameter" && problem.Get("param").Str == "previous_response_id"
	if !unsupportedParam && !isOpenAICompatPreviousResponseNotFound(status, msg, []byte(code)) &&
		!isOpenAICompatPreviousResponseUnsupported(status, msg, nil) {
		return false
	}
	state.fallback = true
	state.incremental = false
	state.saved = 0
	state.cache.Store("disabled/"+state.scope, openAICompatSessionResponseBinding{ContinuationDisabled: true, ExpiresAt: time.Now().Add(5 * time.Minute)})
	return true
}
