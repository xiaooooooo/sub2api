package repository

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGatewayTimingBodyCloseDefersLoggingUntilRetryCompletes(t *testing.T) {
	t.Setenv("SUB2API_GATEWAY_TIMING_LOG", "1")
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	ctx := service.BeginGatewayOutputTiming(context.Background())
	service.SuppressGatewayOutputTimingBodyCloseLog(ctx)

	firstReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/v1/messages", nil)
	require.NoError(t, err)
	firstReq = service.TraceGatewayUpstreamRequest(firstReq)
	firstBody := &gatewayTimingBody{
		ReadCloser: io.NopCloser(strings.NewReader("first failed response")),
		ctx:        firstReq.Context(),
		protocol:   "anthropic",
		failed:     true,
	}
	require.NoError(t, firstBody.Close())
	require.Empty(t, logs.String(), "closing a retryable response must not finalize timing logging")

	secondReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/v1/messages", nil)
	require.NoError(t, err)
	secondReq = service.TraceGatewayUpstreamRequest(secondReq)
	finalResponse := &http.Response{Request: secondReq}
	finalResponse.Body = &gatewayTimingBody{
		ReadCloser: io.NopCloser(strings.NewReader("final response")),
		ctx:        secondReq.Context(),
		protocol:   "anthropic",
	}
	require.NoError(t, finalResponse.Body.Close())
	service.LogGatewayOutputTiming(finalResponse, "anthropic")

	require.Contains(t, logs.String(), "retry_count=1")
	require.Contains(t, logs.String(), "protocol=anthropic")
}
