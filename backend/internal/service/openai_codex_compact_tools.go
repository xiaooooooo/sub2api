package service

import (
	"net/http"
	"strings"
	"time"
	"unsafe"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Codex local compaction is an ordinary streaming /responses call. The CLI
// appends this user message to the history and sends an empty tool list.
const codexCheckpointPrompt = "You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will resume the task."

type codexToolSnapshot struct {
	tools       string
	prefixBytes int
	prefixHash  uint64
	history     []checkpointItem
	expires     time.Time
}

func (v codexToolSnapshot) sessionExpiresAt() time.Time { return v.expires }

func (v codexToolSnapshot) sessionCost() int {
	// Include backing arrays in the existing session budget. The fingerprints
	// are immutable and contain no references into the request.
	cost := len(v.tools) + cap(v.history)*int(unsafe.Sizeof(checkpointItem{}))
	for _, item := range v.history {
		cost += cap(item.fields) * int(unsafe.Sizeof(checkpointField{}))
	}
	return cost
}

func (v codexToolSnapshot) cloneSessionValue() sessionMemoryValue {
	v.tools = strings.Clone(v.tools)
	return v
}

// One account attempt. Only the wire copy is edited, so a compatibility
// retry can always rebuild the client's original no-tools request.
type codexCompactTurn struct {
	cache      *sessionMemoryCache
	original   []byte
	scope      string
	pending    *codexToolSnapshot
	decision   string
	difference *checkpointDifference
}

func (t *codexCompactTurn) prepare(c *gin.Context, accountID int64, target, relayID string, body []byte) []byte {
	t.pending = nil
	t.difference = nil
	if t.decision == "fallback" {
		return body
	}
	t.decision = ""
	if relayID == "" || accountID <= 0 || c.GetString(openAIRelayCacheDecision) != "existing" || !strings.HasPrefix(target, "https://") {
		return body
	}
	api := getAPIKeyFromContext(c)
	if api == nil || api.ID <= 0 {
		return body
	}
	var input, tools, choice, key, instructions, model gjson.Result
	valid := parseRawJSONView(body).IsObject()
	parseRawJSONView(body).ForEach(func(k, v gjson.Result) bool {
		var field *gjson.Result
		switch k.Str {
		case "input":
			field = &input
		case "tools":
			field = &tools
		case "tool_choice":
			field = &choice
		case "prompt_cache_key":
			field = &key
		case "instructions":
			field = &instructions
		case "model":
			field = &model
		case "previous_response_id", "functions", "context_management":
			valid = false
			return false
		default:
			return true
		}
		if field.Exists() {
			valid = false
			return false
		}
		*field = v
		return true
	})
	if !valid || key.Str == "" || model.Str == "" || !input.IsArray() || len(input.Raw) < 16<<10 ||
		(choice.Exists() && choice.Str != "auto" && choice.Str != "none") || (tools.Exists() && !tools.IsArray()) {
		return body
	}
	t.scope = continuationDigest(api.ID, api.UserID, derefGroupID(api.GroupID), accountID, target, relayID, key.Str, model.Str, cacheDigest(instructions.Raw))
	if tools.Get("0").Exists() {
		// Bound the extra input even if the upstream evicted the prefix.
		if len(tools.Raw) > 256<<10 || len(tools.Raw) > len(input.Raw)/2 {
			return body
		}
		prefix := strings.TrimSpace(strings.TrimSuffix(input.Raw, "]"))
		previous, _ := t.cache.Load(t.scope)
		prior, _ := previous.(codexToolSnapshot)
		t.pending = &codexToolSnapshot{
			tools: tools.Raw, prefixBytes: len(prefix), prefixHash: cacheDigest(prefix),
			history: checkpointHistory(input, prior.history), expires: time.Now().Add(5 * time.Minute),
		}
		return body
	}
	if !isCodexCheckpoint(input) {
		return body
	}
	t.decision = "miss"
	value, ok := t.cache.Load(t.scope)
	if !ok {
		return body
	}
	prior, ok := value.(codexToolSnapshot)
	if !ok || prior.prefixBytes <= 0 {
		return body
	}
	wire := body
	matched := prior.matches(input.Raw)
	if !matched && hasOpenAIResponsesNamespaceToolDeclaration([]byte(`{"tools":`+prior.tools+`}`)) {
		wire = restoreCheckpointNamespaces(t.original, body, input, prior)
		input = parseRawJSONView(wire).Get("input")
		matched = prior.matches(input.Raw)
	}
	if !matched {
		t.difference = prior.compareHistory(input)
		if t.difference != nil {
			t.decision = "miss_prefix"
			return body
		}
	}
	disabled, err := sjson.SetBytes(wire, "tool_choice", "none")
	if err != nil {
		return body
	}
	updated, err := sjson.SetRawBytes(disabled, "tools", []byte(prior.tools))
	if err != nil {
		return body
	}
	t.decision = "restored"
	return updated
}

func (v codexToolSnapshot) matches(input string) bool {
	return len(input) > v.prefixBytes && cacheDigest(input[:v.prefixBytes]) == v.prefixHash &&
		strings.HasPrefix(strings.TrimSpace(input[v.prefixBytes:]), ",")
}

// With empty tools, API-key normalization removes tool-call namespaces. Undo
// only that edit in the prior history. The caller checks the entire resulting
// prefix before sending it. Keep the normalized suffix and fallback untouched.
func restoreCheckpointNamespaces(original, body []byte, input gjson.Result, prior codexToolSnapshot) []byte {
	calls := make(map[string]string)
	parseRawJSONView(original).Get("input").ForEach(func(_, item gjson.Result) bool {
		typ := item.Get("type").Str
		if isOpenAIResponsesToolCallItemType(typ) && item.Get("namespace").Str != "" && !hasDuplicateJSONObjectKeys(item) {
			// The gateway also sanitizes invalid item IDs after stripping namespaces.
			// Never reintroduce a removed ID when replaying a namespace.
			if id := item.Get("id"); id.Type == gjson.String && shouldStripOpenAIResponsesInputItemID(typ, id.Str) {
				clean, err := sjson.Delete(item.Raw, "id")
				if err != nil {
					return true
				}
				item = gjson.Parse(clean)
			}
			if stripped, err := sjson.Delete(item.Raw, "namespace"); err == nil {
				// An ambiguous suffix must not supply the namespace for an earlier call.
				if existing, found := calls[stripped]; found && existing != item.Raw {
					calls[stripped] = ""
					return true
				}
				calls[stripped] = item.Raw
			}
		}
		return true
	})
	if len(calls) == 0 {
		return body
	}
	var edits []jsonSpanEdit
	added := 0
	index := 0
	input.ForEach(func(_, item gjson.Result) bool {
		if len(prior.history) > 0 && index >= len(prior.history) {
			return false
		}
		if len(prior.history) == 0 && item.Index-input.Index+added >= prior.prefixBytes {
			return false
		}
		index++
		if raw := calls[item.Raw]; raw != "" {
			if edit, ok := newJSONSpanEdit(item, raw); ok {
				edits = append(edits, edit)
				added += len(raw) - len(item.Raw)
			}
		}
		return true
	})
	updated, ok := applyJSONSpanEdits(body, edits)
	if !ok {
		return body
	}
	return updated
}

func isCodexCheckpoint(input gjson.Result) bool {
	if !strings.Contains(input.Raw, codexCheckpointPrompt) {
		return false
	}
	var last gjson.Result
	input.ForEach(func(_, item gjson.Result) bool { last = item; return true })
	content := last.Get("content")
	return last.Get("role").Str == "user" && content.IsArray() && content.Get("#").Int() == 1 &&
		content.Get("0.type").Str == "input_text" && strings.HasPrefix(content.Get("0.text").Str, codexCheckpointPrompt)
}

func (t *codexCompactTurn) rejected(status int, body []byte) bool {
	if t == nil || t.decision != "restored" {
		return false
	}
	if status == http.StatusRequestEntityTooLarge {
		return true
	}
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	param := gjson.GetBytes(body, "error.param").Str
	if param == "" {
		param = openAIResponsesRejectedParamFromMessage(extractUpstreamErrorMessage(body))
	}
	return param == "tools" || param == "tool_choice" || strings.HasPrefix(param, "tools[") ||
		openAIResponsesRejectedNamespaceParamPattern.MatchString(param) || extractUpstreamErrorCode(body) == "context_length_exceeded"
}
