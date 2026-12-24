package service

import (
	"encoding/json"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
)

// Timing only. Forwarding, failover and usage accounting must still see every frame.
func anthropicDataHasOutput(data string) bool {
	var event apicompat.AnthropicStreamEvent
	return json.Unmarshal([]byte(data), &event) == nil && anthropicEventHasOutput(&event)
}

func anthropicEventHasOutput(event *apicompat.AnthropicStreamEvent) bool {
	if event == nil {
		return false
	}
	switch event.Type {
	case "content_block_start":
		block := event.ContentBlock
		if block == nil {
			return false
		}
		return strings.TrimSpace(block.Text) != "" || strings.TrimSpace(block.Thinking) != "" ||
			((block.Type == "tool_use" || block.Type == "server_tool_use") && strings.TrimSpace(block.Name) != "") ||
			(block.Source != nil && (strings.TrimSpace(block.Source.Data) != "" || strings.TrimSpace(block.Source.URL) != ""))
	case "content_block_delta":
		d := event.Delta
		return d != nil && (strings.TrimSpace(d.Text) != "" || strings.TrimSpace(d.Thinking) != "" || strings.TrimSpace(d.PartialJSON) != "")
	}
	return false
}

func anthropicSSEHasOutput(events []byte) bool {
	for line := range strings.SplitSeq(string(events), "\n") {
		if data, ok := extractAnthropicSSEDataLine(line); ok && anthropicDataHasOutput(data) {
			return true
		}
	}
	return false
}

func geminiDataHasOutput(data []byte) bool {
	for _, candidate := range gjson.GetBytes(data, "candidates").Array() {
		for _, part := range candidate.Get("content.parts").Array() {
			if hasOutputString(part, "text", "functionCall.name", "inlineData.data", "fileData.fileUri", "executableCode.code", "codeExecutionResult.output") {
				return true
			}
		}
	}
	return false
}

func hasOutputString(item gjson.Result, fields ...string) bool {
	for _, field := range fields {
		if value := item.Get(field); value.Type == gjson.String && strings.TrimSpace(value.String()) != "" {
			return true
		}
	}
	return false
}

func geminiInteractionHasOutput(data []byte) bool {
	root := gjson.ParseBytes(data)
	if hasOutputString(root.Get("delta"), "text", "data", "name") {
		return true
	}
	if interaction := root.Get("interaction"); interaction.IsObject() {
		root = interaction
	}
	outputs := root.Get("outputs").Array()
	for _, step := range root.Get("steps").Array() {
		if step.Get("type").String() == "model_output" {
			outputs = append(outputs, step.Get("outputs").Array()...)
			outputs = append(outputs, step.Get("content").Array()...)
		}
	}
	for _, item := range outputs {
		if hasOutputString(item, "text", "data", "name") {
			return true
		}
	}
	return false
}
