//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStreamFirstOutput(t *testing.T) {
	for _, tc := range []struct {
		name              string
		check             func(string) bool
		blank, text, tool string
	}{
		{"anthropic", anthropicDataHasOutput,
			`{"type":"content_block_start","content_block":{"type":"text","text":" "}}`,
			`{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`,
			`{"type":"content_block_start","content_block":{"type":"tool_use","name":"lookup"}}`},
		{"chat", chatDataHasOutput,
			`{"choices":[{"delta":{"role":"assistant","content":" "}}]}`,
			`{"choices":[{"delta":{"content":"ok"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"lookup"}}]}}]}`},
		{"gemini", func(s string) bool { return geminiDataHasOutput([]byte(s)) },
			`{"candidates":[{"content":{"parts":[{"text":" "}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup"}}]}}]}`},
		{"interactions", func(s string) bool { return geminiInteractionHasOutput([]byte(s)) },
			`{"delta":{"text":" "}}`,
			`{"delta":{"text":"ok"}}`,
			`{"interaction":{"outputs":[{"type":"function_call","name":"lookup"}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, tc.check(tc.blank))
			require.False(t, tc.check(`{"usage":{"output_tokens":1}}`))
			require.True(t, tc.check(tc.text))
			require.True(t, tc.check(tc.tool))
		})
	}
}

func TestGeminiForwardNative_BlankStreamKeepsUsageWithoutTTFT(t *testing.T) {
	const body = `data: {"candidates":[{"content":{"parts":[{"text":" "}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":1,"promptTokenCount":10,"totalTokenCount":11}}

`
	svc := newGeminiSignalService("text/event-stream", body)
	c, rec := newGeminiNativeTestContext(t)
	result, err := svc.ForwardNative(context.Background(), c, geminiSignalTestAccount(), "gemini-3.7-flash", "streamGenerateContent", true, geminiSignalTestRequest())
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, body, rec.Body.String())
	require.Equal(t, 10, result.Usage.InputTokens)
	require.Equal(t, 1, result.Usage.OutputTokens)
	require.Nil(t, result.FirstTokenMs)
}
