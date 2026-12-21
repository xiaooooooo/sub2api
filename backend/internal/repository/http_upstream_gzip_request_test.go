package repository

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func newGzipTestService(hosts ...string) *httpUpstreamService {
	cfg := &config.Config{Gateway: config.GatewayConfig{UpstreamGzipRequestHosts: hosts}}
	cfg.GatewayPauses = &config.GatewayPauses{}
	svc, ok := NewHTTPUpstream(cfg).(*httpUpstreamService)
	if !ok {
		panic("unexpected HTTP upstream implementation in gzip test")
	}
	return svc
}

type gzipRoundTripFunc func(*http.Request) (*http.Response, error)

func (f gzipRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUpstreamGzipExplicitRejection(t *testing.T) {
	for _, tc := range []struct {
		status   int
		body     string
		rejected bool
	}{
		{422, `{"error":{"code":"content_encoding_not_supported"}}`, true},
		{422, `{"detail":"Gzip compression not supported."}`, true},
		{400, "Unsupported request Content-Encoding: gzip", true},
		{422, `{"message":"invalid JSON"}`, false},
		{422, `{"input":"gzip compression not supported"}`, false},
		{500, "gzip compression not supported", false},
	} {
		resp := &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
		require.Equal(t, tc.rejected, upstreamRejectedGzip(resp))
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, tc.body, string(data))
	}
}

func TestUpstreamGzipAutoFallback(t *testing.T) {
	svc := newGzipTestService()
	svc.cfg.Gateway.UpstreamGzipAuto = true
	body := gzipRepeatableJSON()
	var encodings []string
	base := gzipRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		encoding := req.Header.Get("Content-Encoding")
		encodings = append(encodings, encoding)
		if encoding == "gzip" {
			if gunzipTestBody(t, req.Body) != body {
				t.Fatal("corrupt gzip payload")
			}
		} else {
			raw, err := io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil || string(raw) != body || req.ContentLength != int64(len(body)) || req.Header.Get("Content-Type") != "application/json" {
				t.Fatal("plain request did not preserve original bytes and headers")
			}
		}
		if len(encodings) == 1 {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"unsupported_content_encoding"}}`))}, nil
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	for i, host := range []string{"api.test", "API.test", "api.test:8443", "new.test", "api.test", "api.test"} {
		accountID := int64(1)
		if i == 4 {
			accountID = 2
		}
		client := svc.httpClientWithGzip(&http.Client{Transport: base}, accountID)
		req := newGzipJSONRequest(t, host, body)
		if i == 5 {
			svc.cfg.GatewayPauses.Record(gzipTarget(req, accountID), time.Now().Add(-time.Second))
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("unexpected status %d", resp.StatusCode)
		}
	}
	if got := strings.Join(encodings, ","); got != "gzip,,,gzip,gzip,gzip,gzip" {
		t.Fatalf("unexpected encodings %q", got)
	}
}

func TestUpstreamGzipEncodedErrors(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		retry         bool
	}{
		{"explicit", `{"error":{"code":"unsupported_content_encoding"}}`, true},
		{"unrelated", `{"error":{"code":"invalid_parameter"}}`, false},
		{"oversize", "gzip is not supported" + strings.Repeat(" ", 8192), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var encoded bytes.Buffer
			writer := gzip.NewWriter(&encoded)
			_, err := io.WriteString(writer, tc.message)
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			svc := newGzipTestService()
			svc.cfg.Gateway.UpstreamGzipAuto = true
			var encodings []string
			base := gzipRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				_ = req.Body.Close()
				encodings = append(encodings, req.Header.Get("Content-Encoding"))
				if len(encodings) > 1 {
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: 400, Header: http.Header{"Content-Encoding": {"gzip"}}, Body: io.NopCloser(bytes.NewReader(encoded.Bytes()))}, nil
			})
			req := newGzipJSONRequest(t, "api.test", gzipRepeatableJSON())
			req.Header.Set("Accept-Encoding", "gzip")
			resp, err := svc.httpClientWithGzip(&http.Client{Transport: base}, 1).Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, resp.Body.Close()) })
			remembered := svc.cfg.GatewayPauses.Active(gzipTarget(req, 1))
			require.Equal(t, tc.retry, remembered)
			if tc.retry {
				require.Equal(t, []string{"gzip", ""}, encodings)
				return
			}
			require.Equal(t, []string{"gzip"}, encodings)
			require.Equal(t, "gzip", resp.Header.Get("Content-Encoding"))
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, encoded.Bytes(), got)
		})
	}
	require.False(t, excludesGzip([]string{"gzip, br"}))
	require.False(t, excludesGzip([]string{"*"}))
	require.True(t, excludesGzip([]string{"*, gzip;q=0"}))
}

func TestUpstreamGzipAutoRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		message   string
		wantCalls int
	}{
		{"encoding header", 415, "", 2},
		{"explicit message", 400, `{"message":"Unsupported Content-Encoding: gzip"}`, 2},
		{"string error", 415, `{"error":"gzip is not supported"}`, 2},
		{"media type", 415, "unsupported media type", 1},
		{"invalid input", 400, "invalid JSON", 1},
		{"large error", 400, strings.Repeat("x", 10000), 1},
		{"auth", 401, "unsupported content-encoding", 1},
		{"rate limited", 429, "unsupported content-encoding", 1},
		{"server", 503, "unsupported content-encoding", 1},
		{"network error", 0, "", 1},
		{"SSE", 200, "data: hello", 1},
		{"allowlist only", 400, "unsupported content-encoding", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newGzipTestService("api.test")
			svc.cfg.Gateway.UpstreamGzipAuto = tc.name != "allowlist only"
			calls := 0
			reader := strings.NewReader(tc.message)
			base := gzipRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				_ = req.Body.Close()
				if tc.status == 0 {
					return nil, errors.New("timeout")
				}
				headers := make(http.Header)
				if tc.name == "encoding header" {
					headers.Set("Accept-Encoding", "identity")
				}
				if tc.status == 200 {
					headers.Set("Content-Type", "text/event-stream")
				}
				reader.Reset(tc.message)
				return &http.Response{StatusCode: tc.status, Header: headers, Body: io.NopCloser(reader)}, nil
			})
			client := svc.httpClientWithGzip(&http.Client{Transport: base}, 1)
			resp, err := client.Do(newGzipJSONRequest(t, "api.test", gzipRepeatableJSON()))
			if calls != tc.wantCalls || (err != nil) != (tc.status == 0) {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if resp != nil {
				defer func() { _ = resp.Body.Close() }()
				if tc.status == 200 && reader.Len() != len(tc.message) {
					t.Fatal("stream was read before returning to caller")
				}
				data, err := io.ReadAll(resp.Body)
				if err != nil || string(data) != tc.message {
					t.Fatal("response was not preserved")
				}
			}
		})
	}
}

func TestUpstreamGzipAutoConcurrent(t *testing.T) {
	svc := newGzipTestService()
	svc.cfg.Gateway.UpstreamGzipAuto = true
	base := gzipRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		_ = req.Body.Close()
		if req.Header.Get("Content-Encoding") == "gzip" {
			return &http.Response{StatusCode: 415, Body: io.NopCloser(strings.NewReader("Unsupported Content-Encoding"))}, nil
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	client := svc.httpClientWithGzip(&http.Client{Transport: base}, 1)
	var wg sync.WaitGroup
	for range 16 {
		req := newGzipJSONRequest(t, "api.test", gzipRepeatableJSON())
		wg.Go(func() {
			resp, err := client.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Errorf("unexpected status %d", resp.StatusCode)
			}
		})
	}
	wg.Wait()
}

func newGzipJSONRequest(t *testing.T, host, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://"+host+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	return req
}

func gzipRepeatableJSON() string {
	return `{"model":"glm-5.3","messages":[` +
		strings.Repeat(`{"role":"user","content":"the quick brown fox jumps over the lazy dog"},`, 800) +
		`{"role":"user","content":"end"}]}`
}

func gunzipTestBody(t *testing.T, rc io.ReadCloser) string {
	t.Helper()
	defer func() { _ = rc.Close() }()
	gz, err := gzip.NewReader(rc)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	decoded, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	return string(decoded)
}

func TestGzipUpstreamRequestBodyCompresses(t *testing.T) {
	svc := newGzipTestService("opencode.ai")
	body := gzipRepeatableJSON()
	req := newGzipJSONRequest(t, "opencode.ai", body)

	out := svc.gzipRequestWithSettings(req, svc.cfg.Tuning(), 1)
	if out == req {
		t.Fatal("expected the request to be compressed")
	}
	if got := out.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if out.ContentLength <= 0 || out.ContentLength >= req.ContentLength {
		t.Fatalf("ContentLength = %d, want smaller than %d", out.ContentLength, req.ContentLength)
	}
	if got := gunzipTestBody(t, out.Body); got != body {
		t.Fatal("decoded body does not match the original")
	}

	replay, err := out.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	if got := gunzipTestBody(t, replay); got != body {
		t.Fatal("GetBody does not replay the original JSON")
	}
}

func TestGzipUpstreamRequestBodySkips(t *testing.T) {
	bigBody := gzipRepeatableJSON()
	tests := []struct {
		name string
		req  func(t *testing.T) *http.Request
		svc  *httpUpstreamService
	}{
		{
			name: "small body",
			svc:  newGzipTestService("opencode.ai"),
			req: func(t *testing.T) *http.Request {
				return newGzipJSONRequest(t, "opencode.ai", `{"a":1}`)
			},
		},
		{
			name: "host not allowlisted",
			svc:  newGzipTestService("example.com"),
			req: func(t *testing.T) *http.Request {
				return newGzipJSONRequest(t, "opencode.ai", bigBody)
			},
		},
		{
			name: "non json content type",
			svc:  newGzipTestService("opencode.ai"),
			req: func(t *testing.T) *http.Request {
				req := newGzipJSONRequest(t, "opencode.ai", bigBody)
				req.Header.Set("Content-Type", "text/plain")
				return req
			},
		},
		{
			name: "already encoded",
			svc:  newGzipTestService("opencode.ai"),
			req: func(t *testing.T) *http.Request {
				req := newGzipJSONRequest(t, "opencode.ai", bigBody)
				req.Header.Set("Content-Encoding", "br")
				return req
			},
		},
		{
			name: "signed body",
			svc:  newGzipTestService("opencode.ai"),
			req: func(t *testing.T) *http.Request {
				req := newGzipJSONRequest(t, "opencode.ai", bigBody)
				req.Header.Set("Digest", "sha-256=:abc:")
				return req
			},
		},
		{
			name: "incompressible",
			svc:  newGzipTestService("opencode.ai"),
			req: func(t *testing.T) *http.Request {
				raw := make([]byte, 64<<10)
				if _, err := rand.Read(raw); err != nil {
					t.Fatal(err)
				}
				return newGzipJSONRequest(t, "opencode.ai", string(raw))
			},
		},
		{
			name: "stale content length",
			svc:  newGzipTestService("opencode.ai"),
			req: func(t *testing.T) *http.Request {
				req := newGzipJSONRequest(t, "opencode.ai", bigBody)
				req.ContentLength = int64(len(bigBody)) - 10
				return req
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.req(t)
			if out := tt.svc.gzipRequestWithSettings(req, tt.svc.cfg.Tuning(), 1); out != req {
				t.Fatalf("%s: request should not be compressed", tt.name)
			}
		})
	}
}

func TestUpstreamGzipHostAllowed(t *testing.T) {
	patterns := []string{"opencode.ai", " *.Example.com ", "*.opencode.ai"}
	tests := []struct {
		host string
		want bool
	}{
		{"opencode.ai", true},
		{"OpenCode.AI", true},
		{"api.opencode.ai", true},
		{"example.com", false}, // wildcard requires a subdomain
		{"sub.example.com", true},
		{"badexample.com", false},
		{"other.ai", false},
	}
	for _, tt := range tests {
		if got := upstreamGzipHostAllowed(tt.host, patterns); got != tt.want {
			t.Errorf("upstreamGzipHostAllowed(%q) = %v, want %v", tt.host, got, tt.want)
		}
	}
}
