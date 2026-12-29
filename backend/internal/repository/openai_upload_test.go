package repository

import (
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpenAIUploadWindow(t *testing.T) {
	var p openAIUploadPolicy
	now := time.Now()
	const slow = 15 * time.Second
	require.False(t, p.observeH2("a", slow, now))
	require.False(t, p.observeH2("a", slow, now.Add(time.Second)))
	require.False(t, p.observeH2("b", slow, now.Add(6*time.Minute)))
	require.False(t, p.observeH2("a", slow-time.Millisecond, now.Add(7*time.Minute)))
	require.False(t, p.observeH2("c", slow, now.Add(8*time.Minute)))
	require.False(t, p.observeH2("b", slow, now.Add(7*time.Minute)))
	require.False(t, p.acquire(now.Add(8*time.Minute)))
	trigger := now.Add(13 * time.Minute)
	require.True(t, p.observeH2("d", slow, trigger))
	var won atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if p.acquire(trigger) {
				won.Add(1)
			}
		})
	}
	wg.Wait()
	require.Equal(t, int32(1), won.Load())
	require.Equal(t, "fast", p.release(true, trigger.Add(time.Second)))
	require.True(t, p.acquire(trigger.Add(time.Minute)))
	require.Equal(t, "fast", p.release(true, trigger.Add(2*time.Minute)))
	require.False(t, p.acquire(trigger.Add(5*time.Minute)))
}

func TestOpenAIUploadCooldown(t *testing.T) {
	var p openAIUploadPolicy
	now := time.Now()
	p.observeH2("a", time.Minute, now.Add(-time.Minute))
	require.True(t, p.observeH2("b", time.Minute, now))
	require.True(t, p.acquire(now))
	attempt := openAIUploadAttempt{pool: &openAITransportPool{upload: &p}, useHTTP1: true}
	attempt.complete(nil, http.ErrHandlerTimeout, 1)
	require.False(t, p.acquire(now.Add(time.Minute)))
	require.False(t, p.observeH2("a", time.Minute, now.Add(9*time.Minute)))
	require.False(t, p.observeH2("b", time.Minute, now.Add(11*time.Minute)))
	require.True(t, p.observeH2("a", time.Minute, now.Add(12*time.Minute)))
	require.False(t, p.observeH2("b", time.Second, now.Add(13*time.Minute)))
	require.False(t, p.acquire(now.Add(14*time.Minute)))
}

func TestOpenAIUploadScope(t *testing.T) {
	target := &url.URL{Scheme: "https", Host: "relay.test", Path: "/v1/responses"}
	req := &http.Request{Method: http.MethodPost, URL: target, ContentLength: largeUploadBytes}
	require.True(t, eligibleOpenAIUpload(req))
	req.ContentLength--
	require.False(t, eligibleOpenAIUpload(req))
	req.ContentLength++
	target.Path = "/v1/responses/compact"
	require.False(t, eligibleOpenAIUpload(req))
	cfg := &config.Config{}
	cfg.Gateway.OpenAITransportHosts = []string{"relay.test=http2/2"}
	svc, ok := NewHTTPUpstream(cfg).(*httpUpstreamService)
	require.True(t, ok)
	get := func(account int64, proxy string) *openAIUploadPolicy {
		entry, err := svc.getClientEntryForURL(proxy, account, 4, service.HTTPUpstreamProfileOpenAI, false, false, target)
		require.NoError(t, err)
		pool, ok := entry.client.Transport.(*openAITransportPool)
		require.True(t, ok)
		return pool.upload
	}
	first := get(1, "")
	require.NotNil(t, first)
	require.Same(t, first, get(1, ""))
	require.NotSame(t, first, get(2, ""))
	require.Nil(t, get(1, "https://proxy.test"))
	cfg.Gateway.ConnectionPoolIsolation = config.ConnectionPoolIsolationProxy
	require.Nil(t, get(3, ""))
	cfg.Gateway.ConnectionPoolIsolation = config.ConnectionPoolIsolationAccount
	cfg.Gateway.OpenAIHTTP2.DisableSlowUploadFallback = true
	require.Nil(t, get(4, ""))
}
