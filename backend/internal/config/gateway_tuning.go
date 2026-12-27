package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
)

// GatewayTuning is immutable once published. Disabled features retain their lists and limits.
type GatewayTuning struct {
	HeaderKeepalive    bool              `json:"header_keepalive"`
	Heartbeat          int               `json:"heartbeat"`
	StreamTimeout      int               `json:"stream_timeout"`
	KeyEnabled         bool              `json:"key_enabled"`
	KeyLimit           int               `json:"key_limit"`
	KeyWaiting         int               `json:"key_waiting"`
	KeyWaitSeconds     int               `json:"key_wait_seconds"`
	KeyHeartbeat       bool              `json:"key_heartbeat"`
	MaxSwitches        int               `json:"max_switches"`
	CacheEnabled       bool              `json:"cache_enabled"`
	CacheAuto          bool              `json:"cache_auto"`
	CacheHosts         []string          `json:"cache_hosts"`
	IncrementalEnabled bool              `json:"incremental_enabled"`
	IncrementalTargets []string          `json:"incremental_targets"`
	GzipMode           string            `json:"gzip_mode"`
	GzipHosts          []string          `json:"gzip_hosts"`
	TransportHosts     []string          `json:"transport_hosts"`
	KeepAlive          bool              `json:"keep_alive"`
	IdleSeconds        int               `json:"idle_seconds"`
	MaxIdle            int               `json:"max_idle"`
	IdlePerHost        int               `json:"idle_per_host"`
	ConnectionsPerHost int               `json:"connections_per_host"`
	DirectH2Fallback   bool              `json:"h2_fallback"`
	ForceHTTP          bool              `json:"force_http"`
	WSRouter           bool              `json:"ws_router"`
	WSKeyLimit         int               `json:"ws_key_limit"`
	Sticky             bool              `json:"sticky"`
	StickySeconds      int               `json:"sticky_seconds"`
	Escape             bool              `json:"escape"`
	SlowMs             int               `json:"slow_ms"`
	SlowCount          int               `json:"slow_count"`
	ErrorPercent       float64           `json:"error_percent"`
	SampleSeconds      int               `json:"sample_seconds"`
	Overload           bool              `json:"overload"`
	OverloadSeconds    int               `json:"overload_seconds"`
	PromptCache        PromptCacheConfig `json:"prompt_cache"`

	Policies map[string]OpenAITransportPolicy `json:"-"`
}

func (c *Config) GatewayDefaults() GatewayTuning {
	g := &c.Gateway
	limit := g.OpenAIHTTPKeyConcurrency
	switches := g.MaxAccountSwitches
	if switches == 0 {
		switches = 3
	}
	if limit == 0 {
		limit = 16
	}
	gzip := "off"
	if g.UpstreamGzipAuto {
		gzip = "auto"
	} else if len(g.UpstreamGzipRequestHosts) > 0 {
		gzip = "list"
	}
	sched := g.OpenAIScheduler
	ws := g.OpenAIWS
	return GatewayTuning{
		HeaderKeepalive:    g.OpenAIHeaderKeepalive && g.StreamKeepaliveInterval > 0,
		Heartbeat:          g.StreamKeepaliveInterval,
		StreamTimeout:      g.StreamDataIntervalTimeout,
		KeyEnabled:         g.OpenAIHTTPKeyConcurrency > 0,
		KeyLimit:           limit,
		KeyWaiting:         20,
		KeyWaitSeconds:     30,
		MaxSwitches:        switches,
		CacheEnabled:       len(g.OpenAIRelaySessionHosts) > 0,
		CacheAuto:          true,
		CacheHosts:         append([]string{}, g.OpenAIRelaySessionHosts...),
		IncrementalEnabled: false,
		IncrementalTargets: append([]string{}, g.OpenAIHTTPContinuationTargets...),
		GzipMode:           gzip,
		GzipHosts:          append([]string{}, g.UpstreamGzipRequestHosts...),
		TransportHosts:     append([]string{}, g.OpenAITransportHosts...),
		KeepAlive:          true,
		IdleSeconds:        g.IdleConnTimeoutSeconds,
		MaxIdle:            g.MaxIdleConns,
		IdlePerHost:        g.MaxIdleConnsPerHost,
		ConnectionsPerHost: g.MaxConnsPerHost,
		DirectH2Fallback:   true,
		ForceHTTP:          ws.ForceHTTP,
		WSRouter:           ws.ModeRouterV2Enabled,
		WSKeyLimit:         ws.MaxIngressConnectionsPerAPIKey,
		Sticky:             true,
		StickySeconds:      ws.StickySessionTTLSeconds,
		Escape:             sched.StickyEscapeEnabled,
		SlowMs:             sched.StickyEscapeTTFTMs,
		SlowCount:          2,
		ErrorPercent:       sched.StickyEscapeErrorRate * 100,
		SampleSeconds:      300,
		Overload:           true,
		OverloadSeconds:    15,
		PromptCache:        promptCacheGatewayDefaults(c.PromptCache),
	}
}

func promptCacheGatewayDefaults(cfg PromptCacheConfig) PromptCacheConfig {
	if cfg.StickyTTL <= 0 || cfg.StickyTTL > 86400 {
		cfg.StickyTTL = 600
	}
	if cfg.MinTokens <= 0 || cfg.MinTokens > 1000000 {
		cfg.MinTokens = 1024
	}
	if cfg.AnthropicTTL != "1h" {
		cfg.AnthropicTTL = "5m"
	}
	if cfg.CircuitFailures <= 0 || cfg.CircuitFailures > 100 {
		cfg.CircuitFailures = 3
	}
	if cfg.ColdWaitMaxMS <= 0 {
		cfg.ColdWait = false
		cfg.ColdWaitMaxMS = 300
	}
	cfg.ColdWaitMaxMS = min(cfg.ColdWaitMaxMS, 500)
	return cfg
}

func (c *Config) HasPublishedTuning() bool {
	return c.gatewayLive != nil && c.gatewayLive.Load() != nil
}

func (c *Config) Tuning() *GatewayTuning {
	if c.gatewayLive != nil {
		if live := c.gatewayLive.Load(); live != nil {
			return live
		}
	}
	defaults := c.GatewayDefaults()
	return &defaults
}

// Called at service startup before serving traffic, then only by the settings writer.
func (c *Config) PublishTuning(t GatewayTuning) {
	if c.gatewayLive == nil {
		c.gatewayLive = &atomic.Pointer[GatewayTuning]{}
	}
	c.gatewayLive.Store(&t)
}

func (t *GatewayTuning) Validate() error {
	if err := validatePromptCacheConfig(t.PromptCache); err != nil {
		return err
	}
	for _, v := range []struct {
		name            string
		value, min, max float64
	}{
		{"heartbeat", float64(t.Heartbeat), 0, 30},
		{"stream_timeout", float64(t.StreamTimeout), 0, 300},
		{"key_limit", float64(t.KeyLimit), 1, 10000},
		{"key_waiting", float64(t.KeyWaiting), 0, 10000},
		{"key_wait_seconds", float64(t.KeyWaitSeconds), 1, 300},
		{"max_switches", float64(t.MaxSwitches), 1, 100},
		{"idle_seconds", float64(t.IdleSeconds), 1, 3600},
		{"max_idle", float64(t.MaxIdle), 1, 100000},
		{"idle_per_host", float64(t.IdlePerHost), 1, 100000},
		{"connections_per_host", float64(t.ConnectionsPerHost), 0, 100000},
		{"ws_key_limit", float64(t.WSKeyLimit), 0, 100000},
		{"sticky_seconds", float64(t.StickySeconds), 1, 604800},
		{"slow_ms", float64(t.SlowMs), 1, 600000},
		{"slow_count", float64(t.SlowCount), 1, 5},
		{"error_percent", float64(t.ErrorPercent), 0, 100},
		{"sample_seconds", float64(t.SampleSeconds), 1, 86400},
		{"overload_seconds", float64(t.OverloadSeconds), 1, 3600},
	} {
		if v.value < v.min || v.value > v.max {
			return fmt.Errorf("%s: %g–%g", v.name, v.min, v.max)
		}
	}
	if (t.Heartbeat > 0 && t.Heartbeat < 5) || (t.Heartbeat == 0 && (t.HeaderKeepalive || t.KeyHeartbeat)) {
		return fmt.Errorf("heartbeat: 5–30 s")
	}
	if t.StreamTimeout > 0 && t.StreamTimeout < 30 {
		return fmt.Errorf("stream_timeout: 0 / 30–300 s")
	}
	if t.GzipMode != "auto" && t.GzipMode != "off" && t.GzipMode != "list" {
		return fmt.Errorf("gzip_mode: auto / list / off")
	}
	if t.CacheEnabled && !t.CacheAuto && len(t.CacheHosts) == 0 || t.IncrementalEnabled && len(t.IncrementalTargets) == 0 || t.GzipMode == "list" && len(t.GzipHosts) == 0 {
		return fmt.Errorf("启用名单模式时请至少添加一条规则")
	}
	for name, list := range map[string][]string{"cache_hosts": t.CacheHosts, "gzip_hosts": t.GzipHosts, "incremental_targets": t.IncrementalTargets, "transport_hosts": t.TransportHosts} {
		if len(list) > 500 {
			return fmt.Errorf("%s: max 500", name)
		}
		seen := map[string]bool{}
		for i, raw := range list {
			rule := strings.TrimSpace(raw)
			if len(rule) > 512 || strings.ContainsAny(rule, "?#@\\") || strings.IndexFunc(rule, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
				return fmt.Errorf("%s #%d: invalid rule", name, i+1)
			}
			host := strings.ToLower(rule)
			switch name {
			case "incremental_targets":
				origin, model, _ := strings.Cut(rule, "/")
				if model == "" || strings.Contains(model, "*") {
					return fmt.Errorf("%s #%d: host/model", name, i+1)
				}
				host = strings.ToLower(origin)
				rule = host + "/" + model
				if h, port, err := net.SplitHostPort(host); err == nil {
					n, err := strconv.Atoi(port)
					if err != nil || n < 1 || n > 65535 {
						return fmt.Errorf("%s #%d: invalid port", name, i+1)
					}
					host = h
				}
			case "transport_hosts":
				rule = host
				host, _, _ = strings.Cut(rule, "=")
			case "gzip_hosts":
				rule = host
				host = strings.TrimPrefix(host, "*.")
			default:
				rule = host
			}
			if !validOpenAITransportHost(host) || seen[rule] {
				return fmt.Errorf("%s #%d: invalid or duplicate host", name, i+1)
			}
			seen[rule] = true
			list[i] = rule
		}
	}
	var err error
	t.Policies, err = (&GatewayConfig{OpenAITransportHosts: t.TransportHosts}).OpenAITransportPolicies()
	return err
}
