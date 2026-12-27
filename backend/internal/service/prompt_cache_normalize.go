package service

import (
	"bytes"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cespare/xxhash/v2"
	"github.com/tidwall/gjson"
)

// Only move entire raw tool definitions. Arrays with unnamed, ambiguous or
// provider-specific ordered elements are passed through intact.
func sortedPromptTools(body []byte) ([]byte, bool) {
	tools := parseRawJSONView(body).Get("tools")
	if !tools.IsArray() {
		return body, false
	}
	type tool struct{ name, raw string }
	var list []tool
	ordered := true
	valid := true
	tools.ForEach(func(_, v gjson.Result) bool {
		name := v.Get("function.name").String()
		if name == "" {
			name = v.Get("name").String()
		}
		if name == "" || !v.IsObject() {
			valid = false
			return false
		}
		if len(list) > 0 && name < list[len(list)-1].name {
			ordered = false
		}
		list = append(list, tool{name, v.Raw})
		return true
	})
	if ordered || !valid {
		return body, false
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].name < list[j].name })
	// Preserve separator whitespace as well as the bytes inside every tool.
	out := make([]byte, 0, len(body))
	offset := 0
	i := 0
	tools.ForEach(func(_, v gjson.Result) bool {
		out = append(out, body[offset:v.Index]...)
		out = append(out, list[i].raw...)
		offset = v.Index + len(v.Raw)
		i++
		return true
	})
	return append(out, body[offset:]...), true
}

func promptFieldPresent(body []byte, key string) bool {
	if !bytes.Contains(body, []byte(key)) && !bytes.Contains(body, []byte(`\u`)) {
		return false
	}
	var visit func(gjson.Result) bool
	visit = func(v gjson.Result) bool {
		if v.Type != gjson.JSON {
			return false
		}
		found := false
		v.ForEach(func(k, child gjson.Result) bool { found = k.Str == key || visit(child); return !found })
		return found
	}
	return visit(parseRawJSONView(body))
}

func promptHash(parts ...string) string {
	hash := xxhash.New()
	for _, part := range parts {
		_, _ = hash.WriteString(strconv.Itoa(len(part)))
		_, _ = hash.WriteString(":")
		_, _ = hash.WriteString(part)
	}
	return strconv.FormatUint(hash.Sum64(), 16)
}

// Hash raw JSON directly. Only JSON whitespace outside quoted strings is
// ignored. Newlines separate fields because raw strings escape them.
func hashPromptValue(hash *xxhash.Digest, v gjson.Result) {
	raw := v.Raw
	start := 0
	quoted := false
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			if quoted {
				i++
			}
		case '"':
			quoted = !quoted
		case ' ', '\r', '\n', '\t':
			if !quoted {
				_, _ = hash.WriteString(raw[start:i])
				start = i + 1
			}
		}
	}
	_, _ = hash.WriteString(raw[start:])
	_, _ = hash.WriteString("\n")
}

func promptPrefix(body []byte, user, model string, sortTools bool) (string, string) {
	root := parseRawJSONView(body)
	hash := xxhash.New()
	for _, key := range []string{"system", "instructions", "systemInstruction", "system_instruction"} {
		hashPromptValue(hash, root.Get(key))
	}
	tools := root.Get("tools")
	if sortTools && tools.IsArray() {
		// Sorting just the array avoids copying a 100K-token message tail.
		sorted, changed := sortedPromptTools([]byte(`{"tools":` + tools.Raw + `}`))
		if changed {
			tools = parseRawJSONView(sorted).Get("tools")
		}
	}
	hashPromptValue(hash, tools)
	messages := root.Get("messages")
	if !messages.Exists() {
		messages = root.Get("input")
	}
	if !messages.Exists() {
		messages = root.Get("contents")
	}
	var first [2]gjson.Result
	n := 0
	if messages.IsArray() {
		messages.ForEach(func(_, m gjson.Result) bool {
			role := m.Get("role").Str
			if role == "system" || role == "developer" {
				hashPromptValue(hash, m.Get("content"))
				return true
			}
			first[n] = m
			n++
			return n < 2
		})
	} else if messages.Type == gjson.String {
		first[0] = messages
	}
	hint := promptHash(user, strconv.FormatUint(hash.Sum64(), 16))
	hash.Reset()
	for _, m := range first {
		hashPromptValue(hash, m)
	}
	return "pc_" + hint, promptHash(hint, model, strconv.FormatUint(hash.Sum64(), 16))
}

// Estimate only input fields. Claude breakpoints must amortize a stable
// prefix, so the current message cannot qualify a short system prompt.
func longPrompt(body []byte, tokens int, claude bool) bool {
	need := (tokens*3500 + 1023) / 1024
	count := func(raw string) {
		if len(raw) >= 4*need {
			need = 0
		} else {
			need -= utf8.RuneCountInString(raw)
		}
	}
	parseRawJSONView(body).ForEach(func(key, v gjson.Result) bool {
		switch key.Str {
		case "system", "tools":
			count(v.Raw)
		case "instructions", "input":
			if !claude {
				count(v.Raw)
			}
		case "messages":
			if !claude {
				count(v.Raw)
				break
			}
			var prev gjson.Result
			v.ForEach(func(_, m gjson.Result) bool { count(prev.Raw); prev = m; return need > 0 })
		}
		return need > 0
	})
	return need <= 0
}

func addPromptBreakpoints(body []byte, oneHour bool) ([]byte, bool) {
	marker := `,"cache_control":{"type":"ephemeral"}`
	if oneHour {
		marker = `,"cache_control":{"type":"ephemeral","ttl":"1h"}`
	}
	var edits []jsonSpanEdit
	insert := func(offset int, raw string) {
		edits = append(edits, jsonSpanEdit{start: offset, end: offset, replacement: raw})
	}
	add := func(v gjson.Result, tool bool) {
		if v.Index <= 0 {
			return
		}
		if v.Type == gjson.String && !tool && strings.TrimSpace(v.Str) != "" {
			insert(v.Index, `[{"type":"text","text":`)
			insert(v.Index+len(v.Raw), marker+`}]`)
			return
		}
		if !v.IsArray() {
			return
		}
		var block gjson.Result
		v.ForEach(func(_, b gjson.Result) bool { block = b; return true })
		if !block.IsObject() || block.Index <= 0 {
			return
		}
		if tool {
			if !block.Get("name").Exists() && !block.Get("type").Exists() {
				return
			}
		} else {
			switch block.Get("type").Str {
			case "text":
				if strings.TrimSpace(block.Get("text").Str) == "" {
					return
				}
			case "image", "document", "tool_result", "tool_use":
			default:
				return
			}
		}
		insert(block.Index+len(block.Raw)-1, marker)
	}
	root := parseRawJSONView(body)
	add(root.Get("tools"), true)
	add(root.Get("system"), false)
	var prev, last gjson.Result
	messages := root.Get("messages")
	if messages.IsArray() {
		messages.ForEach(func(_, m gjson.Result) bool { prev, last = last, m; return true })
		add(prev.Get("content"), false)
	}
	if len(edits) == 0 {
		return body, false
	}
	out, ok := applyJSONSpanEdits(body, edits)
	if !ok {
		return body, false
	}
	return out, true
}
