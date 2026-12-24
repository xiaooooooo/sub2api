package config

import (
	"sort"
	"sync"
	"time"
)

// GatewayPauses is shared by configuration copies, independent of settings reloads.
// Only keep routing metadata, never request bodies, keys or proxy URLs.
type GatewayPauses struct {
	mu    sync.RWMutex
	state map[PauseTarget]GatewayPause
}

type PauseTarget struct {
	Feature   string `json:"feature"`
	Host      string `json:"host"`
	AccountID int64  `json:"account_id,omitempty"`
	Model     string `json:"model,omitempty"`
}

type GatewayPause struct {
	PauseTarget
	Status     string    `json:"status"`
	ObservedAt time.Time `json:"observed_at"`
	Until      time.Time `json:"until"`
}

func (p *GatewayPauses) Active(target PauseTarget) bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	row := p.state[target]
	p.mu.RUnlock()
	return row.Status == "fallback" && !row.Until.IsZero() && time.Now().Before(row.Until)
}

// GzipAccepted distinguishes a successful compressed request from a
// non-specific error. An expired observation allows one new probe.
func (p *GatewayPauses) GzipAccepted(target PauseTarget) bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	row := p.state[target]
	p.mu.RUnlock()
	return row.Status == "not_rejected" && time.Now().Before(row.Until)
}

func (p *GatewayPauses) Record(target PauseTarget, until time.Time) {
	if p == nil || len(target.Model) > 256 || len(target.Host) > 512 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state == nil {
		p.state = make(map[PauseTarget]GatewayPause)
	}
	// Bound memory even if a client supplies many different model names.
	if len(p.state) >= 4096 {
		now := time.Now()
		for key, row := range p.state {
			if !now.Before(row.Until) {
				delete(p.state, key)
			}
		}
		if _, exists := p.state[target]; !exists && len(p.state) >= 4096 {
			return
		}
	}
	p.state[target] = GatewayPause{PauseTarget: target, Status: "fallback", ObservedAt: time.Now(), Until: until}
}

func (p *GatewayPauses) Observe(target PauseTarget, status string) {
	if p == nil || status == "" || len(target.Model) > 256 || len(target.Host) > 512 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state == nil {
		p.state = make(map[PauseTarget]GatewayPause)
	}
	if len(p.state) >= 4096 {
		now := time.Now()
		for key, row := range p.state {
			if !now.Before(row.Until) {
				delete(p.state, key)
			}
		}
		if _, exists := p.state[target]; !exists && len(p.state) >= 4096 {
			return
		}
	}
	now := time.Now()
	// A late success must not undo a more recent explicit rejection.
	if row := p.state[target]; target.Feature == "gzip" && row.Status == "fallback" && now.Before(row.Until) {
		return
	}
	p.state[target] = GatewayPause{PauseTarget: target, Status: status, ObservedAt: now, Until: now.Add(7 * 24 * time.Hour)}
}

func (p *GatewayPauses) Snapshot() []GatewayPause {
	if p == nil {
		return nil
	}
	var rows []GatewayPause
	now := time.Now()
	p.mu.RLock()
	for _, row := range p.state {
		if now.Before(row.Until) {
			rows = append(rows, row)
		}
	}
	p.mu.RUnlock()
	sort.Slice(rows, func(i, j int) bool { return rows[i].Until.Before(rows[j].Until) })
	return rows
}
