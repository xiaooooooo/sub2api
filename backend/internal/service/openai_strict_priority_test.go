package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAccountPriorityTiers(t *testing.T) {
	accounts := []Account{{ID: 1, Priority: 9}, {ID: 2, Priority: 0}, {ID: 3, Priority: 9}, {ID: 4, Priority: 1}}
	tiers := accountPriorityTiers(accounts)
	require.Equal(t, [][]Account{{accounts[1]}, {accounts[3]}, {accounts[0], accounts[2]}}, tiers)
	require.Equal(t, int64(1), accounts[0].ID)
	require.Empty(t, accountPriorityTiers(nil))
}

func TestOpenAIStrictPriority(t *testing.T) {
	groupID := int64(24)
	account := func(id int64, priority int) Account {
		return Account{
			ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
			Schedulable: true, Concurrency: 1, Priority: priority, GroupIDs: []int64{groupID},
		}
	}
	for _, tt := range []struct {
		name     string
		sticky   int64
		weighted string
		busy     []int64
		excluded map[int64]struct{}
		want     int64
		wait     bool
	}{
		{name: "direct sticky cannot skip priority", sticky: 3, want: 1},
		{name: "weighted sticky cannot skip priority", sticky: 3, weighted: "true", want: 1},
		{name: "same priority sticky wins", sticky: 2, want: 2},
		{name: "try outside top K before falling back", busy: []int64{1}, want: 2},
		{name: "busy sticky has a free peer", sticky: 1, busy: []int64{1}, want: 2},
		{name: "busy tier spills over", sticky: 1, busy: []int64{1, 2}, want: 3},
		{name: "retry excludes first tier", excluded: map[int64]struct{}{1: {}, 2: {}}, want: 3},
		{name: "all full wait on best tier", sticky: 3, busy: []int64{1, 2, 3}, want: 1, wait: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
			accounts := []Account{account(3, 9), account(1, 0), account(2, 0)}
			accounts[0].Type = AccountTypeOAuth
			accounts[0].Credentials = map[string]any{"plan_type": "plus"}
			cfg := newSchedulerTestSubscriptionPriorityConfig()
			cfg.Gateway.OpenAIWS.LBTopK = 1
			slots := schedulerTestConcurrencyCache{
				acquireResults: map[int64]bool{},
				// Account 2 is outside Top-K and appears full even when its slot is free.
				loadMap: map[int64]*AccountLoadInfo{2: {AccountID: 2, LoadRate: 100, CurrentConcurrency: 1}},
			}
			for _, id := range tt.busy {
				slots.acquireResults[id] = false
			}
			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:priority": tt.sticky}}
			svc := &OpenAIGatewayService{
				accountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts},
				cache:       cache, cfg: cfg,
				rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService("true", tt.weighted, "true"),
				concurrencyService: NewConcurrencyService(slots),
			}
			selectAccount := func(want int64, wait bool) {
				t.Helper()
				result, _, err := svc.SelectAccountWithScheduler(context.Background(), &groupID, "", "priority", "gpt-5.1", tt.excluded, OpenAIUpstreamTransportAny, false)
				require.NoError(t, err)
				require.NotNil(t, result)
				if result.ReleaseFunc != nil {
					defer result.ReleaseFunc()
				}
				require.Equal(t, want, result.Account.ID)
				require.Equal(t, wait, result.WaitPlan != nil)
				require.Equal(t, !wait, result.Acquired)
				if tt.sticky == 3 && want == 1 {
					require.Equal(t, tt.sticky, result.promotedStickyOwner)
				}
				if tt.sticky == 1 && want == 3 {
					require.Empty(t, result.SessionHashForBinding("priority"))
				}
			}
			selectAccount(tt.want, tt.wait)
			if tt.sticky > 0 && (tt.sticky != 3 || tt.wait) {
				require.Equal(t, tt.sticky, cache.sessionBindings["openai:priority"])
			}
			if tt.want == 3 && tt.sticky == 1 {
				slots.acquireResults[1] = true
				selectAccount(1, false)
			}
		})
	}
}
