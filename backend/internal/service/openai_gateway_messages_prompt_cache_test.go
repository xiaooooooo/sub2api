//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestInjectPromptCacheKeyPreservingJSONAddsOnlyCompatibilityField(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","metadata":{"opaque":"  keep  spaces \u2603"},"input":[{"type":"message","content":"a  b"}]}`)

	updated, changed, err := injectPromptCacheKeyPreservingJSON(body, "stable-session")

	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "stable-session", gjson.GetBytes(updated, "prompt_cache_key").String())
	require.Contains(t, string(updated), `"metadata":{"opaque":"  keep  spaces \u2603"}`)
	require.Contains(t, string(updated), `"input":[{"type":"message","content":"a  b"}]`)
}

func TestInjectPromptCacheKeyPreservingJSONKeepsExistingKeyAndEmptyValues(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       []byte
		wantChange bool
		wantKey    string
	}{
		{name: "explicit", body: []byte(`{"model":"gpt","prompt_cache_key":"client","metadata":{"x":1}}`), wantKey: "client"},
		{name: "empty", body: []byte(`{"model":"gpt","prompt_cache_key":"","metadata":{"x":1}}`), wantChange: true, wantKey: "stable"},
		{name: "null", body: []byte(`{"model":"gpt","prompt_cache_key":null,"metadata":{"x":1}}`), wantChange: true, wantKey: "stable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated, changed, err := injectPromptCacheKeyPreservingJSON(tc.body, "stable")
			require.NoError(t, err)
			require.Equal(t, tc.wantChange, changed)
			require.Equal(t, tc.wantKey, gjson.GetBytes(updated, "prompt_cache_key").String())
			require.Contains(t, string(updated), `"metadata":{"x":1}`)
		})
	}
}
