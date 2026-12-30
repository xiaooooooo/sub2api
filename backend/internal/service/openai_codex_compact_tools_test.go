package service

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func codexCheckpointBodies() ([]byte, []byte) {
	const start = `{"model":"gpt-6.3-astra","stream":true,"store":false,"instructions":"Reply briefly.","prompt_cache_key":"thread-a","tool_choice":"auto","input":[`
	history := `{"type":"message","role":"user","content":[{"type":"input_text","text":"` + strings.Repeat("Green pears and orange apricots in a basket. ", 420) + `"}]}`
	normal := start + history + `],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}],"parallel_tool_calls":true}`
	checkpoint := start + history + `,{"type":"message","role":"user","content":[{"type":"input_text","text":"` + codexCheckpointPrompt + `\nBe concise."}]}],"tools":[],"parallel_tool_calls":false}`
	return []byte(normal), []byte(checkpoint)
}

func TestCodexCheckpointForward(t *testing.T) {
	normal, checkpoint := codexCheckpointBodies()
	checkCheckpointForward(t, normal, checkpoint, false)
}

func TestCodexCheckpointReorderedHistoryForward(t *testing.T) {
	normal, checkpoint := codexCheckpointBodies()
	const before = `{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},`
	const after = `{ "role":"user", "content": [{"image_url":"data:image/png;base64,AAAA", "type":"input_image"}], "type":"message" },`
	normal = []byte(strings.Replace(string(normal), `"input":[`, `"input":[`+before, 1))
	checkpoint = []byte(strings.Replace(string(checkpoint), `"input":[`, `"input":[`+after, 1))
	checkCheckpointForward(t, normal, checkpoint, false)
}

func TestCodexCheckpointNamespaceForward(t *testing.T) {
	normal, checkpoint := codexCheckpointBodies()
	const calls = `{"type":"function_call","namespace":"example_space","name":"lookup","arguments":"{}","call_id":"call_a"},` +
		`{"type":"function_call_output","call_id":"call_a","output":"six"},` +
		`{"type":"custom_tool_call","name":"task","call_id":"call_b","input":"count"},` +
		`{"type":"custom_tool_call_output","id":"ctco_1","call_id":"call_b","output":"six"},`
	for _, body := range []*[]byte{&normal, &checkpoint} {
		*body = []byte(strings.Replace(string(*body), `"input":[`, `"input":[`+calls, 1))
	}
	normal, err := sjson.SetRawBytes(normal, "tools", []byte(`[{"type":"namespace","name":"example_space","tools":`+gjson.GetBytes(normal, "tools").Raw+`},{"type":"custom","name":"task"}]`))
	require.NoError(t, err)
	checkCheckpointForward(t, normal, checkpoint, true)
}

func TestCodexCheckpointMixedHistoryForward(t *testing.T) {
	normal, checkpoint := codexCheckpointBodies()
	const call = `{"type":"function_call","id":"bad_id","namespace":"example_space","name":"lookup","arguments":"{}","call_id":"call_a"},`
	const reordered = `{"name":"lookup", "namespace":"example_space", "id":"bad_id","arguments":"{}","type":"function_call","call_id":"call_a"},`
	const tail = `{"type":"function_call_output","call_id":"call_a","output":"six"},` +
		`{"type":"custom_tool_call","name":"task","call_id":"call_b","input":"count"},` +
		`{"type":"custom_tool_call_output","id":"ctco_1","call_id":"call_b","output":"six"},` +
		`{"type":"reasoning","id":"rs_example","encrypted_content":"opaque"},`
	const message = `{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},`
	images := strings.Repeat(message, 100)
	normal = []byte(strings.Replace(string(normal), `"input":[`, `"input":[`+call+tail+images, 1))
	checkpoint = []byte(strings.Replace(string(checkpoint), `"input":[`, `"input":[`+reordered+tail+images, 1))
	normal, err := sjson.SetRawBytes(normal, "tools", []byte(`[{"type":"namespace","name":"example_space","tools":`+gjson.GetBytes(normal, "tools").Raw+`},{"type":"custom","name":"task"}]`))
	require.NoError(t, err)
	checkCheckpointForward(t, normal, checkpoint, true)
}

func checkCheckpointForward(t *testing.T, normal, checkpoint []byte, namespaced bool) {
	t.Helper()
	upstream := &httpUpstreamRecorder{}
	svc := newOpenAIRejectedFieldTestService(upstream)
	defer svc.codexCompactTools.Close()
	svc.cfg.Gateway.OpenAIRelaySessionHosts = []string{"compat.example"}
	account := newOpenAIRejectedFieldTestAccount()
	core, logs := observer.New(zap.InfoLevel)
	ctx := logger.IntoContext(t.Context(), zap.New(core))
	send := func(body []byte, apiID int64) {
		t.Helper()
		c := newOpenAIRejectedFieldTestContext(body)
		c.Set("api_key", &APIKey{ID: apiID, UserID: 1})
		c.Request.Header.Set("User-Agent", "codex_cli_rs/0.180.0")
		c.Request.Header.Set("session-id", "thread-a")
		SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
		data := `data: {"type":"response.output_text.delta","delta":"text"}` + "\n\n" +
			`data: {"type":"response.completed","response":{"id":"resp_test","status":"completed","usage":{"input_tokens":4600,"input_tokens_details":{"cached_tokens":4352},"output_tokens":5}}}` + "\n\n"
		upstream.resp = &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(data)),
		}
		result, err := svc.Forward(ctx, c, account, body)
		require.NoError(t, err)
		require.Equal(t, 4352, result.Usage.CacheReadInputTokens)
	}
	send(normal, 7)
	require.Equal(t, 1, svc.codexCompactTools.ItemCount())
	originalTools := gjson.GetBytes(upstream.lastBody, "tools").Raw
	require.NotEmpty(t, originalTools)
	send(checkpoint, 7)
	require.Equal(t, originalTools, gjson.GetBytes(upstream.lastBody, "tools").Raw)
	require.Equal(t, "none", gjson.GetBytes(upstream.lastBody, "tool_choice").Str)
	if namespaced {
		require.Equal(t, "example_space", gjson.GetBytes(upstream.lastBody, "input.0.namespace").Str)
		require.False(t, gjson.GetBytes(upstream.lastBody, "input.0.id").Exists())
		require.False(t, gjson.GetBytes(upstream.lastBody, "input.3.id").Exists())
	} else {
		require.Equal(t, gjson.GetBytes(checkpoint, "input").Raw, gjson.GetBytes(upstream.lastBody, "input").Raw)
	}
	require.Equal(t, upstream.requests[0].Header.Get("session_id"), upstream.lastReq.Header.Get("session_id"))
	require.Equal(t, "thread-a", gjson.GetBytes(upstream.lastBody, "prompt_cache_key").Str)
	send(checkpoint, 8)
	require.False(t, gjson.GetBytes(upstream.lastBody, "input.0.namespace").Exists())
	require.Equal(t, "[]", gjson.GetBytes(upstream.lastBody, "tools").Raw)
	account.ID++
	send(checkpoint, 7)
	require.Equal(t, "[]", gjson.GetBytes(upstream.lastBody, "tools").Raw)
	account.ID--
	upstream.responses = []*http.Response{newOpenAIRejectedFieldTestResponse(400, `{"error":{"param":"tool_choice","code":"unsupported_parameter"}}`)}
	send(checkpoint, 7)
	require.Len(t, upstream.bodies, 6)
	require.Equal(t, "none", gjson.GetBytes(upstream.bodies[4], "tool_choice").Str)
	require.Equal(t, upstream.bodies[2], upstream.lastBody)
	send(normal, 7)
	require.Equal(t, "auto", gjson.GetBytes(upstream.lastBody, "tool_choice").Str)
	require.Equal(t, originalTools, gjson.GetBytes(upstream.lastBody, "tools").Raw)
	if namespaced {
		changed, err := sjson.SetBytes(checkpoint, "input.0.namespace", "private-changed-namespace")
		require.NoError(t, err)
		send(changed, 7)
		require.Equal(t, "[]", gjson.GetBytes(upstream.lastBody, "tools").Raw)
		require.False(t, gjson.GetBytes(upstream.lastBody, "input.0.namespace").Exists())
		entries := logs.FilterMessage("openai.first_visible_output").All()
		require.NotEmpty(t, entries)
		fields := entries[len(entries)-1].ContextMap()
		require.Equal(t, "miss_prefix", fields["codex_compact_tools"])
		require.Equal(t, int64(0), fields["codex_compact_diff_index"])
		require.Equal(t, "function_call", fields["codex_compact_diff_type"])
		require.Equal(t, "namespace", fields["codex_compact_diff_field"])
		encoded, err := json.Marshal(fields)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "private-changed-namespace")
		require.NotContains(t, string(encoded), "example_space")
		duplicate := gjson.GetBytes(checkpoint, "input.0").Raw
		items := gjson.GetBytes(changed, "input").Array()
		last := items[len(items)-1].Index
		conflict := string(changed[:last]) + duplicate + "," + string(changed[last:])
		send([]byte(conflict), 7)
		require.Equal(t, "[]", gjson.GetBytes(upstream.lastBody, "tools").Raw)
		upstream.responses = []*http.Response{newOpenAIRejectedFieldTestResponse(400, `{"error":{"param":"input[0].namespace","code":"unknown_parameter"}}`)}
		send(checkpoint, 7)
		require.Equal(t, upstream.bodies[2], upstream.lastBody)
	}
}

func TestCodexCheckpointGuards(t *testing.T) {
	normal, checkpoint := codexCheckpointBodies()
	c := newOpenAIRejectedFieldTestContext(normal)
	c.Set("api_key", &APIKey{ID: 7})
	c.Set(openAIRelayCacheDecision, "existing")
	cache := &sessionMemoryCache{}
	defer cache.Close()
	turn := &codexCompactTurn{cache: cache}
	prepare := func(body []byte) []byte {
		return turn.prepare(c, 1, "https://compat.example/v1/responses", "session", body)
	}
	require.Equal(t, normal, prepare(normal))
	snapshot := *turn.pending
	scope := turn.scope
	require.Equal(t, checkpoint, prepare(checkpoint), "unfinished upstream call")
	cache.Store(scope, openAICompatSessionResponseBinding{ExpiresAt: snapshot.expires})
	require.Equal(t, checkpoint, prepare(checkpoint), "unexpected cache entry type")
	cache.Store(scope, snapshot)
	for path, value := range map[string]any{
		"input.1.role": "assistant", "input.1.content.0.text": "ordinary question", "input.0.content.0.text": strings.Repeat("other", 4100),
		"prompt_cache_key": "other", "model": "gpt-6.3-astra-high", "instructions": "other", "tool_choice": "required", "previous_response_id": "resp_1",
	} {
		body, err := sjson.SetBytes(checkpoint, path, value)
		require.NoError(t, err)
		require.Equal(t, body, prepare(body), path)
	}
	missing, err := sjson.DeleteBytes(checkpoint, "prompt_cache_key")
	require.NoError(t, err)
	require.Equal(t, missing, prepare(missing))
	omitted, err := sjson.DeleteBytes(checkpoint, "tools")
	require.NoError(t, err)
	require.Equal(t, "none", gjson.GetBytes(prepare(omitted), "tool_choice").Str)
	require.False(t, turn.rejected(403, nil))
	require.True(t, turn.rejected(413, nil))
	require.True(t, turn.rejected(400, []byte(`{"error":{"code":"context_length_exceeded"}}`)))
	snapshot.expires = time.Now().Add(-time.Second)
	cache.Store(scope, snapshot)
	require.Equal(t, checkpoint, prepare(checkpoint))
}

func TestCodexCheckpointHistoryGuards(t *testing.T) {
	const message = `{"type":"message","role":"user","content":[{"text":"hello"},{"image_url":"data:one"}]}`
	const tool = `{"type":"function_call","name":"lookup","arguments":"{}","seq":9007199254740992}`
	const appended = `, {"role":"user","content":"checkpoint"}]`
	input := gjson.Parse("[" + message + "," + tool + "]")
	prior := codexToolSnapshot{history: checkpointHistory(input, nil)}
	require.Equal(t, prior.history, checkpointHistory(input, prior.history))
	newMessage := strings.Replace(message, "hello", `h\u0065llo`, 1)
	require.NotEqual(t, message, newMessage)
	require.Nil(t, prior.compareHistory(gjson.Parse("[ "+newMessage+", "+tool+appended)))
	for _, tc := range []struct {
		name, first, second string
		want                checkpointDifference
	}{
		{"image", strings.Replace(message, "data:one", "data:two", 1), tool, checkpointDifference{0, "message", "content"}},
		{"text", strings.Replace(message, "hello", "Hello", 1), tool, checkpointDifference{0, "message", "content"}},
		{"message order", tool, message, checkpointDifference{0, "function_call", "type"}},
		{"arguments", message, strings.Replace(tool, "{}", "{ }", 1), checkpointDifference{1, "function_call", "arguments"}},
		{"large integer", message, strings.Replace(tool, "992", "993", 1), checkpointDifference{1, "function_call", "other"}},
		{"duplicate key", message, strings.Replace(tool, `"seq":`, `"seq":42,"seq":`, 1), checkpointDifference{1, "function_call", "raw_only"}},
		{"private type", message, strings.Replace(tool, "function_call", "private-type", 1), checkpointDifference{1, "other", "type"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := prior.compareHistory(gjson.Parse("[" + tc.first + "," + tc.second + appended))
			require.Equal(t, &tc.want, got)
		})
	}
	require.NotNil(t, prior.compareHistory(input), "must have a suffix")
	require.NotNil(t, prior.compareHistory(gjson.Parse("["+message+"]")))
	oversized := gjson.Parse("[" + strings.Repeat("{},", 2048) + "{}]")
	require.Empty(t, checkpointHistory(oversized, nil))
}

func BenchmarkCodexCheckpointHistory(b *testing.B) {
	// Roughly 8 MiB of existing tool replies, followed by one new message.
	image := `{"type":"function_call_output","output":[{"type":"input_image","image_url":"data:image/png;base64,` + strings.Repeat("A", 256<<10) + `"}]},`
	input := gjson.Parse("[" + strings.Repeat(image, 32) + `{"type":"message","content":"next"}]`)
	previous := checkpointHistory(input, nil)[:32]
	b.ReportAllocs()
	b.SetBytes(int64(len(input.Raw)))
	for b.Loop() {
		checkpointHistory(input, previous)
	}
}
