package repository

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

const (
	largeUploadBytes    = 6_000_000 // Original JSON length, before gzip.
	slowUploadThreshold = 15 * time.Second
	slowUploadWindow    = 5 * time.Minute
	uploadTrialWindow   = 5 * time.Minute
	uploadRetryDelay    = 10 * time.Minute
)

// One policy per direct, account-isolated HTTPS origin. Only the next large
// request can take the trial slot. Other streams never queue behind HTTP/1.
type openAIUploadPolicy struct {
	http1         *http.Transport
	mu            sync.Mutex
	lastConn      string
	lastWrite     time.Time
	trialUntil    time.Time
	cooldownUntil time.Time
	busy          bool
}

func newOpenAIUploadPolicy(settings poolSettings) (*openAIUploadPolicy, error) {
	settings.maxConnsPerHost = 1
	settings.maxIdleConnsPerHost = 1
	settings.maxIdleConns = 1
	tr, err := buildUpstreamTransport(settings, nil, upstreamProtocolModeOpenAIH1)
	if err != nil {
		return nil, err
	}
	return &openAIUploadPolicy{http1: tr}, nil
}

func eligibleOpenAIUpload(req *http.Request) bool {
	return req.Method == http.MethodPost && service.OpenAIOriginalRequestBytes(req) >= largeUploadBytes &&
		strings.HasSuffix(strings.TrimRight(req.URL.Path, "/"), "/responses")
}

// Only successful H2 uploads count. A fast large write clears the streak.
// Headers can arrive out of order, so ignore stale samples.
func (p *openAIUploadPolicy) observeH2(conn string, elapsed time.Duration, at time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if conn == "" || p.busy || at.Before(p.cooldownUntil) || !at.After(p.lastWrite) {
		return false
	}
	previous, since := p.lastConn, at.Sub(p.lastWrite)
	p.lastWrite = at
	if elapsed < slowUploadThreshold {
		p.lastConn = ""
		p.trialUntil = time.Time{}
		return false
	}
	if at.Before(p.trialUntil) {
		return false
	}
	if previous != "" && previous != conn && since <= slowUploadWindow {
		p.lastConn = ""
		p.trialUntil = at.Add(uploadTrialWindow)
		return true
	}
	p.lastConn = conn
	return false
}

func (p *openAIUploadPolicy) acquire(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy || !now.Before(p.trialUntil) {
		return false
	}
	p.busy = true
	return true
}

func (p *openAIUploadPolicy) release(fast bool, now time.Time) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy = false
	p.lastWrite = now
	if !fast {
		p.trialUntil = time.Time{}
		p.cooldownUntil = now.Add(uploadRetryDelay)
		return "failed_or_slow"
	}
	if !now.Before(p.trialUntil) {
		return "expired"
	}
	return "fast"
}

type openAIUploadSample struct {
	conn    string
	elapsed time.Duration
	at      time.Time
}

// Chosen before gzip, measured after gzip. Never retry a POST on a slow write.
type openAIUploadAttempt struct {
	pool      *openAITransportPool
	useHTTP1  bool
	sample    *atomic.Pointer[openAIUploadSample]
	wireBytes int64
}

func (a *openAIUploadAttempt) RoundTrip(req *http.Request) (*http.Response, error) {
	a.wireBytes = req.ContentLength
	// A late write callback from a rejected gzip attempt must not overwrite
	// the measurement of the uncompressed request.
	sample := new(atomic.Pointer[openAIUploadSample])
	a.sample = sample
	if req.Response != nil || !strings.EqualFold(req.URL.Scheme+"://"+req.URL.Host, a.pool.origin) {
		return a.pool.RoundTrip(req)
	}
	record := func(conn string, elapsed time.Duration, at time.Time) {
		sample.Store(&openAIUploadSample{conn, elapsed, at})
	}
	if a.useHTTP1 {
		return a.pool.upload.http1.RoundTrip(service.TraceOpenAIShard(req, 0, record))
	}
	return a.pool.roundTrip(req, record)
}

func (a *openAIUploadAttempt) complete(resp *http.Response, err error, accountID int64) {
	p := a.pool.upload
	var sample *openAIUploadSample
	if a.sample != nil {
		sample = a.sample.Load()
	}
	ok := err == nil && resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && sample != nil
	if !a.useHTTP1 {
		if ok && resp.ProtoMajor == 2 && p.observeH2(sample.conn, sample.elapsed, sample.at) {
			slog.Info("openai_upload_trial_armed", "account_id", accountID, "wire_bytes", a.wireBytes, "write_request_ms", sample.elapsed.Milliseconds())
		}
		return
	}
	var elapsed time.Duration
	if sample != nil {
		elapsed = sample.elapsed
	}
	finish := func(success bool) {
		result := p.release(success && elapsed < slowOpenAIWrite, time.Now())
		slog.Info("openai_upload_http1_trial", "account_id", accountID, "wire_bytes", a.wireBytes, "write_request_ms", elapsed.Milliseconds(), "result", result)
	}
	if !ok || resp.ProtoMajor != 1 || resp.Body == nil {
		finish(false)
		return
	}
	// Judge only the completed upload and HTTP status. Both SSE handlers
	// close after the terminal event, often before EOF. Keep the slot until Close.
	resp.Body = wrapTrackedBody(resp.Body, func() { finish(true) })
}
