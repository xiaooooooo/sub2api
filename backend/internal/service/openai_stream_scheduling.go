package service

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
)

type openAIStreamSizeKey struct{}

// Use the ingress size for both selection and feedback, before any upstream
// rewrite or compression. No request body is retained.
func WithOpenAIStreamRequestSize(ctx context.Context, size int) context.Context {
	return context.WithValue(ctx, openAIStreamSizeKey{}, openAIRequestSizeBucket(int64(size)))
}

type openAIStreamObservation struct {
	model, bucket string
	ms            int
	at            time.Time
}

// A short per-account history bounds memory independently of model cardinality.
type openAIStreamHistory struct {
	mu     sync.Mutex
	recent [12]openAIStreamObservation
}

func (h *openAIStreamHistory) add(model, bucket string, ms int, at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	copy(h.recent[1:], h.recent[:len(h.recent)-1])
	h.recent[0] = openAIStreamObservation{strings.Clone(model), bucket, ms, at}
}

// A fast header or heartbeat should never outrank faster usable output.
// Median of three limits the influence of one cold start or transient spike.
func (h *openAIStreamHistory) median(model, bucket string, now time.Time, ttl time.Duration) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	var samples [3]int
	n := 0
	for _, obs := range h.recent {
		if obs.model != model || obs.bucket != bucket || now.Sub(obs.at) >= ttl {
			continue
		}
		samples[n] = obs.ms
		n++
		if n == len(samples) {
			slices.Sort(samples[:])
			return samples[1]
		}
	}
	return 0
}

// Replace only the existing latency factor for unbound streams. Health,
// sticky escape, load, queue and the weighted Top-K draw keep their own inputs.
func (s *openAIAccountRuntimeStats) applyComparableStreamTimes(ctx context.Context, req OpenAIAccountScheduleRequest, candidates []openAIAccountCandidateScore) {
	bucket, _ := ctx.Value(openAIStreamSizeKey{}).(string)
	if s == nil || bucket == "" || len(candidates) < 2 || req.RequestedModel == "" ||
		req.StickyAccountID > 0 || req.StickyPreviousAccountID > 0 || req.PreviousResponseID != "" || req.GuardianParentAccountID > 0 {
		return
	}
	now := time.Now()
	medians := make([]int, len(candidates))
	var model string
	var fastest, slowest int
	for i, candidate := range candidates {
		value, _ := s.accounts.Load(candidate.account.ID)
		stat, _ := value.(*openAIAccountRuntimeStat)
		if stat == nil || candidate.slowTTFT {
			continue
		}
		upstream := canonicalOpenAIAccountSchedulingModel(candidate.account, req.RequestedModel)
		ms := stat.streams.median(upstream, bucket, now, s.sampleTTL())
		if ms == 0 {
			continue
		}
		if model != "" && model != upstream {
			return
		}
		model = upstream
		medians[i] = ms
		if fastest == 0 || ms < fastest {
			fastest = ms
		}
		slowest = max(slowest, ms)
	}
	// Min-max scoring would otherwise amplify tiny differences into a full vote.
	if slowest-fastest < max(250, fastest/10) {
		return
	}
	for i, ms := range medians {
		candidates[i].ttft = float64(ms)
		candidates[i].hasTTFT = ms > 0
	}
}
