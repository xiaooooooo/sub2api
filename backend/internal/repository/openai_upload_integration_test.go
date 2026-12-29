package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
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

func testOpenAIUpload(t *testing.T, handler http.HandlerFunc) (*upstreamClientEntry, func(string) *http.Response) {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	require.NoError(t, err)
	cfg := &config.Config{}
	cfg.Gateway.ConnectionPoolIsolation = config.ConnectionPoolIsolationAccountProxy
	cfg.Gateway.OpenAITransportHosts = []string{target.Hostname() + "=http2/2"}
	cfg.Gateway.UpstreamGzipRequestHosts = []string{target.Hostname()}
	svc, ok := NewHTTPUpstream(cfg).(*httpUpstreamService)
	require.True(t, ok)
	entry, err := svc.getClientEntryForURL("", 1, 5, service.HTTPUpstreamProfileOpenAI, false, false, target)
	require.NoError(t, err)
	pool, ok := entry.client.Transport.(*openAITransportPool)
	require.True(t, ok)
	t.Cleanup(pool.CloseIdleConnections)
	require.NotNil(t, pool.upload)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	trustServer := func(tr *http.Transport) {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		tr.TLSClientConfig.RootCAs = roots
	}
	for _, shard := range pool.shards {
		trustServer(shard.transport)
	}
	trustServer(pool.upload.http1)

	now := time.Now()
	pool.upload.observeH2("a", 16*time.Second, now.Add(-time.Minute))
	pool.upload.observeH2("b", 16*time.Second, now)
	ctx := service.WithHTTPUpstreamProfile(t.Context(), service.HTTPUpstreamProfileOpenAI)
	return entry, func(body string) *http.Response {
		t.Helper()
		requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := svc.Do(req, "", 1, 5)
		require.NoError(t, err)
		return resp
	}
}

func TestOpenAIUploadGzipDuringStream(t *testing.T) {
	const small = `{"input":"hi"}`
	large := `{"prompt_cache_key":"stable-key","stream":true,"input":"` + strings.Repeat("x", 6_000_000) + `"}`
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	defer release()
	var requests atomic.Int32
	entry, send := testOpenAIUpload(t, func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if n == 1 {
			_, _ = io.Copy(io.Discard, r.Body)
			return
		}
		if r.Header.Get("Content-Encoding") != "gzip" || r.ContentLength >= 6_000_000 {
			t.Errorf("expected compressed upload, got encoding %q and length %d", r.Header.Get("Content-Encoding"), r.ContentLength)
			return
		}
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Errorf("open gzip: %v", err)
			return
		}
		decoded, err := io.ReadAll(gz)
		if closeErr := gz.Close(); closeErr != nil {
			t.Errorf("close gzip: %v", closeErr)
		}
		if err != nil || !bytes.Equal(decoded, []byte(large)) {
			t.Errorf("upload changed, including possible prompt_cache_key loss: %d bytes, err=%v", len(decoded), err)
			return
		}
		if n == 2 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: first\n\n")
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("flush: %v", err)
				return
			}
			<-finish
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}
	})
	resp := send(small)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, 2, resp.ProtoMajor)

	stream := send(large)
	require.Equal(t, 1, stream.ProtoMajor)
	first := make([]byte, len("data: first\n\n"))
	_, err := io.ReadFull(stream.Body, first)
	require.NoError(t, err)
	require.Equal(t, "data: first\n\n", string(first))
	// The H1 trial still owns its stream. An independent upload must not queue behind it.
	concurrent := send(large)
	require.NoError(t, concurrent.Body.Close())
	require.Equal(t, 2, concurrent.ProtoMajor)
	require.Equal(t, int64(1), atomic.LoadInt64(&entry.inFlight))
	release()
	tail, err := io.ReadAll(stream.Body)
	require.NoError(t, stream.Body.Close())
	require.NoError(t, err)
	require.Equal(t, "data: [DONE]\n\n", string(tail))
	require.Equal(t, int32(3), requests.Load())
	require.Zero(t, atomic.LoadInt64(&entry.inFlight))
}

func TestOpenAIUploadTerminalEventBeforeEOF(t *testing.T) {
	const terminal = "data: [DONE]\n\n"
	finish := make(chan struct{})
	defer close(finish)
	_, send := testOpenAIUpload(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, terminal)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
			return
		}
		<-finish
	})
	large := `{"input":"` + strings.Repeat("x", largeUploadBytes) + `"}`
	for range 2 {
		resp := send(large)
		got := make([]byte, len(terminal))
		_, err := io.ReadFull(resp.Body, got)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		require.Equal(t, terminal, string(got))
		require.Equal(t, 1, resp.ProtoMajor)
	}
}

func TestOpenAIUploadFailedTrialDoesNotReplay(t *testing.T) {
	var requests atomic.Int32
	entry, send := testOpenAIUpload(t, func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
		}
	})
	large := `{"input":"` + strings.Repeat("x", 6_000_000) + `"}`
	failed := send(large)
	require.NoError(t, failed.Body.Close())
	require.Equal(t, 1, failed.ProtoMajor)
	require.Equal(t, http.StatusBadGateway, failed.StatusCode)
	require.Equal(t, int32(1), requests.Load())
	next := send(large)
	require.NoError(t, next.Body.Close())
	require.Equal(t, 2, next.ProtoMajor)
	require.Equal(t, http.StatusOK, next.StatusCode)
	require.Equal(t, int32(2), requests.Load())
	require.Zero(t, atomic.LoadInt64(&entry.inFlight))
}
