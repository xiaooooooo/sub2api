package service

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type delayedUsageRepo struct {
	sessionWindowMockRepo
	limited bool
	started chan struct{}
	resume  chan struct{}
}

func (r *delayedUsageRepo) UpdateExtra(ctx context.Context, id int64, updates map[string]any) error {
	if len(r.updateExtraCalls) == 0 {
		close(r.started)
		select {
		case <-r.resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return r.sessionWindowMockRepo.UpdateExtra(ctx, id, updates)
}

func TestPassiveUsageDoesNotBlockStreamOrOverwriteRejection(t *testing.T) {
	repo := &delayedUsageRepo{started: make(chan struct{}), resume: make(chan struct{})}
	svc := newRateLimitServiceForTest(repo)
	end := time.Now().Add(time.Hour)
	account := &Account{ID: 42, Platform: PlatformAnthropic, SessionWindowEnd: &end, SessionWindowStatus: "allowed"}
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-5h-status", "allowed")
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "0.5")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	returned := make(chan struct{})
	go func() { svc.UpdateSessionWindow(ctx, account, headers); close(returned) }()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("success path blocked on storage")
	}
	select {
	case <-repo.started:
	case <-time.After(time.Second):
		t.Fatal("sample missing")
	}
	svc.UpdateSessionWindow(ctx, account, headers)
	headers.Set("anthropic-ratelimit-unified-5h-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "1")
	done := make(chan struct{})
	go func() { svc.UpdateSessionWindow(ctx, account, headers); close(done) }()
	close(repo.resume)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timed out waiting for rejection")
	}
	require.Len(t, repo.sessionWindowCalls, 1)
	require.Equal(t, "rejected", repo.sessionWindowCalls[0].Status)
	require.Len(t, repo.updateExtraCalls, 2)
	require.Equal(t, 1.0, repo.updateExtraCalls[1].Updates["session_window_utilization"])
}

func (r *delayedUsageRepo) SetRateLimited(context.Context, int64, time.Time) error {
	r.limited = true
	return nil
}

func TestPassiveUsageSerializesWith429(t *testing.T) {
	repo := &delayedUsageRepo{started: make(chan struct{}), resume: make(chan struct{})}
	svc := newRateLimitServiceForTest(repo)
	end := time.Now().Add(time.Hour)
	account := &Account{ID: 42, Platform: PlatformAnthropic, SessionWindowEnd: &end, SessionWindowStatus: "allowed"}
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-5h-status", "allowed")
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "0.5")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	svc.UpdateSessionWindow(ctx, account, headers)
	select {
	case <-repo.started:
	case <-ctx.Done():
		t.Fatal("sample missing")
	}
	first, _ := svc.passiveWrites.pending.Load(account.ID)
	headers.Set("anthropic-ratelimit-unified-5h-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "1")
	headers.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(end.Unix(), 10))
	done := make(chan struct{})
	go func() {
		svc.HandleUpstreamError(ctx, account, http.StatusTooManyRequests, headers, nil)
		close(done)
	}()
	require.Eventually(t, func() bool {
		next, ok := svc.passiveWrites.pending.Load(account.ID)
		return ok && next != first
	}, time.Second, time.Millisecond)
	// Observing the new reservation synchronizes with the preceding
	// SetRateLimited call. The old sample is still blocked at this point.
	require.True(t, repo.limited, "the hard limit must precede the previous usage write")
	close(repo.resume)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("429 timed out")
	}
	require.True(t, repo.limited)
	require.Len(t, repo.updateExtraCalls, 2)
	require.Equal(t, 1.0, repo.updateExtraCalls[1].Updates["session_window_utilization"])
	_, pending := svc.passiveWrites.pending.Load(account.ID)
	require.False(t, pending)
}

func TestPassiveUsagePreservesAccountThreshold(t *testing.T) {
	svc := &RateLimitService{}
	account := &Account{Credentials: map[string]any{accountSchedulingThresholdCredentialKey: 80}}
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-7d-surpassed-threshold", "true")
	require.False(t, svc.canDeferUsageSample(account, headers, map[string]any{"passive_usage_7d_utilization": 0.79}))
	require.False(t, svc.canDeferUsageSample(account, nil, map[string]any{"passive_usage_7d_utilization": 0.8}))
	require.True(t, svc.canDeferUsageSample(account, nil, map[string]any{"passive_usage_7d_utilization": 0.79}))
}

type delayedWindowRepo struct {
	sessionWindowMockRepo
	long    time.Time
	started chan struct{}
	resume  chan struct{}
}

func (r *delayedWindowRepo) SetRateLimitedIfLater(ctx context.Context, _ int64, resetAt time.Time) error {
	if resetAt.Equal(r.long) {
		close(r.started)
		select {
		case <-r.resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestAnthropicWindowConcurrentShorterLimitCannotReopenAccount(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	repo := &delayedWindowRepo{long: time.Now().Add(2 * time.Hour).Truncate(time.Second), started: make(chan struct{}), resume: make(chan struct{})}
	svc := newRateLimitServiceForTest(repo)
	gateway := &GatewayService{rateLimitService: svc}
	account := &Account{ID: 42, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: true}
	require.True(t, gateway.isAccountSchedulableForSelection(account))
	persist := func(end time.Time) bool {
		headers := http.Header{}
		headers.Set("anthropic-ratelimit-unified-5h-status", "rejected")
		headers.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(end.Unix(), 10))
		return svc.persistAnthropicWindowLimit(ctx, account, selectAnthropicExhaustedWindow(headers, time.Now()))
	}
	done := make(chan bool, 1)
	go func() { done <- persist(repo.long) }()
	select {
	case <-repo.started:
	case <-ctx.Done():
		t.Fatal("long limit never reached storage")
	}
	require.False(t, gateway.isAccountSchedulableForSelection(account))
	require.True(t, persist(repo.long.Add(-time.Hour)))
	require.False(t, gateway.isAccountSchedulableForSelection(account), "longer limit is still being written")
	close(repo.resume)
	require.True(t, <-done)
	_, pending := svc.anthropicWindowBlocks.Load(account.ID)
	require.False(t, pending)
}

type windowRecoveryRepo struct {
	sessionWindowMockRepo
	account     *Account
	getErr      error
	duringRead  func()
	duringWrite func()
}

func (r *windowRecoveryRepo) GetByID(context.Context, int64) (*Account, error) {
	if r.duringRead != nil {
		r.duringRead()
	}
	return r.account, r.getErr
}

func (r *windowRecoveryRepo) SetRateLimitedIfLater(context.Context, int64, time.Time) error {
	if r.duringWrite != nil {
		r.duringWrite()
	}
	return context.DeadlineExceeded
}

func TestAnthropicWindowRecoveryAfterWriteFailure(t *testing.T) {
	ctx := context.Background()
	account := &Account{ID: 42, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: true}
	repo := &windowRecoveryRepo{account: account}
	svc := newRateLimitServiceForTest(repo)
	gateway := &GatewayService{rateLimitService: svc}
	end := time.Now().Add(6 * 24 * time.Hour).Truncate(time.Second)
	failWrite := func(reset time.Time) {
		t.Helper()
		headers := http.Header{}
		headers.Set("anthropic-ratelimit-unified-7d-utilization", "1.0")
		headers.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(reset.Unix(), 10))
		svc.HandleUpstreamError(ctx, account, http.StatusTooManyRequests, headers, nil)
		require.False(t, gateway.isAccountSchedulableForSelection(account))
	}
	recoverAccount := func(wantCleared bool) {
		t.Helper()
		result, err := svc.RecoverAccountAfterSuccessfulTest(ctx, account.ID)
		require.NoError(t, err)
		require.Equal(t, wantCleared, result.ClearedRateLimit)
		require.Equal(t, wantCleared, gateway.isAccountSchedulableForSelection(account))
	}

	repo.duringWrite = func() { recoverAccount(false) }
	failWrite(end)
	repo.duringWrite = nil
	repo.getErr = context.DeadlineExceeded
	_, err := svc.RecoverAccountState(ctx, account.ID, AccountRecoveryOptions{})
	require.ErrorIs(t, err, repo.getErr)
	require.False(t, gateway.isAccountSchedulableForSelection(account))
	repo.getErr = nil
	recoverAccount(true)
	require.Empty(t, repo.clearRateLimitIDs, "no stored state to clear")

	for _, next := range []time.Time{end, end.Add(-time.Hour)} {
		failWrite(end)
		repo.duringRead = func() { failWrite(next) }
		recoverAccount(false)
		repo.duringRead = nil
		recoverAccount(true)
	}
}

func TestAnthropicWindowRejectedWithoutUtilization(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	end := now.Add(24 * time.Hour)
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-7d-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(end.Unix(), 10))
	limit := selectAnthropicExhaustedWindow(headers, now)
	require.NotNil(t, limit)
	require.Equal(t, "7d", limit.window)
	require.True(t, limit.resetAt.Equal(end))
}
