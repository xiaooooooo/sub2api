package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type gatewayTuningHandlerRepoStub struct {
	settingHandlerRepoStub
}

func (s *gatewayTuningHandlerRepoStub) Set(_ context.Context, key, value string) error {
	if s.values == nil {
		s.values = make(map[string]string)
	}
	s.values[key] = value
	return nil
}

func gatewayTuningHandlerTestConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Gateway.StreamKeepaliveInterval = 10
	cfg.Gateway.MaxIdleConns = 5000
	cfg.Gateway.MaxIdleConnsPerHost = 500
	cfg.Gateway.IdleConnTimeoutSeconds = 90
	cfg.Gateway.OpenAIWS.StickySessionTTLSeconds = 600
	cfg.Gateway.OpenAIScheduler.StickyEscapeTTFTMs = 15000
	return cfg
}

func TestSettingHandlerUpdateGatewayTuningPromptCacheCompatibility(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, test := range []struct {
		name        string
		explicitOff bool
	}{
		{name: "legacy client omits prompt cache"},
		{name: "explicit master off preserves child settings", explicitOff: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := gatewayTuningHandlerTestConfig()
			cfg.PromptCache = config.PromptCacheConfig{
				Enabled: true, DomainRouting: true, ModelPinning: true, ToolsSort: true,
				AnthropicAuto: true, OpenAIAuto: true, Metrics: true, StickyTTL: 3600,
				MinTokens: 2048, AnthropicTTL: "1h", CircuitFailures: 5, ColdWaitMaxMS: 450,
			}
			repo := &gatewayTuningHandlerRepoStub{}
			svc := service.NewSettingService(repo, cfg)
			require.NoError(t, svc.LoadGatewayTuning(t.Context()))
			current := svc.GatewayTuning()
			rawValues, err := json.Marshal(current.Values)
			require.NoError(t, err)
			var values map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(rawValues, &values))
			delete(values, "prompt_cache")
			values["key_limit"] = json.RawMessage(`23`)
			want := current.Values.PromptCache
			if test.explicitOff {
				values["prompt_cache"] = json.RawMessage(`{"enabled":false}`)
				want.Enabled = false
			}
			body, err := json.Marshal(map[string]any{"version": current.Version, "values": values})
			require.NoError(t, err)
			recorder := httptest.NewRecorder()
			ginContext, _ := gin.CreateTestContext(recorder)
			ginContext.Request = httptest.NewRequest(http.MethodPut, "/api/v1/admin/settings/gateway-tuning", bytes.NewReader(body))
			ginContext.Request.Header.Set("Content-Type", "application/json")
			handler := NewSettingHandler(svc, nil, nil, nil, nil, nil, nil)

			handler.UpdateGatewayTuning(ginContext)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			var result struct {
				Data service.GatewayTuningSettings `json:"data"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
			require.NotNil(t, result.Data.Values)
			require.Equal(t, want, result.Data.Values.PromptCache)
			require.Equal(t, 23, cfg.Tuning().KeyLimit)
			require.Equal(t, want, cfg.Tuning().PromptCache)
			require.Greater(t, result.Data.Version, current.Version)

			restarted := service.NewSettingService(repo, gatewayTuningHandlerTestConfig())
			require.NoError(t, restarted.LoadGatewayTuning(t.Context()))
			require.Equal(t, want, restarted.GatewayTuning().Values.PromptCache)
			require.Equal(t, result.Data.Version, restarted.GatewayTuning().Version)
		})
	}
}
