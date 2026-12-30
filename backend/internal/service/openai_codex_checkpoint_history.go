package service

import (
	"encoding/json/jsontext"
	"hash/maphash"

	"github.com/tidwall/gjson"
)

// Retain only process-local digests. Reuse fingerprints for unchanged items
// across turns, especially large images and tool results.
type checkpointItem struct {
	raw, formatted uint64
	fields         []checkpointField
}

type checkpointField struct {
	name, value uint64
}

type checkpointDifference struct {
	index       int
	kind, field string
}

func checkpointHistory(input gjson.Result, previous []checkpointItem) []checkpointItem {
	var history []checkpointItem
	input.ForEach(func(_, item gjson.Result) bool {
		i := len(history)
		if i >= 2048 {
			// Oversized histories still use the exact byte-prefix check.
			history = nil
			return false
		}
		raw := cacheDigest(item.Raw)
		if i < len(previous) && previous[i].raw == raw {
			history = append(history, previous[i])
		} else {
			history = append(history, fingerprintCheckpointItem(item, raw))
		}
		return true
	})
	return history
}

func fingerprintCheckpointItem(item gjson.Result, raw uint64) checkpointItem {
	result := checkpointItem{raw: raw}
	if !item.IsObject() || len(item.Raw) > 4<<20 {
		return result
	}
	// Format a private copy. JSON names must be unique, strings valid, array
	// order and number spellings exact (no float64 canonicalization).
	formatted := jsontext.Value(item.Raw)
	if err := formatted.Format(jsontext.ReorderRawObjects(true)); err != nil {
		return result
	}
	result.formatted = maphash.Bytes(cacheDiagnosticSeed, formatted)
	result.fields = make([]checkpointField, 0, 4)
	parseRawJSONView(formatted).ForEach(func(key, value gjson.Result) bool {
		if len(result.fields) == 32 {
			return false
		}
		result.fields = append(result.fields, checkpointField{cacheDigest(key.Str), cacheDigest(value.Raw)})
		return true
	})
	return result
}

// Called only after a byte miss. Require the complete ordered history and
// at least one extra item (the checkpoint prompt). Leave the suffix alone.
func (v codexToolSnapshot) compareHistory(input gjson.Result) *checkpointDifference {
	if len(v.history) == 0 {
		return &checkpointDifference{-1, "unknown", "history_limit"}
	}
	index := 0
	var diff *checkpointDifference
	input.ForEach(func(_, item gjson.Result) bool {
		if index == len(v.history) {
			index++
			return false
		}
		prior := v.history[index]
		raw := cacheDigest(item.Raw)
		if raw != prior.raw {
			current := fingerprintCheckpointItem(item, raw)
			if prior.fields == nil || current.fields == nil || current.formatted != prior.formatted {
				diff = &checkpointDifference{index, checkpointKind(item), checkpointChangedField(prior, current)}
				return false
			}
		}
		index++
		return true
	})
	if diff == nil && index <= len(v.history) {
		return &checkpointDifference{index, "missing", "input"}
	}
	return diff
}

// Neither arbitrary field names nor client-provided type strings enter logs.
func checkpointKind(item gjson.Result) string {
	switch kind := item.Get("type").Str; kind {
	case "message", "reasoning", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "item_reference":
		return kind
	default:
		return "other"
	}
}

func checkpointChangedField(prior, current checkpointItem) string {
	if prior.fields == nil || current.fields == nil {
		return "raw_only"
	}
	for _, name := range []string{"type", "role", "namespace", "name", "call_id", "id", "arguments", "content", "input", "output", "encrypted_content", "summary", "status", "phase"} {
		key := cacheDigest(name)
		if prior.field(key) != current.field(key) {
			return name
		}
	}
	return "other"
}

func (item checkpointItem) field(key uint64) checkpointField {
	for _, f := range item.fields {
		if f.name == key {
			return f
		}
	}
	return checkpointField{}
}
