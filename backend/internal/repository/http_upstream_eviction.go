package repository

import (
	"container/heap"
	"net/http"
	"sync/atomic"
	"time"
)

// Hits only touch the atomic timestamp. Reconcile stale snapshots lazily on
// misses instead of taking an exclusive lock on every request and release.
type clientEvictionHeap []*upstreamClientEntry

func (h clientEvictionHeap) Len() int { return len(h) }
func (h clientEvictionHeap) Less(i, j int) bool {
	return olderClient(h[i], h[i].queuedAt, h[j], h[j].queuedAt)
}

// A coarse clock can give a new connection the same timestamp as an old one.
// Break ties consistently in the heap and the busy-heap fallback scan.
func olderClient(a *upstreamClientEntry, aTime int64, b *upstreamClientEntry, bTime int64) bool {
	return aTime < bTime || (aTime == bTime && a.insertOrder < b.insertOrder)
}

func (h clientEvictionHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIndex = i
	h[j].heapIndex = j
}
func (h *clientEvictionHeap) Push(x any) {
	e, ok := x.(*upstreamClientEntry)
	if !ok || e == nil {
		panic("clientEvictionHeap.Push requires a non-nil *upstreamClientEntry")
	}
	e.heapIndex = len(*h)
	*h = append(*h, e)
}
func (h *clientEvictionHeap) Pop() any {
	last := len(*h) - 1
	e := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	e.heapIndex = -1
	return e
}

func (s *httpUpstreamService) insertClientLocked(key string, e *upstreamClientEntry, stamp int64, retired *[]*http.Client) {
	s.insertSeq++
	e.insertOrder = s.insertSeq
	e.cacheKey = key
	e.queuedAt = stamp
	s.clients[key] = e
	heap.Push(&s.eviction, e)
	for len(s.clients) > s.maxUpstreamClients() {
		oldest := s.oldestIdleLocked()
		if oldest == nil {
			break
		}
		s.retireLocked(oldest, retired)
	}
}

func (s *httpUpstreamService) unlockAndCloseRetired(retired *[]*http.Client) {
	s.mu.Unlock()
	for _, client := range *retired {
		client.CloseIdleConnections()
	}
}

func (s *httpUpstreamService) retireLocked(e *upstreamClientEntry, retired *[]*http.Client) {
	delete(s.clients, e.cacheKey)
	heap.Remove(&s.eviction, e.heapIndex)
	if e.client != nil {
		*retired = append(*retired, e.client)
	}
}

func (s *httpUpstreamService) makeRoomLocked(now time.Time, enforce bool, retired *[]*http.Client) bool {
	ttl := s.clientIdleTTL()
	cutoff := now.Add(-ttl).UnixNano()
	// Bound opportunistic maintenance even after a long pause. An in-flight
	// entry is refreshed on release, so it can safely move behind idle entries.
	for checks := 0; ttl > 0 && checks < 16 && len(s.eviction) > 0; checks++ {
		e := s.eviction[0]
		if e.queuedAt > cutoff {
			break
		}
		if atomic.LoadInt64(&e.inFlight) > 0 {
			e.queuedAt = now.UnixNano()
		} else {
			e.queuedAt = atomic.LoadInt64(&e.lastUsed)
			if e.queuedAt <= cutoff {
				s.retireLocked(e, retired)
				continue
			}
		}
		heap.Fix(&s.eviction, 0)
	}
	if !enforce || len(s.clients) < s.maxUpstreamClients() {
		return true
	}
	oldest := s.oldestIdleLocked()
	if oldest == nil {
		return false
	}
	s.retireLocked(oldest, retired)
	return true
}

func (s *httpUpstreamService) oldestIdleLocked() *upstreamClientEntry {
	for checks := 0; checks < 16 && len(s.eviction) > 0; checks++ {
		e := s.eviction[0]
		if atomic.LoadInt64(&e.inFlight) > 0 {
			e.queuedAt = time.Now().UnixNano()
		} else {
			stamp := atomic.LoadInt64(&e.lastUsed)
			if stamp == e.queuedAt {
				return e
			}
			e.queuedAt = stamp
		}
		heap.Fix(&s.eviction, 0)
	}
	// At the hard limit, a busy heap must never cause a false capacity error.
	var oldest *upstreamClientEntry
	var earliest int64
	for _, e := range s.eviction {
		if atomic.LoadInt64(&e.inFlight) > 0 {
			continue
		}
		stamp := atomic.LoadInt64(&e.lastUsed)
		if oldest == nil || olderClient(e, stamp, oldest, earliest) {
			oldest, earliest = e, stamp
		}
	}
	return oldest
}
