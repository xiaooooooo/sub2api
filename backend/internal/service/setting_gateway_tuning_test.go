package service

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestGatewayTuningPersistsWithoutOverwritingStartup(t *testing.T) {
	cfg := &config.Config{}
	g := &cfg.Gateway
	g.StreamKeepaliveInterval = 10
	g.OpenAIHeaderKeepalive = true
	g.MaxIdleConns = 240
	g.MaxIdleConnsPerHost = 100
	g.IdleConnTimeoutSeconds = 90
	g.OpenAIWS.StickySessionTTLSeconds = 3600
	g.OpenAIScheduler.StickyEscapeTTFTMs = 15000
	g.OpenAIRelaySessionHosts = []string{"relay.example.com"}
	g.OpenAIHTTPContinuationTargets = []string{"relay.example.com/model-X"}
	g.OpenAITransportHosts = []string{"relay.example.com=http2/2"}
	repo := newChannelMonitorOrderSettingRepo()
	svc := NewSettingService(repo, cfg)
	ctx := t.Context()
	require.NoError(t, svc.LoadGatewayTuning(ctx))
	initial := svc.GatewayTuning()
	require.False(t, initial.Values.IncrementalEnabled)
	require.True(t, initial.Values.CacheAuto)
	auto := cfg.GatewayDefaults()
	auto.CacheHosts = nil
	auto.CacheAuto = false
	require.Error(t, auto.Validate())
	auto.CacheAuto = true
	require.NoError(t, auto.Validate())
	require.True(t, initial.Values.DirectH2Fallback)
	require.False(t, initial.Values.KeyEnabled)
	require.Equal(t, 16, initial.Values.KeyLimit)
	require.Equal(t, 2, initial.Values.Policies["relay.example.com"].Shards)
	next := cfg.GatewayDefaults()
	next.KeyEnabled = true
	next.DirectH2Fallback = false
	next.CacheEnabled = false
	next.CacheAuto = false
	next.HeaderKeepalive = false
	next.TransportHosts = []string{"relay.example.com=http2/4"}
	require.NoError(t, next.Validate())
	require.NoError(t, svc.SaveGatewayTuning(ctx, initial.Version, next))
	require.ErrorIs(t, svc.SaveGatewayTuning(ctx, initial.Version, *initial.Values), ErrTuningChanged)
	require.True(t, cfg.Tuning().KeyEnabled)
	require.False(t, cfg.Tuning().CacheEnabled)
	require.True(t, svc.GatewayTuning().Defaults.CacheEnabled)
	require.True(t, initial.Values.HeaderKeepalive)
	require.NoError(t, NewSettingService(repo, cfg).LoadGatewayTuning(ctx))
	require.False(t, cfg.Tuning().IncrementalEnabled)
	require.False(t, cfg.Tuning().CacheAuto)
	g.OpenAIHTTPContinuationTargets = nil
	require.False(t, cfg.Tuning().HeaderKeepalive)
	require.False(t, cfg.Tuning().DirectH2Fallback)
	require.Equal(t, 4, cfg.Tuning().Policies["relay.example.com"].Shards)
	require.Equal(t, []string{"relay.example.com"}, cfg.Tuning().CacheHosts)
	for _, invalid := range []string{"*", "https://abc.com", "user:pass@abc.com", "example.com/path", ""} {
		next.CacheHosts = []string{invalid}
		require.Error(t, next.Validate())
	}
	next = cfg.GatewayDefaults()
	next.IncrementalEnabled = true
	require.Error(t, next.Validate())
	next.IncrementalTargets = []string{"RELAY.example.com:8443/model-X"}
	require.NoError(t, next.Validate())
	require.Equal(t, "relay.example.com:8443/model-X", next.IncrementalTargets[0])
	next.KeyLimit = 0
	require.Error(t, next.Validate())
}

func TestGatewayTuningScheduling(t *testing.T) {
	cfg := &config.Config{}
	policy := cfg.GatewayDefaults()
	policy.SampleSeconds = 60
	policy.SlowCount = 3
	cfg.PublishTuning(policy)
	stats := &openAIAccountRuntimeStats{cfg: cfg}
	threshold := openAIStickyEscapeConfig{enabled: true, count: 3, ttftMs: 1000}
	slow := 2000
	for i := 1; i <= 3; i++ {
		stats.report(1, true, &slow)
		_, sample := stats.snapshot(1)
		require.Equal(t, i == 3, sample.slow(threshold))
	}
	stats.loadOrCreate(1).lastOverloadAt.Store(time.Now().UnixNano())
	require.True(t, stats.recentlyOverloaded(1))
	policy.Overload = false
	cfg.PublishTuning(policy)
	require.False(t, stats.recentlyOverloaded(1))
}
