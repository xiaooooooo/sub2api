package repository

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

const (
	slowOpenAIWrite          = 5 * time.Second
	slowOpenAIWindow         = time.Minute
	openAIShardCooldown      = 30 * time.Second
	maxSlowOpenAIConnections = 256
)

// One pool belongs to one configured origin within the existing account/proxy
// isolation boundary. Only pool selection and sample updates take the lock.
type openAITransportPool struct {
	mu     sync.Mutex
	origin string
	shards []openAITransportShard
	next   int
	build  func(int) (*http.Transport, error)
	upload *openAIUploadPolicy
}

type openAITransportShard struct {
	transport  *http.Transport
	slowWrites map[string]time.Time
	coolUntil  time.Time
}

func newOpenAITransportPool(settings poolSettings, proxy *url.URL, mode string, count int, origin string) (*openAITransportPool, error) {
	if mode != upstreamProtocolModeOpenAIH2 {
		count = 1
	}
	// Split existing limits rather than multiplying the connection budget.
	for _, limit := range []int{settings.maxConnsPerHost, settings.maxIdleConnsPerHost, settings.maxIdleConns} {
		if limit > 0 {
			count = min(count, limit)
		}
	}
	pool := &openAITransportPool{origin: origin, shards: make([]openAITransportShard, count)}
	pool.build = func(index int) (*http.Transport, error) {
		share := func(total int) int {
			if total <= 0 {
				return total
			}
			if index < total%count {
				return total/count + 1
			}
			return total / count
		}
		part := settings
		part.maxConnsPerHost = share(settings.maxConnsPerHost)
		part.maxIdleConnsPerHost = share(settings.maxIdleConnsPerHost)
		part.maxIdleConns = share(settings.maxIdleConns)
		return buildUpstreamTransport(part, proxy, mode)
	}
	for i := range pool.shards {
		tr, err := pool.build(i)
		if err != nil {
			return nil, err
		}
		pool.shards[i].transport = tr
	}
	return pool, nil
}

func (p *openAITransportPool) pick(now time.Time) (int, *http.Transport) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// When every shard is cooling down, use the first replacement due back.
	chosen := p.next
	for offset := range p.shards {
		i := (p.next + offset) % len(p.shards)
		if !now.Before(p.shards[i].coolUntil) {
			chosen = i
			break
		}
		if p.shards[i].coolUntil.Before(p.shards[chosen].coolUntil) {
			chosen = i
		}
	}
	p.next = (chosen + 1) % len(p.shards)
	return chosen, p.shards[chosen].transport
}

func (p *openAITransportPool) RoundTrip(req *http.Request) (*http.Response, error) {
	return p.roundTrip(req, nil)
}

func (p *openAITransportPool) roundTrip(req *http.Request, record func(string, time.Duration, time.Time)) (*http.Response, error) {
	index, tr := p.pick(time.Now())
	if strings.EqualFold(req.URL.Scheme+"://"+req.URL.Host, p.origin) {
		req = service.TraceOpenAIShard(req, index+1, func(id string, elapsed time.Duration, at time.Time) {
			p.observe(index, tr, id, elapsed, at)
			if record != nil {
				record(id, elapsed, at)
			}
		})
	}
	return tr.RoundTrip(req)
}

// Retire a pool only on repeated slow writes on the same connection. A new
// transport handles subsequent requests. Existing streams finish on the old one.
func (p *openAITransportPool) observe(index int, tr *http.Transport, id string, elapsed time.Duration, now time.Time) {
	replaced, err := p.updateShard(index, tr, id, elapsed, now)
	if err != nil {
		slog.Warn("openai_shard_rebuild_failed", "shard", index+1)
	}
	if replaced {
		// Closing sockets can block. Let other requests use the new pool immediately.
		tr.CloseIdleConnections()
		slog.Info("openai_slow_write_shard_replaced", "shard", index+1, "connection_id", id, "write_request_ms", elapsed.Milliseconds())
	}
}

func (p *openAITransportPool) updateShard(index int, tr *http.Transport, id string, elapsed time.Duration, now time.Time) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	shard := &p.shards[index]
	if shard.transport != tr || now.Before(shard.coolUntil) {
		return false, nil
	}
	previous, seen := shard.slowWrites[id]
	if seen && now.Before(previous) {
		return false, nil
	}
	if elapsed < slowOpenAIWrite {
		delete(shard.slowWrites, id)
		return false, nil
	}
	if !seen || now.Sub(previous) > slowOpenAIWindow {
		if shard.slowWrites == nil {
			shard.slowWrites = make(map[string]time.Time)
		}
		if !seen && len(shard.slowWrites) >= maxSlowOpenAIConnections {
			var oldest string
			for conn, at := range shard.slowWrites {
				if oldest == "" || at.Before(shard.slowWrites[oldest]) {
					oldest = conn
				}
			}
			delete(shard.slowWrites, oldest)
		}
		shard.slowWrites[id] = now
		return false, nil
	}
	replacement, err := p.build(index)
	if err != nil {
		return false, err
	}
	*shard = openAITransportShard{transport: replacement, coolUntil: now.Add(openAIShardCooldown)}
	return true, nil
}

func (p *openAITransportPool) CloseIdleConnections() {
	if p.upload != nil {
		p.upload.http1.CloseIdleConnections()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.shards {
		p.shards[i].transport.CloseIdleConnections()
	}
}
