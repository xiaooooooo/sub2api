package service

import (
	"container/list"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
)

// An empty replacement reads and slides TTL. Empty expected + nonempty
// replacement creates only if missing. Return the winner even on a lost CAS.
type PromptBindingStore interface {
	PromptBinding(ctx context.Context, key, expected, replacement string, ttl time.Duration) (string, error)
}

// PromptFailureStore shares domain circuit state across application replicas.
type PromptFailureStore interface {
	PromptFailure(ctx context.Context, key string, accountID int64, hard bool, members []int64, threshold int, window time.Duration) (bool, error)
}

// PromptColdStartStore coordinates optional cold-start waits across replicas.
type PromptColdStartStore interface {
	AcquirePromptColdStart(ctx context.Context, key, owner string, ttl time.Duration) (bool, error)
	PromptColdStartActive(ctx context.Context, key string) (bool, error)
	ReleasePromptColdStart(ctx context.Context, key, owner string) error
}

func newPromptColdStartOwner() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

type promptBinding struct {
	Domain string `json:"d"`
	Model  string `json:"m"`
	Scope  string `json:"s"`
}

func (b promptBinding) wire() string {
	if b.Domain == "" {
		return ""
	}
	raw, _ := json.Marshal(b)
	return string(raw)
}

type promptEntry struct {
	key              string
	value            promptBinding
	expires, checked time.Time
}
type promptShard struct {
	sync.Mutex
	order list.List
	items map[string]*list.Element
}
type promptRouter struct {
	shards   [32]promptShard
	mu       sync.Mutex
	flights  map[string]chan struct{}
	failures map[promptBinding]map[int64]promptFailure
}

func (r *promptRouter) shard(key string) *promptShard {
	return &r.shards[xxhash.Sum64String(key)%uint64(len(r.shards))]
}
func (s *promptShard) lookup(key string, now time.Time) promptEntry {
	s.Lock()
	defer s.Unlock()
	if e := s.items[key]; e != nil {
		v, ok := e.Value.(promptEntry)
		if !ok {
			s.order.Remove(e)
			delete(s.items, key)
			return promptEntry{}
		}
		if now.Before(v.expires) {
			s.order.MoveToFront(e)
			return v
		}
		s.order.Remove(e)
		delete(s.items, key)
	}
	return promptEntry{}
}
func (s *promptShard) put(v promptEntry, expected promptBinding, authoritative bool) promptBinding {
	s.Lock()
	defer s.Unlock()
	if s.items == nil {
		s.items = make(map[string]*list.Element)
	}
	if e := s.items[v.key]; e != nil {
		old, ok := e.Value.(promptEntry)
		if ok {
			if old.expires.After(v.checked) && ((!authoritative && old.value != expected) || old.checked.After(v.checked)) {
				return old.value
			}
		}
		s.order.Remove(e)
		delete(s.items, v.key)
	} else if !authoritative && expected.Domain != "" {
		return promptBinding{}
	}
	if v.value.Domain != "" {
		s.items[v.key] = s.order.PushFront(v)
	}
	if s.order.Len() > 1024 {
		e := s.order.Back()
		if evicted, ok := e.Value.(promptEntry); ok {
			delete(s.items, evicted.key)
		}
		s.order.Remove(e)
	}
	return v.value
}
func (p *promptRequest) exchange(ctx context.Context, next promptBinding) promptBinding {
	now := time.Now()
	ttl := p.ttl()
	shard := p.router.shard(p.key)
	current := shard.lookup(p.key, now)
	v := promptEntry{key: p.key, checked: now, expires: now.Add(ttl), value: next}
	if p.store != nil {
		bounded, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
		defer cancel()
		raw, err := p.store.PromptBinding(bounded, p.key, p.binding.wire(), next.wire(), ttl)
		if err == nil {
			v.value = promptBinding{}
			if raw != "" {
				if raw == current.value.wire() {
					v.value = current.value
				} else if json.Unmarshal([]byte(raw), &v.value) != nil {
					return current.value
				}
			}
			return shard.put(v, p.binding, true)
		}
		// During an outage never publish a speculative owner over a known primary.
		if current.value.Domain != "" {
			return current.value
		}
	}
	if next.Domain == "" {
		v.value = current.value
		return shard.put(v, current.value, false)
	}
	return shard.put(v, p.binding, false)
}

// Followers wait before reserving a concurrency slot. The leader wakes them
// on completion, panic or cancellation. Waiting never spans multiple attempts.
func (p *promptRequest) coldStart(ctx context.Context) {
	if !p.cfg.ColdWait || p.primary.Domain == "" || p.cfg.ColdWaitMaxMS <= 0 {
		return
	}
	maxWait := time.Duration(min(p.cfg.ColdWaitMaxMS, 500)) * time.Millisecond
	waitCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	key := promptHash(p.primary.wire(), p.prefix)
	if store, ok := p.store.(PromptColdStartStore); ok {
		owner, err := newPromptColdStartOwner()
		if err == nil {
			lease := 30 * time.Second
			acquired, acquireErr := store.AcquirePromptColdStart(waitCtx, key, owner, lease)
			if acquireErr == nil {
				if acquired {
					p.release = sync.OnceFunc(func() {
						bounded, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
						defer cancel()
						_ = store.ReleasePromptColdStart(bounded, key, owner)
					})
					return
				}
				p.waitForPromptColdStart(waitCtx, store, key, maxWait)
				return
			}
		}
	}
	p.coldStartLocal(waitCtx, key)
}

func (p *promptRequest) waitForPromptColdStart(ctx context.Context, store PromptColdStartStore, key string, maxWait time.Duration) {
	remaining := maxWait
	if deadline, ok := ctx.Deadline(); ok {
		remaining = time.Until(deadline)
	}
	if remaining <= 0 {
		return
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		active, err := store.PromptColdStartActive(ctx, key)
		if err != nil || !active {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (p *promptRequest) coldStartLocal(ctx context.Context, key string) {
	r := p.router
	r.mu.Lock()
	if r.flights == nil {
		r.flights = make(map[string]chan struct{})
	}
	done := r.flights[key]
	if done == nil {
		if len(r.flights) < 4096 {
			done = make(chan struct{})
			r.flights[key] = done
			p.release = sync.OnceFunc(func() { r.mu.Lock(); delete(r.flights, key); close(done); r.mu.Unlock() })
		}
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	timer := time.NewTimer(time.Duration(min(p.cfg.ColdWaitMaxMS, 500)) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}
