package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type headerWaitRecorder struct {
	httpUpstreamRecorder
	beforeHeaders func()
}

func (u *headerWaitRecorder) Do(req *http.Request, proxy string, id int64, limit int) (*http.Response, error) {
	u.beforeHeaders()
	return &http.Response{StatusCode: 400}, nil
}

func TestHTTPHeaderKeepalive(t *testing.T) {
	for _, mode := range []string{"fast", "late", "disabled", "unary"} {
		t.Run(mode, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			before := OpenAICompactKeepaliveAdjustedWrittenSize(c)
			writer := c.Writer
			upstream := &headerWaitRecorder{beforeHeaders: func() {
				raw, active := c.Get(openAICompactSSEKeepaliveKey)
				require.Equal(t, mode == "late" || mode == "fast", active)
				if mode == "late" {
					heartbeat, ok := raw.(*openAICompactSSEKeepalive)
					require.True(t, ok)
					require.True(t, heartbeat.beat())
					require.True(t, rec.Flushed)
				}
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			svc.cfg.Gateway.OpenAIHeaderKeepalive = mode != "disabled"
			svc.cfg.Gateway.StreamKeepaliveInterval = 30
			resp, err := svc.doOpenAIResponsesUpstream(c, mode != "unary", c.Request, "", &Account{Type: AccountTypeAPIKey})
			require.NoError(t, err)
			require.Same(t, writer, c.Writer)
			require.Equal(t, before, OpenAICompactKeepaliveAdjustedWrittenSize(c))
			writeResponsesUpstreamError(c, resp.StatusCode, "invalid_request_error", "invalid")
			if mode == "late" {
				require.Equal(t, 200, rec.Code)
				require.Contains(t, rec.Body.String(), ": keepalive\n\nevent: response.failed")
			} else {
				require.Equal(t, 400, rec.Code)
				require.JSONEq(t, `{"error":{"type":"invalid_request_error","message":"invalid"}}`, rec.Body.String())
			}
		})
	}
}
