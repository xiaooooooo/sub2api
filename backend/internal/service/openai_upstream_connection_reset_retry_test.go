package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const openAIResetRetryCompletedStream = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_reset_retry","status":"in_progress"}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","delta":"recovered","output_index":0}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"resp_reset_retry","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"recovered"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}` + "\n\n"

// openAIResetRetryUpstream scripts one upstream outcome per attempt and records
// the request bodies so a replay can be compared with the original attempt.
type openAIResetRetryUpstream struct {
	responses []*http.Response
	errors    []error
	// clearGetBody simulates a one-shot request body: after the first send the
	// request can no longer be recreated from GetBody.
	clearGetBody bool

	requests []*http.Request
	bodies   [][]byte
}

func (u *openAIResetRetryUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	attempt := len(u.requests)
	u.requests = append(u.requests, req)
	if req.Body != nil {
		body, readErr := io.ReadAll(req.Body)
		if readErr == nil {
			u.bodies = append(u.bodies, append([]byte(nil), body...))
			_ = req.Body.Close()
			req.Body = io.NopCloser(bytes.NewReader(body))
		}
	}
	if u.clearGetBody {
		req.GetBody = nil
	}
	if attempt < len(u.errors) && u.errors[attempt] != nil {
		return nil, u.errors[attempt]
	}
	if attempt < len(u.responses) {
		return u.responses[attempt], nil
	}
	return nil, errors.New("unexpected upstream attempt")
}

func (u *openAIResetRetryUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func newOpenAIResetRetryForward(t *testing.T, upstream HTTPUpstream, ctx context.Context) (*gin.Context, *httptest.ResponseRecorder, []byte, *OpenAIGatewayService) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-5.5","stream":true,"input":[{"type":"message","role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	if ctx == nil {
		ctx = context.Background()
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)
	c.Request.Header.Set("Content-Type", "application/json")
	return c, rec, body, &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
}

func newOpenAIResetRetryAccount() *Account {
	return &Account{
		ID:          8933,
		Name:        "openai-oauth",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-account"},
		Status:      StatusActive,
		Schedulable: true,
	}
}

func openAIResetRetryStreamResponse(requestID string, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{requestID}},
		Body:       body,
	}
}

// A fully consumed POST can be billed even before the first response byte.
func TestOpenAIForwardDoesNotReplayAmbiguousConnectionReset(t *testing.T) {
	for _, tc := range []struct {
		name         string
		transportErr error
	}{
		{"before headers", syscall.ECONNRESET},
		{"closed idle", &url.Error{Op: "Post", URL: "https://api.test", Err: errors.New("http: server closed idle connection")}},
		{"stream before output", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &openAIResetRetryUpstream{errors: []error{tc.transportErr}, responses: []*http.Response{
				openAIResetRetryStreamResponse("rid-reset", &openAIStreamReadThenErrorCloser{reader: strings.NewReader(""), err: syscall.ECONNRESET}),
				openAIResetRetryStreamResponse("rid-unused", io.NopCloser(strings.NewReader(openAIResetRetryCompletedStream))),
			}}
			c, rec, body, svc := newOpenAIResetRetryForward(t, upstream, nil)
			_, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover), "another account could duplicate billing")
			require.Len(t, upstream.requests, 1)
			require.Len(t, upstream.bodies, 1)
			require.NotEmpty(t, upstream.bodies[0])
			require.NotContains(t, rec.Body.String(), "response.completed")
		})
	}
}

// 已经向客户端写出字节后再重置：SSE 无法续传，不得重放（回归）。
func TestOpenAIForwardDoesNotRetryConnectionResetAfterClientOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &openAIResetRetryUpstream{
		responses: []*http.Response{
			openAIResetRetryStreamResponse("rid-reset-after-output", &openAIStreamReadThenErrorCloser{
				reader: strings.NewReader("event: response.output_text.delta\n" +
					`data: {"type":"response.output_text.delta","delta":"partial","output_index":0}` + "\n\n"),
				err: syscall.ECONNRESET,
			}),
		},
	}
	c, rec, body, svc := newOpenAIResetRetryForward(t, upstream, nil)

	_, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)

	require.Error(t, err)
	require.Contains(t, err.Error(), "stream read error")
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "a post-output reset cannot be replayed")
	require.Len(t, upstream.requests, 1, "no replay once bytes reached the client")
	require.Contains(t, rec.Body.String(), "partial")
}

// 超时 / 客户端取消不是共享连接被重置，不得重放。
func TestOpenAIForwardDoesNotRetryConnectionResetOnTimeoutOrCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	timeoutErr := &url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: &net.OpError{
		Op: "read", Net: "tcp", Err: openAIResetRetryTimeoutError{},
	}}
	for _, tc := range []struct {
		name string
		err  error
		ctx  context.Context
	}{
		{name: "deadline_exceeded", err: &url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: context.DeadlineExceeded}},
		{name: "network_timeout", err: timeoutErr},
		{name: "client_canceled", err: &url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: syscall.ECONNRESET}, ctx: canceledOpenAIResetRetryContext()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &openAIResetRetryUpstream{
				errors: []error{tc.err},
				responses: []*http.Response{
					openAIResetRetryStreamResponse("rid-unused", io.NopCloser(strings.NewReader(openAIResetRetryCompletedStream))),
				},
			}
			c, _, body, svc := newOpenAIResetRetryForward(t, upstream, tc.ctx)

			_, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)

			require.Error(t, err)
			require.Len(t, upstream.requests, 1, "timeout/cancel must not be replayed")
		})
	}
}

// body 不可重放（GetBody 为空）时放弃重放，返回原错误。
func TestOpenAIForwardDoesNotRetryConnectionResetWhenBodyIsNotReplayable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &openAIResetRetryUpstream{
		clearGetBody: true,
		errors:       []error{syscall.ECONNRESET},
		responses: []*http.Response{
			openAIResetRetryStreamResponse("rid-unused", io.NopCloser(strings.NewReader(openAIResetRetryCompletedStream))),
		},
	}
	c, _, body, svc := newOpenAIResetRetryForward(t, upstream, nil)

	_, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)

	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr))
	require.Len(t, upstream.requests, 1, "a body that cannot be recreated must not be replayed")
}

func TestOpenAIUpstreamConnectionResetClassifier(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "econnreset", err: syscall.ECONNRESET, want: true},
		{name: "wrapped_econnreset", err: &url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: &net.OpError{
			Op: "read", Net: "tcp", Err: syscall.ECONNRESET,
		}}, want: true},
		{name: "unexpected_eof", err: io.ErrUnexpectedEOF, want: true},
		{name: "plain_eof", err: errors.New("EOF"), want: true},
		{name: "wrapped_eof", err: errors.New(`Post "https://upstream/v1/messages": EOF`), want: true},
		{name: "proxy_eof", err: errors.New("proxyconnect tcp: EOF"), want: false},
		{name: "proxy_connect_eof", err: &url.Error{Op: "Post", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: io.EOF}}, want: false},
		{name: "proxy_connect_reset", err: &url.Error{Op: "Post", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: syscall.ECONNRESET}}, want: false},
		{name: "read_eof", err: &url.Error{Op: "Post", Err: &net.OpError{Op: "read", Net: "tcp", Err: io.EOF}}, want: true},
		{name: "http2_connection_lost", err: errors.New("http2: client connection lost"), want: true},
		{name: "http2_goaway", err: errors.New("http2: server sent GOAWAY and closed the connection; LastStreamID=3"), want: true},
		{name: "http2_stream_error", err: errors.New("stream error: stream ID 5; INTERNAL_ERROR"), want: true},
		{name: "context_canceled", err: context.Canceled, want: false},
		{name: "deadline_exceeded", err: context.DeadlineExceeded, want: false},
		{name: "timeout_text", err: errors.New("http2: timeout awaiting response headers"), want: false},
		{name: "connection_refused", err: errors.New("dial tcp 192.0.2.1:443: connect: connection refused"), want: false},
		{name: "dial_reset", err: &url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: &net.OpError{
			Op: "dial", Net: "tcp", Err: syscall.ECONNRESET,
		}}, want: false},
		{name: "dns", err: errors.New(`lookup upstream.example: no such host`), want: false},
		{name: "unrelated", err: errors.New("boom"), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isUpstreamConnectionResetError(tc.err))
		})
	}
}

type openAIResetRetryTimeoutError struct{}

func (openAIResetRetryTimeoutError) Error() string   { return "i/o timeout" }
func (openAIResetRetryTimeoutError) Timeout() bool   { return true }
func (openAIResetRetryTimeoutError) Temporary() bool { return true }

func canceledOpenAIResetRetryContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// 流式读错误在首字节前才标记为可由 Forward 重放；其他读错误保持原有 failover 语义。
func TestOpenAIStreamReadErrorAvoidsFailoverOnConnectionReset(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name      string
		payload   string
		err       error
		wantReset bool
	}{
		{name: "reset_before_output", payload: "", err: syscall.ECONNRESET, wantReset: true},
		{name: "unexpected_eof_before_output", payload: "", err: io.ErrUnexpectedEOF, wantReset: true},
		{name: "other_read_error", payload: "", err: errors.New("boom"), wantReset: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
			resp := openAIResetRetryStreamResponse("rid-stream-reset", &openAIStreamReadThenErrorCloser{
				reader: strings.NewReader(tc.payload),
				err:    tc.err,
			})

			_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, newOpenAIResetRetryAccount(), time.Now(), "gpt-5.5", "gpt-5.5")

			var failoverErr *UpstreamFailoverError
			require.Error(t, err)
			require.Equal(t, !tc.wantReset, errors.As(err, &failoverErr))
			if tc.wantReset {
				require.ErrorIs(t, err, tc.err)
			}
			require.False(t, c.Writer.Written(), "no client-visible byte before the first output")
		})
	}
}
