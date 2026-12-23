//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGatewayStrictPriority(t *testing.T) {
	const model = "claude-fable-5-1"
	for _, batch := range []bool{true, false} {
		name := "legacy"
		if batch {
			name = "batch"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("sticky and model routing cannot skip first tier", func(t *testing.T) {
				f := newLoadAwareRestrictionFixture(t, false, map[string]int64{"s": 2}, map[string][]int64{model: {2}})
				f.svc.cfg.Gateway.Scheduling.LoadBatchEnabled = batch
				got, err := f.svc.SelectAccountWithLoadAwareness(f.ctx, &f.groupID, "s", model, nil, "", 0)
				require.NoError(t, err)
				require.True(t, got.Acquired)
				got.ReleaseFunc()
				require.Equal(t, int64(1), got.Account.ID)
				require.Equal(t, int64(1), f.cache.sessionBindings["s"])
			})
			t.Run("busy sticky falls back then returns", func(t *testing.T) {
				f := newLoadAwareRestrictionFixture(t, false, map[string]int64{"s": 1}, nil)
				f.svc.cfg.Gateway.Scheduling.LoadBatchEnabled = batch
				f.svc.cfg.Gateway.Scheduling.StickySessionMaxWaiting = 2
				f.concurrencyCache.acquireResults = map[int64]bool{1: false}
				got, err := f.svc.SelectAccountWithLoadAwareness(f.ctx, &f.groupID, "s", model, nil, "", 0)
				require.NoError(t, err)
				require.True(t, got.Acquired)
				got.ReleaseFunc()
				require.Equal(t, int64(2), got.Account.ID)
				require.Equal(t, int64(1), f.cache.sessionBindings["s"])
				require.Empty(t, got.SessionHashForBinding("s"))
				f.concurrencyCache.acquireResults[1] = true
				got, err = f.svc.SelectAccountWithLoadAwareness(f.ctx, &f.groupID, "s", model, nil, "", 0)
				require.NoError(t, err)
				require.True(t, got.Acquired)
				got.ReleaseFunc()
				require.Equal(t, int64(1), got.Account.ID)
			})
			t.Run("temporary overflow never creates a new binding", func(t *testing.T) {
				f := newLoadAwareRestrictionFixture(t, false, nil, nil)
				f.svc.cfg.Gateway.Scheduling.LoadBatchEnabled = batch
				f.concurrencyCache.acquireResults = map[int64]bool{1: false}
				got, err := f.svc.SelectAccountWithLoadAwareness(f.ctx, &f.groupID, "s", model, nil, "", 0)
				require.NoError(t, err)
				require.True(t, got.Acquired)
				got.ReleaseFunc()
				require.EqualValues(t, 2, got.Account.ID)
				require.NotContains(t, f.cache.sessionBindings, "s")
				require.Empty(t, got.SessionHashForBinding("s"))
			})
			t.Run("queue at highest tier after all slots fail", func(t *testing.T) {
				f := newLoadAwareRestrictionFixture(t, false, map[string]int64{"s": 2}, map[string][]int64{model: {2}})
				f.svc.cfg.Gateway.Scheduling.LoadBatchEnabled = batch
				f.svc.cfg.Gateway.Scheduling.FallbackMaxWaiting = 12
				f.concurrencyCache.acquireResults = map[int64]bool{1: false, 2: false}
				got, err := f.svc.SelectAccountWithLoadAwareness(f.ctx, &f.groupID, "s", model, nil, "", 0)
				require.NoError(t, err)
				require.False(t, got.Acquired)
				require.NotNil(t, got.WaitPlan)
				require.EqualValues(t, 1, got.WaitPlan.AccountID)
				require.Equal(t, 12, got.WaitPlan.MaxWaiting)
				require.Equal(t, 2, f.concurrencyCache.acquireAccountCalls)
				require.Equal(t, "s", got.SessionHashForBinding("s"))
			})
			t.Run("try all peers before overflow", func(t *testing.T) {
				f := newLoadAwareRestrictionFixture(t, false, map[string]int64{"s": 1}, nil)
				f.svc.cfg.Gateway.Scheduling.LoadBatchEnabled = batch
				f.svc.cfg.Gateway.Scheduling.StickySessionMaxWaiting = 2
				f.concurrencyCache.acquireResults = map[int64]bool{1: false}
				repo := f.svc.accountRepo.(*mockAccountRepoForPlatform)
				peer := repo.accounts[0]
				peer.ID = 3
				repo.accounts = append(repo.accounts, peer)
				got, err := f.svc.SelectAccountWithLoadAwareness(f.ctx, &f.groupID, "s", model, nil, "", 0)
				require.NoError(t, err)
				require.True(t, got.Acquired)
				got.ReleaseFunc()
				require.Equal(t, int64(3), got.Account.ID)
				require.Equal(t, int64(1), f.cache.sessionBindings["s"])
			})
		})
	}
}

func TestGatewayStrictPriorityLoadSnapshotIsAdvisory(t *testing.T) {
	f := newLoadAwareRestrictionFixture(t, false, nil, nil)
	f.concurrencyCache.loadMap = map[int64]*AccountLoadInfo{1: {AccountID: 1, LoadRate: 100}}
	got, err := f.svc.SelectAccountWithLoadAwareness(f.ctx, &f.groupID, "", "claude-fable-5-1", nil, "", 0)
	require.NoError(t, err)
	require.True(t, got.Acquired)
	got.ReleaseFunc()
	require.Equal(t, int64(1), got.Account.ID)
}

func TestGeminiStrictPriority(t *testing.T) {
	accounts := []Account{
		{ID: 1, Priority: 1, Platform: PlatformGemini, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true},
		{ID: 2, Priority: 2, Platform: PlatformGemini, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "k"}},
	}
	repo := &mockAccountRepoForPlatform{accounts: accounts, accountsByID: map[int64]*Account{2: &accounts[1]}}
	cache := &mockGatewayCacheForPlatform{sessionBindings: map[string]int64{"gemini:s": 2}}
	svc := &GeminiMessagesCompatService{accountRepo: repo, cache: cache, cfg: testConfig()}
	ctx := context.Background()
	got, err := svc.SelectAccountForModel(ctx, nil, "s", "gemini-2.5-pro")
	require.NoError(t, err)
	require.Equal(t, int64(1), got.ID)
	require.EqualValues(t, 1, cache.sessionBindings["gemini:s"])
	got, err = svc.SelectAccountForModelsEndpoints(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), got.ID)
}

type prioritySessionCache struct {
	SessionLimitCache
	registered []int64
}

func (c *prioritySessionCache) RegisterSession(_ context.Context, id int64, _ string, _ int, _ time.Duration) (bool, error) {
	c.registered = append(c.registered, id)
	return id != 1, nil
}

type priorityConcurrencyCache struct {
	*mockConcurrencyCache
	released []int64
}

func (c *priorityConcurrencyCache) ReleaseAccountSlot(_ context.Context, id int64, _ string) error {
	c.released = append(c.released, id)
	return nil
}

func TestGatewayStrictPrioritySessionAdmission(t *testing.T) {
	for _, full := range []bool{true, false} {
		f := newLoadAwareRestrictionFixture(t, false, nil, nil)
		sessions := &prioritySessionCache{}
		concurrency := &priorityConcurrencyCache{mockConcurrencyCache: f.concurrencyCache}
		f.svc.concurrencyService = NewConcurrencyService(concurrency)
		f.svc.sessionLimitCache = sessions
		accounts := f.svc.accountRepo.(*mockAccountRepoForPlatform).accounts
		for i := range accounts {
			accounts[i].Type = AccountTypeOAuth
			accounts[i].Extra = map[string]any{"max_sessions": 1}
		}
		f.concurrencyCache.acquireResults = map[int64]bool{1: !full}
		got, err := f.svc.SelectAccountWithLoadAwareness(f.ctx, &f.groupID, "s", "claude-fable-5-1", nil, "", 0)
		require.NoError(t, err)
		require.True(t, got.Acquired)
		got.ReleaseFunc()
		require.EqualValues(t, 2, got.Account.ID)
		if full {
			require.Equal(t, []int64{2}, sessions.registered, "do not reserve a session for a speculative wait")
			require.Equal(t, []int64{2}, concurrency.released)
		} else {
			require.Equal(t, []int64{1, 2}, sessions.registered)
			require.Equal(t, []int64{1, 2}, concurrency.released, "session rejection must free the first slot")
		}
	}
}

func TestGatewayStrictPriorityMixedPrivacyAndSticky(t *testing.T) {
	f := newLoadAwareRestrictionFixture(t, false, map[string]int64{"s": 2}, nil)
	group := f.svc.groupRepo.(*mockGroupRepoForGateway).groups[f.groupID]
	group.RequirePrivacySet = true
	accounts := f.svc.accountRepo.(*mockAccountRepoForPlatform).accounts
	accounts[0].Platform = PlatformAntigravity
	accounts[0].Extra = map[string]any{"mixed_scheduling": true}
	accounts[1].AccountGroups = []AccountGroup{{GroupID: f.groupID}}
	got, err := f.svc.SelectAccountWithLoadAwareness(f.ctx, &f.groupID, "s", "", nil, "", 0)
	require.NoError(t, err)
	require.True(t, got.Acquired)
	got.ReleaseFunc()
	require.EqualValues(t, 2, got.Account.ID)
	accounts[0].Extra["privacy_mode"] = AntigravityPrivacySet
	direct, err := f.svc.SelectAccountForModelWithExclusions(f.ctx, &f.groupID, "s", "", nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, direct.ID)
	require.EqualValues(t, 1, f.cache.sessionBindings["s"])
}
