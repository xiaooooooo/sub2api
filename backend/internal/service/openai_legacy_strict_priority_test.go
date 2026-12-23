package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOpenAILegacyStrictPriority(t *testing.T) {
	groupID := int64(1)
	for _, mode := range []struct {
		name    string
		batch   bool
		loadErr error
	}{
		{name: "no batch"},
		{name: "batch", batch: true},
		{name: "load unavailable", batch: true, loadErr: errors.New("load unavailable")},
	} {
		t.Run(mode.name, func(t *testing.T) {
			accounts := []Account{
				{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 1, GroupIDs: []int64{groupID}},
				{ID: 2, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 2, GroupIDs: []int64{groupID}},
			}
			cache := &stubGatewayCache{sessionBindings: map[string]int64{"openai:session": 2}}
			slots := map[int64]bool{1: true, 2: true}
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Gateway.Scheduling.LoadBatchEnabled = mode.batch
			cfg.Gateway.Scheduling.StickySessionMaxWaiting = 1
			svc := &OpenAIGatewayService{
				accountRepo: stubOpenAIAccountRepo{accounts: accounts},
				cache:       cache,
				cfg:         cfg,
				concurrencyService: NewConcurrencyService(stubConcurrencyCache{
					acquireResults: slots,
					loadBatchErr:   mode.loadErr,
					loadMap:        map[int64]*AccountLoadInfo{1: {AccountID: 1, LoadRate: 100}},
				}),
			}
			selectAccount := func(want int64, sticky bool) {
				t.Helper()
				result, err := svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, "session", "gpt-4", nil)
				require.NoError(t, err)
				require.True(t, result.Acquired)
				defer result.ReleaseFunc()
				require.Equal(t, want, result.Account.ID)
				require.Equal(t, sticky, result.stickySessionHit)
				require.Equal(t, want != 1, result.preserveStickyBinding)
				require.Equal(t, int64(1), cache.sessionBindings["openai:session"])
			}
			selectAccount(1, false)
			slots[1] = false
			selectAccount(2, false)
			slots[1] = true
			selectAccount(1, true)
			slots[1], slots[2] = false, false
			wait, err := svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, "session", "gpt-4", nil)
			require.NoError(t, err)
			require.NotNil(t, wait.WaitPlan)
			require.Equal(t, int64(1), wait.WaitPlan.AccountID)

			// A free peer in tier 1 wins over the idle tier 2 account and a sticky wait.
			peer := accounts[0]
			peer.ID = 3
			svc.accountRepo = stubOpenAIAccountRepo{accounts: append(accounts, peer)}
			slots[2], slots[3] = true, true
			selectAccount(3, false)
		})
	}
}

func TestOpenAILegacyStrictPriorityDirectSticky(t *testing.T) {
	groupID := int64(1)
	accounts := []Account{
		{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Priority: 1, GroupIDs: []int64{groupID}},
		{ID: 2, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Priority: 2, GroupIDs: []int64{groupID}},
	}
	cache := &stubGatewayCache{sessionBindings: map[string]int64{"openai:session": 2}}
	svc := &OpenAIGatewayService{accountRepo: stubOpenAIAccountRepo{accounts: accounts}, cache: cache}
	account, err := svc.SelectAccountForModelWithExclusions(context.Background(), &groupID, "session", "gpt-4", map[int64]struct{}{1: {}})
	require.NoError(t, err)
	require.Equal(t, int64(2), account.ID)
	account, err = svc.SelectAccountForModelWithExclusions(context.Background(), &groupID, "session", "gpt-4", nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), account.ID)
	require.Equal(t, int64(1), cache.sessionBindings["openai:session"])
}

func TestOpenAILegacyStrictPriorityBeforeRate(t *testing.T) {
	now := time.Now()
	cheap := upstreamCostTestAccount(1, UpstreamBillingProbeStatusOK, 0.02, now.Add(-time.Minute), 30*time.Minute)
	expensive := upstreamCostTestAccount(2, UpstreamBillingProbeStatusOK, 0.8, now.Add(-time.Minute), 30*time.Minute)
	cheap.Status, cheap.Schedulable, cheap.Priority = StatusActive, true, 1
	expensive.Status, expensive.Schedulable, expensive.Priority = StatusActive, true, 0
	svc := &OpenAIGatewayService{accountRepo: stubOpenAIAccountRepo{accounts: []Account{*cheap, *expensive}}}
	account, err := svc.selectAccountForModelWithExclusions(context.Background(), nil, PlatformOpenAI, "", "gpt-test", nil, false, 0, "", true)
	require.NoError(t, err)
	require.Equal(t, expensive.ID, account.ID)
}
