package service

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type compatibilityAccounts struct {
	AccountRepository
	account *Account
}

func (a compatibilityAccounts) GetByID(context.Context, int64) (*Account, error) {
	return a.account, nil
}

type compatibilityUpstream struct {
	HTTPUpstream
	send func(*http.Request) (*http.Response, error)
}

func (u compatibilityUpstream) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u.send(r)
}

func TestProbeUpstreamCompatibility(t *testing.T) {
	for _, mode := range []string{"success", "ignored", "gzip_rejected", "http_error", "stream_error", "not_sse", "no_id", "reasoning", "oauth", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://relay.example:8443/v1", "api_key": "fixture"}}
			if mode == "oauth" {
				account.Type = AccountTypeOAuth
			}
			svc := &AccountTestService{cfg: &config.Config{}, accountRepo: compatibilityAccounts{account: account}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var memory string
			calls := 0
			svc.httpUpstream = compatibilityUpstream{send: func(req *http.Request) (*http.Response, error) {
				calls++
				require.True(t, HTTPUpstreamRedirectsDisabled(req.Context()))
				require.Equal(t, HTTPUpstreamProfileOpenAIProbe, HTTPUpstreamProfileFromContext(req.Context()))
				require.Equal(t, "https://relay.example:8443/v1/responses", req.URL.String())
				compressed := req.Header.Get("Content-Encoding") == "gzip"
				var reader io.Reader = req.Body
				if compressed {
					gz, err := gzip.NewReader(req.Body)
					require.NoError(t, err)
					defer func() { require.NoError(t, gz.Close()) }()
					reader = gz
				}
				data, err := io.ReadAll(reader)
				require.NoError(t, err)
				body := gjson.ParseBytes(data)
				require.True(t, body.Get("stream").Bool())
				require.Equal(t, gjson.False, body.Get("store").Type)
				require.Equal(t, "org/Model", body.Get("model").Str)
				prompt := body.Get("input.0.content").Str
				code := 200
				reply := "READY"
				id := "resp_first"
				switch {
				case compressed:
					require.Empty(t, body.Get("previous_response_id").Str)
					if mode == "gzip_rejected" {
						code = 415
					}
					reply = strings.TrimPrefix(prompt, "Reply only with this exact code: ")
				case calls == 1:
					memory = strings.Fields(prompt)[3]
					require.Len(t, memory, 16)
					if mode == "http_error" {
						code = 429
					}
					if mode == "no_id" {
						id = ""
					}
					if mode == "cancel" {
						cancel()
					}
				default:
					require.Equal(t, "resp_first", body.Get("previous_response_id").Str)
					require.NotContains(t, string(data), memory)
					if mode != "ignored" {
						reply = memory
					}
				}
				event := fmt.Sprintf(`{"type":"response.completed","response":{"status":"completed","id":%q,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}]}}`, id, reply)
				if mode == "reasoning" {
					event = strings.Replace(event, `"output":[`, `"output":[{"type":"reasoning"},`, 1)
				}
				stream := "data: " + event + "\n\n"
				if mode == "stream_error" {
					stream = "data: {\"type\":\"response.failed\"}\n\n"
				}
				if mode == "not_sse" {
					stream = event
				}
				return &http.Response{ProtoMajor: 2, StatusCode: code, Body: io.NopCloser(strings.NewReader(stream))}, nil
			}}
			result, err := svc.ProbeUpstreamCompatibility(ctx, 1, "org/Model")
			if mode == "oauth" {
				require.Error(t, err)
				require.Zero(t, calls)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "relay.example:8443", result.Host)
			require.Equal(t, "http2", result.Protocol)
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), memory)
			require.NotContains(t, string(encoded), "resp_first")
			switch mode {
			case "success":
				require.Equal(t, 3, calls)
				require.Equal(t, "ok", result.Continuation)
				require.Equal(t, "ok", result.Gzip)
			case "ignored":
				require.Equal(t, "mismatch", result.Continuation)
				require.Equal(t, "ok", result.Gzip)
			case "gzip_rejected":
				require.Equal(t, 3, calls)
				require.Equal(t, "http_415", result.Gzip)
			case "no_id", "reasoning":
				require.Equal(t, "ok", result.Gzip)
				require.Equal(t, 2, calls)
				require.Equal(t, "no_binding", result.Continuation)
			case "cancel":
				require.Equal(t, 1, calls)
				require.Equal(t, "timeout", result.Gzip)
			default:
				require.Equal(t, 1, calls)
				require.NotEqual(t, "ok", result.Baseline)
				require.Equal(t, "skipped", result.Continuation)
			}
		})
	}
}
