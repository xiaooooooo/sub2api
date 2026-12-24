package repository

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/stretchr/testify/require"
)

func BenchmarkClientCacheChurn(b *testing.B) {
	cfg := &config.Config{}
	cfg.Gateway.MaxUpstreamClients = 1000
	cfg.Gateway.ConnectionPoolIsolation = config.ConnectionPoolIsolationAccount
	svc, ok := NewHTTPUpstream(cfg).(*httpUpstreamService)
	require.True(b, ok)
	for id := int64(1); id <= 1000; id++ {
		if _, err := svc.getOrCreateClient("", id, 2); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := svc.getOrCreateClient("", 1001+int64(i), 2); err != nil {
			b.Fatal(err)
		}
	}
}

func TestClientCacheChurnKeepsActiveAndRecentlyUsed(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.MaxUpstreamClients = 3
	cfg.Gateway.ConnectionPoolIsolation = config.ConnectionPoolIsolationAccount
	svc, ok := NewHTTPUpstream(cfg).(*httpUpstreamService)
	require.True(t, ok)
	active, err := svc.acquireClient("", 1, 2)
	require.NoError(t, err)
	hot := mustGetOrCreateClient(t, svc, "", 2, 2)
	cold := mustGetOrCreateClient(t, svc, "", 3, 2)
	atomic.StoreInt64(&hot.lastUsed, time.Now().Add(time.Second).UnixNano())
	for i := int64(4); i < 100; i++ {
		mustGetOrCreateClient(t, svc, "", i, 2)
		require.Len(t, svc.eviction, 3)
		for index, e := range svc.eviction {
			require.Equal(t, index, e.heapIndex)
			require.Same(t, e, svc.clients[e.cacheKey])
		}
	}
	require.True(t, hasEntry(svc, active))
	require.True(t, hasEntry(svc, hot))
	require.False(t, hasEntry(svc, cold))
}

func TestClosedIdleNeverReplaysConsumedPOST(t *testing.T) {
	for _, detached := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		if detached {
			ctx = pkghttputil.DetachUpstreamContext(ctx)
		}
		calls := 0
		idle := errors.New("http: server closed idle connection")
		client := &http.Client{Transport: gzipRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.NoError(t, req.Body.Close())
			require.Equal(t, "prompt", string(body))
			if detached {
				cancel()
			}
			return nil, idle
		})}
		req := newGzipJSONRequest(t, "api.test", "prompt").WithContext(ctx)
		_, err := doUpstreamRequest(client, req)
		cancel()
		require.ErrorIs(t, err, idle)
		require.Equal(t, 1, calls)
	}
}

func TestClosedIdleSkipsRedirectAndCancellation(t *testing.T) {
	for _, cancelRequest := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		client := &http.Client{Transport: gzipRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			_ = req.Body.Close()
			if cancelRequest {
				cancel()
			} else if calls == 1 {
				return &http.Response{StatusCode: 307, Header: http.Header{"Location": {req.URL.String()}}, Body: http.NoBody}, nil
			}
			return nil, errors.New("http: server closed idle connection")
		})}
		req := newGzipJSONRequest(t, "api.test", "prompt").WithContext(ctx)
		_, err := doUpstreamRequest(client, req)
		cancel()
		require.Error(t, err)
		if cancelRequest {
			require.Equal(t, 1, calls)
		} else {
			require.Equal(t, 2, calls)
		}
	}
}

func TestGzipOneProbePerAccountAndOrigin(t *testing.T) {
	svc := newGzipTestService()
	svc.cfg.Gateway.UpstreamGzipAuto = true
	body := `{"input":"` + strings.Repeat("a", 5000) + `"}`
	var encodings []string
	var client *http.Client
	client = svc.httpClientWithGzip(&http.Client{Transport: gzipRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		encodings = append(encodings, req.Header.Get("Content-Encoding"))
		_ = req.Body.Close()
		if len(encodings) == 1 {
			concurrent, err := client.Do(newGzipJSONRequest(t, "api.test", body))
			require.NoError(t, err)
			_ = concurrent.Body.Close()
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})}, 1)
	for range 2 {
		resp, err := client.Do(newGzipJSONRequest(t, "api.test", body))
		require.NoError(t, err)
		_ = resp.Body.Close()
	}
	require.Equal(t, []string{"gzip", "", "gzip"}, encodings)
	target := gzipTarget(newGzipJSONRequest(t, "api.test", body), 1)
	require.True(t, svc.cfg.GatewayPauses.GzipAccepted(target))
	svc.cfg.GatewayPauses.Record(target, time.Now().Add(time.Hour))
	svc.cfg.GatewayPauses.Observe(target, "not_rejected")
	require.True(t, svc.cfg.GatewayPauses.Active(target))
}

func TestClientCacheEqualTimestampsEvictOldestIdle(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.MaxUpstreamClients = 3
	svc, ok := NewHTTPUpstream(cfg).(*httpUpstreamService)
	require.True(t, ok)
	var retired []*http.Client
	stamp := time.Now().Add(-time.Minute).UnixNano()
	svc.mu.Lock()
	defer svc.unlockAndCloseRetired(&retired)
	svc.insertClientLocked("active", &upstreamClientEntry{lastUsed: stamp - 1, inFlight: 1}, stamp-1, &retired)
	svc.insertClientLocked("hot", &upstreamClientEntry{lastUsed: stamp + 1}, stamp+1, &retired)
	svc.insertClientLocked("cold", &upstreamClientEntry{lastUsed: stamp}, stamp, &retired)
	svc.insertClientLocked("new", &upstreamClientEntry{lastUsed: stamp}, stamp, &retired)
	require.Contains(t, svc.clients, "active")
	require.Contains(t, svc.clients, "hot")
	require.Contains(t, svc.clients, "new")
	require.NotContains(t, svc.clients, "cold")
}
