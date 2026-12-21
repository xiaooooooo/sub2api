package repository

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func testOpenAITransport(t *testing.T, srv *httptest.Server, mode string) (*openAITransportPool, *upstreamClientEntry, func() *http.Response) {
	t.Helper()
	target, err := url.Parse(srv.URL)
	require.NoError(t, err)
	cfg := &config.Config{}
	cfg.Gateway.ConnectionPoolIsolation = config.ConnectionPoolIsolationAccountProxy
	cfg.Gateway.OpenAIHTTP2.Enabled = mode == "http1" // Host overrides both global modes.
	cfg.Gateway.OpenAITransportHosts = []string{target.Hostname() + "=" + mode}
	svc, ok := NewHTTPUpstream(cfg).(*httpUpstreamService)
	require.True(t, ok)
	entry, err := svc.getClientEntryForURL("", 1, 5, service.HTTPUpstreamProfileOpenAI, false, false, target)
	require.NoError(t, err)
	pool, ok := entry.client.Transport.(*openAITransportPool)
	require.True(t, ok)
	t.Cleanup(pool.CloseIdleConnections)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	for _, shard := range pool.shards {
		tr := shard.transport
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		tr.TLSClientConfig.RootCAs = roots
	}
	return pool, entry, func() *http.Response {
		t.Helper()
		ctx := service.WithHTTPUpstreamProfile(t.Context(), service.HTTPUpstreamProfileOpenAI)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader("input"))
		require.NoError(t, err)
		resp, err := svc.Do(req, "", 1, 5)
		require.NoError(t, err)
		return resp
	}
}

func TestOpenAITransportReuse(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, r.RemoteAddr)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	for _, tc := range []struct {
		mode          string
		major, shards int
	}{
		{"http1", 1, 1}, {"http2/2", 2, 2}, {"http2/4", 2, 4},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			pool, entry, send := testOpenAITransport(t, srv, tc.mode)
			require.Len(t, pool.shards, tc.shards)
			var total, idle, idleHost int
			for _, shard := range pool.shards {
				total += shard.transport.MaxConnsPerHost
				idle += shard.transport.MaxIdleConns
				idleHost += shard.transport.MaxIdleConnsPerHost
			}
			require.Equal(t, 5, total)
			require.Equal(t, 5, idle)
			require.Equal(t, 5, idleHost)
			var addresses []string
			for i := range 2 * tc.shards {
				resp := send()
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, resp.Body.Close())
				require.NoError(t, err)
				require.Equal(t, tc.major, resp.ProtoMajor)
				if i < tc.shards {
					require.NotContains(t, addresses, string(body))
					addresses = append(addresses, string(body))
				} else {
					require.Equal(t, addresses[i-tc.shards], string(body))
				}
			}
			require.Zero(t, atomic.LoadInt64(&entry.inFlight))
		})
	}
}

func TestOpenAITransportHostAndProxy(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.OpenAITransportHosts = []string{"relay.test=http2/4"}
	cfg.Gateway.OpenAIHTTP2.AllowProxyFallbackToHTTP1 = true
	cfg.Gateway.OpenAIHTTP2.FallbackErrorThreshold = 1
	cfg.Gateway.ConnectionPoolIsolation = config.ConnectionPoolIsolationAccountProxy
	svc, ok := NewHTTPUpstream(cfg).(*httpUpstreamService)
	require.True(t, ok)
	proxy := "http://proxy.local:8080"
	get := func(host string, profile service.HTTPUpstreamProfile) *upstreamClientEntry {
		target := &url.URL{Scheme: "https", Host: host}
		entry, err := svc.getClientEntryForURL(proxy, 1, 2, profile, false, false, target)
		require.NoError(t, err)
		return entry
	}
	const profile = service.HTTPUpstreamProfileOpenAI
	require.IsType(t, &http.Transport{}, get("sub.relay.test", profile).client.Transport)
	require.IsType(t, &http.Transport{}, get("relay.test", service.HTTPUpstreamProfileDefault).client.Transport)
	entry := get("RELAY.test", profile)
	require.Equal(t, upstreamProtocolModeOpenAIH2, entry.protocolMode)
	pool, ok := entry.client.Transport.(*openAITransportPool)
	require.True(t, ok)
	require.Len(t, pool.shards, 2)
	require.NotSame(t, entry, get("relay.test:8443", profile))
	svc.recordOpenAIHTTP2Failure(profile, entry.protocolMode, entry.proxyKey, errors.New("http2: protocol error"))
	fallback := get("relay.test", profile)
	require.Equal(t, upstreamProtocolModeOpenAIH1Fallback, fallback.protocolMode)
	fallbackPool, ok := fallback.client.Transport.(*openAITransportPool)
	require.True(t, ok)
	require.Len(t, fallbackPool.shards, 1)
}

func TestDirectHTTP2Fallback(t *testing.T) {
	cfg := &config.Config{GatewayPauses: &config.GatewayPauses{}}
	cfg.Gateway.OpenAIHTTP2.Enabled = true
	cfg.Gateway.OpenAITransportHosts = []string{"relay.test=http2/2", "legacy.test=http1"}
	svc, ok := NewHTTPUpstream(cfg).(*httpUpstreamService)
	require.True(t, ok)
	const profile = service.HTTPUpstreamProfileOpenAI
	get := func(host string, p service.HTTPUpstreamProfile) *upstreamClientEntry {
		entry, err := svc.getClientEntryForURL("", 1, 4, p, false, false, &url.URL{Scheme: "https", Host: host})
		require.NoError(t, err)
		return entry
	}
	for _, host := range []string{"relay.test", "default.test"} {
		t.Run(host, func(t *testing.T) {
			req, err := http.NewRequestWithContext(service.WithHTTPUpstreamProfile(t.Context(), profile), http.MethodPost, "https://"+host+"/v1/responses", nil)
			require.NoError(t, err)
			entry := get(host, profile)
			require.NotSame(t, entry, get(host, service.HTTPUpstreamProfileOpenAIProbe))
			calls := 0
			entry.client.Transport = gzipRoundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				switch calls {
				case 1:
					return nil, errors.New("http2: timeout awaiting response headers")
				case 2, 4:
					return nil, errors.New("http2: protocol error")
				case 3:
					return &http.Response{StatusCode: 200, ProtoMajor: 2, Body: io.NopCloser(strings.NewReader("ok"))}, nil
				default:
					reader, writer := io.Pipe()
					require.NoError(t, writer.CloseWithError(errors.New("http2: stream error")))
					return &http.Response{StatusCode: 200, ProtoMajor: 2, Body: reader}, nil
				}
			})
			for i := 1; i <= 5; i++ {
				require.Equal(t, upstreamProtocolModeOpenAIH2, get(host, profile).protocolMode)
				resp, err := svc.Do(req, "", 1, 4)
				if i == 3 || i == 5 {
					require.NoError(t, err)
					_, err = io.ReadAll(resp.Body)
					require.NoError(t, resp.Body.Close())
				}
				if i == 3 {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				require.Equal(t, i, calls)
			}
			require.Equal(t, upstreamProtocolModeOpenAIH1Fallback, get(host+":443", profile).protocolMode)
			require.True(t, cfg.GatewayPauses.Active(config.PauseTarget{Feature: "http2", Host: "https://" + host}))
			require.Equal(t, upstreamProtocolModeOpenAIH2, get(host+":8443", profile).protocolMode)
			require.Equal(t, upstreamProtocolModeOpenAIH2, get("other.test", profile).protocolMode)
			require.Equal(t, upstreamProtocolModeOpenAIH1, get("legacy.test", profile).protocolMode)
			require.Equal(t, upstreamProtocolModeOpenAIH2, get(host, service.HTTPUpstreamProfileOpenAIProbe).protocolMode)
			tuning := cfg.GatewayDefaults()
			tuning.DirectH2Fallback = false
			cfg.PublishTuning(tuning)
			require.Equal(t, upstreamProtocolModeOpenAIH2, get(host, profile).protocolMode)
			tuning.DirectH2Fallback = true
			cfg.PublishTuning(tuning)
			state := svc.getOrCreateOpenAIHTTP2FallbackState("direct:" + host)
			state.fallbackUntil = time.Now().Add(-time.Second)
			require.Equal(t, upstreamProtocolModeOpenAIH2, get(host, profile).protocolMode)
		})
	}
}

func TestOpenAITransportInterleavedWrites(t *testing.T) {
	pool, err := newOpenAITransportPool(http2KeepAliveTestPoolSettings(), nil, upstreamProtocolModeOpenAIH2, 1, "https://relay.test")
	require.NoError(t, err)
	defer pool.CloseIdleConnections()
	old := pool.shards[0].transport
	now := time.Now()
	pool.observe(0, old, "a", slowOpenAIWrite, now)
	pool.observe(0, old, "b", slowOpenAIWrite, now.Add(time.Second))
	require.Same(t, old, pool.shards[0].transport)
	pool.observe(0, old, "a", slowOpenAIWrite, now.Add(2*time.Second))
	require.NotSame(t, old, pool.shards[0].transport)
}

func TestOpenAITransportConcurrentCooldown(t *testing.T) {
	pool, err := newOpenAITransportPool(http2KeepAliveTestPoolSettings(), nil, upstreamProtocolModeOpenAIH2, 2, "https://relay.test")
	require.NoError(t, err)
	defer pool.CloseIdleConnections()
	now := time.Now()
	var builds atomic.Int32
	build := pool.build
	pool.build = func(index int) (*http.Transport, error) {
		builds.Add(1)
		return build(index)
	}
	var wg sync.WaitGroup
	for i := range pool.shards {
		old := pool.shards[i].transport
		at := now.Add(time.Duration(i) * time.Second)
		for range 32 {
			wg.Go(func() {
				pool.observe(i, old, "conn", slowOpenAIWrite, at)
				_, tr := pool.pick(now)
				if tr == nil {
					t.Error("no transport during replacement")
				}
			})
		}
	}
	wg.Wait()
	require.Equal(t, int32(2), builds.Load())
	index, tr := pool.pick(now.Add(2 * time.Second))
	require.Equal(t, 0, index)
	require.Same(t, pool.shards[0].transport, tr)
}

func TestOpenAITransportSlowWriteDuringStream(t *testing.T) {
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	var requests atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush first SSE event: %v", err)
			return
		}
		<-finish
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	defer release()
	pool, entry, send := testOpenAITransport(t, srv, "http2/2")
	resp := send()
	closeBody := sync.OnceFunc(func() { require.NoError(t, resp.Body.Close()) })
	defer closeBody()
	first := make([]byte, len("data: first\n\n"))
	_, err := io.ReadFull(resp.Body, first)
	require.NoError(t, err)
	require.Equal(t, "data: first\n\n", string(first))
	require.Equal(t, int64(1), atomic.LoadInt64(&entry.inFlight))
	now := time.Now()
	old := pool.shards[0].transport
	observe := func(id string, elapsed time.Duration) { pool.observe(0, old, id, elapsed, now) }
	observe("a", slowOpenAIWrite)
	observe("b", slowOpenAIWrite)
	observe("b", time.Millisecond)
	observe("b", slowOpenAIWrite)
	now = now.Add(slowOpenAIWindow + time.Second)
	observe("b", slowOpenAIWrite)
	require.Same(t, old, pool.shards[0].transport)
	observe("b", slowOpenAIWrite)
	replacement := pool.shards[0].transport
	require.NotSame(t, old, replacement)
	for range 2 {
		index, _ := pool.pick(now)
		require.Equal(t, 1, index)
	}
	now = now.Add(openAIShardCooldown)
	observe("b", slowOpenAIWrite)
	observe("b", slowOpenAIWrite)
	index, tr := pool.pick(now)
	require.Equal(t, 0, index)
	require.Same(t, replacement, tr)
	release()
	tail, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "data: [DONE]\n\n", string(tail))
	closeBody()
	require.Zero(t, atomic.LoadInt64(&entry.inFlight))
	require.Equal(t, int32(1), requests.Load())
}
