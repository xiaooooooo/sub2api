package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func accountIDsByPromptTier(groups [][]Account) [][]int64 {
	ids := make([][]int64, len(groups))
	for i, group := range groups {
		for _, account := range group {
			ids[i] = append(ids[i], account.ID)
		}
	}
	return ids
}

func TestPromptCacheProtectedRetryDoesNotRouteOrRebind(t *testing.T) {
	router := &promptRouter{}
	primary := promptTestAccount(1, "primary")
	backup := promptTestAccount(2, "backup")
	group := int64(24)
	start := promptTestContext(router, "{}", 7, "session")
	p := promptFrom(start)
	home := p.exchange(start, promptTarget(&primary, p.model))

	ctx := promptTestContext(router, `{"previous_response_id":"resp_1"}`, 7, "session")
	require.Nil(t, promptRouting(ctx, &group))
	require.False(t, promptCacheShouldFailover429(ctx, &primary, 429))
	failed := &OpenAIForwardResult{}
	retry := &UpstreamFailoverError{StatusCode: 429, RetryableOnSameAccount: true}
	FinishPromptAttempt(ctx, &primary, failed, retry)
	require.Nil(t, failed.PromptCache)
	require.True(t, retry.RetryableOnSameAccount)

	result := &OpenAIForwardResult{UpstreamModel: "actual-model"}
	FinishPromptAttempt(ctx, &backup, result, nil)
	require.NotNil(t, result.PromptCache)
	require.Equal(t, "previous_response_id", result.PromptCache.SkipReason)
	require.Equal(t, "backup", result.PromptCache.CacheDomain)
	require.Equal(t, "actual-model", result.PromptCache.ResolvedModel)
	require.False(t, result.PromptCache.StickyHit)
	require.False(t, result.PromptCache.OverflowUsed)

	next := promptTestContext(router, "{}", 7, "session")
	active := promptFrom(next)
	active.tiers(next, accountPriorityTiers([]Account{primary, backup}), active.model, nil)
	require.Equal(t, home, active.binding)
}

func TestPromptCacheRouted429CooldownDoesNotRebindAndReturnsHome(t *testing.T) {
	router := &promptRouter{}
	accounts := []Account{promptTestAccount(1, "main"), promptTestAccount(2, "backup")}
	ctx := promptTestContext(router, "{}", 7, "429-cooldown-regression")
	p := promptFrom(ctx)
	p.binding = p.exchange(ctx, promptTarget(&accounts[0], p.model))
	p.primary = p.binding

	// A fresh scheduling snapshot can omit a rate-limited primary account.
	// Overflow may borrow the backup, but the durable domain must stay pinned.
	ctx = promptTestContext(router, "{}", 7, "429-cooldown-regression")
	p = promptFrom(ctx)
	groups := p.tiers(ctx, accountPriorityTiers(accounts[1:]), p.model, nil)
	require.Equal(t, [][]int64{{2}}, accountIDsByPromptTier(groups))

	FinishPromptAttempt(ctx, &accounts[1], &OpenAIForwardResult{}, nil)
	require.Equal(t, "main", p.binding.Domain)

	// Once the main domain returns to the snapshot, it resumes first position.
	ctx = promptTestContext(router, "{}", 7, "429-cooldown-regression")
	p = promptFrom(ctx)
	groups = p.tiers(ctx, accountPriorityTiers(accounts), p.model, nil)
	require.Equal(t, [][]int64{{1}}, accountIDsByPromptTier(groups))
	require.Equal(t, "main", p.binding.Domain)
}

func TestPromptCacheOverflowDisabledKeepsPrimaryDomainDuringCooldown(t *testing.T) {
	accounts := []Account{promptTestAccount(1, "main"), promptTestAccount(2, "backup")}
	ctx := promptTestContext(&promptRouter{}, "{}", 7, "overflow-disabled-cooldown")
	p := promptFrom(ctx)
	p.cfg.Overflow = false
	p.loaded = true
	p.binding = promptTarget(&accounts[0], p.model)
	p.primary = p.binding
	p.members = []int64{accounts[0].ID}
	p.retryableFailures = map[int64]struct{}{accounts[0].ID: {}}

	// The scheduler's cooldown-filtered snapshot contains only the backup.
	groups := p.tiers(ctx, accountPriorityTiers(accounts[1:]), p.model, nil)
	require.Empty(t, groups)

	// A cold anchor is also a protected primary before the first durable bind.
	p.loaded = true
	p.binding = promptBinding{}
	p.primary = promptTarget(&accounts[0], p.model)
	groups = p.tiers(ctx, accountPriorityTiers(accounts[1:]), p.model, nil)
	require.Empty(t, groups)
}

func TestPromptCacheTemporary5xxUsesSameDomainFirstWithoutRebinding(t *testing.T) {
	accounts := []Account{
		promptTestAccount(1, "main"),
		promptTestAccount(2, "main"),
		promptTestAccount(3, "backup"),
	}
	ctx := promptTestContext(&promptRouter{}, "{}", 7, "temporary-5xx-regression")
	p := promptFrom(ctx)
	p.cfg.Overflow = false
	p.loaded = true
	p.binding = promptTarget(&accounts[0], p.model)
	p.primary = p.binding
	p.members = []int64{accounts[0].ID, accounts[1].ID}

	groups := p.tiers(ctx, accountPriorityTiers(accounts), p.model, nil)
	require.Equal(t, [][]int64{{1, 2}}, accountIDsByPromptTier(groups))

	FinishPromptAttempt(ctx, &accounts[0], nil, &UpstreamFailoverError{StatusCode: 503})
	require.False(t, p.tripped)
	require.True(t, p.transientFailure)

	// Another matching key in the pinned domain is attempted before the backup.
	groups = p.tiers(ctx, accountPriorityTiers(accounts[1:]), p.model, nil)
	require.Equal(t, [][]int64{{2}, {3}}, accountIDsByPromptTier(groups))

	FinishPromptAttempt(ctx, &accounts[2], &OpenAIForwardResult{}, nil)
	require.False(t, p.tripped)
	require.Equal(t, "main", p.binding.Domain)

	// A subsequent scheduling pass still places a recovered primary first.
	groups = p.tiers(ctx, accountPriorityTiers(accounts), p.model, nil)
	require.Equal(t, [][]int64{{1, 2}, {3}}, accountIDsByPromptTier(groups))
	require.Equal(t, "main", p.binding.Domain)
}

func TestPromptCacheCapacityFallbackStateIsScopedToSelection(t *testing.T) {
	groupID := int64(24)
	accounts := []Account{promptTestAccount(1, "main"), promptTestAccount(2, "backup")}
	ctx := promptTestContext(&promptRouter{}, "{}", 7, "capacity-fallback-regression")
	p := promptFrom(ctx)
	p.cfg.Overflow = false
	p.loaded = true
	p.binding = promptTarget(&accounts[0], p.model)
	p.primary = p.binding
	p.members = []int64{accounts[0].ID}

	svc := &OpenAIGatewayService{
		accountRepo: schedulerTestOpenAIAccountRepo{accounts: accounts},
		cfg:         newSchedulerTestSubscriptionPriorityConfig(),
	}
	var selectedTiers [][]int64
	selection, _, err := svc.selectByAccountPriority(ctx, OpenAIAccountScheduleRequest{
		GroupID: &groupID, RequestedModel: p.model,
	}, func(tierCtx context.Context) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		tier := openAIAccountPriorityTierFromContext(tierCtx)
		require.NotNil(t, tier)
		ids := make([]int64, 0, len(tier.accounts))
		for _, account := range tier.accounts {
			ids = append(ids, account.ID)
		}
		selectedTiers = append(selectedTiers, ids)
		if tier.contains(accounts[0].ID) {
			return &AccountSelectionResult{
				Account:  &accounts[0],
				WaitPlan: &AccountWaitPlan{AccountID: accounts[0].ID},
			}, OpenAIAccountScheduleDecision{}, nil
		}
		return &AccountSelectionResult{Account: &accounts[1], Acquired: true}, OpenAIAccountScheduleDecision{}, nil
	})

	require.NoError(t, err)
	require.NotNil(t, selection)
	require.Equal(t, int64(2), selection.Account.ID)
	require.Equal(t, [][]int64{{1}, {2}}, selectedTiers)
	require.False(t, p.capacityFallback)
	require.Nil(t, p.attempted)
	require.Equal(t, "main", p.binding.Domain)
}

func TestPromptCacheNoAnchorGatewayCapacityAttemptsEachAccountOnce(t *testing.T) {
	for _, test := range []struct {
		name           string
		secondPriority int
	}{
		{name: "peers", secondPriority: 1},
		{name: "priority_tiers", secondPriority: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			groupID := int64(24)
			accounts := []Account{promptTestAccount(1, "main"), promptTestAccount(2, "backup")}
			accounts[1].Priority = test.secondPriority
			ctx := promptTestContext(&promptRouter{}, "{}", 7, t.Name())
			p := promptFrom(ctx)
			p.cfg.ColdAnchor = false
			var attemptedIDs []int64
			svc := &GatewayService{
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{
					acquireResults: map[int64]bool{1: false, 2: false},
					acquiredIDs:    &attemptedIDs,
				}),
			}

			selection, err := svc.selectGatewayPriority(ctx, gatewayPriorityRequest{
				groupID: &groupID, platform: PlatformOpenAI, model: p.model,
			}, accounts, svc.schedulingConfig())

			require.NoError(t, err)
			require.NotNil(t, selection)
			require.NotNil(t, selection.Account)
			require.False(t, selection.Acquired)
			require.NotNil(t, selection.WaitPlan)
			require.Equal(t, selection.Account.ID, selection.WaitPlan.AccountID)
			// Each failed acquisition appends one candidate to the gateway wait list.
			require.ElementsMatch(t, []int64{1, 2}, attemptedIDs)
			require.Empty(t, p.primary.Domain)
			require.Empty(t, p.binding.Domain)
			require.False(t, p.capacityFallback)
			require.Nil(t, p.attempted)
		})
	}
}

func TestPromptCacheNoAnchorOpenAICapacityAttemptsEachAccountOnce(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
	for _, test := range []struct {
		name             string
		secondPriority   int
		advanced         bool
		expectedAttempts int
	}{
		{name: "legacy_peers", secondPriority: 1, expectedAttempts: 1},
		{name: "legacy_priority_tiers", secondPriority: 2, expectedAttempts: 2},
		{name: "advanced_priority_tiers", secondPriority: 2, advanced: true, expectedAttempts: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			groupID := int64(24)
			accounts := []Account{promptTestAccount(1, "main"), promptTestAccount(2, "backup")}
			accounts[1].Priority = test.secondPriority
			ctx := promptTestContext(&promptRouter{}, "{}", 7, t.Name())
			p := promptFrom(ctx)
			p.cfg.ColdAnchor = false
			var attemptedIDs []int64
			cfg := newSchedulerTestSubscriptionPriorityConfig()
			cfg.Gateway.OpenAIWS.LBTopK = 2
			advancedEnabled := "false"
			if test.advanced {
				advancedEnabled = "true"
			}
			svc := &OpenAIGatewayService{
				accountRepo:      schedulerTestOpenAIAccountRepo{accounts: accounts},
				cfg:              cfg,
				rateLimitService: newOpenAIAdvancedSchedulerRateLimitService(advancedEnabled),
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{
					acquireResults: map[int64]bool{1: false, 2: false},
					acquiredIDs:    &attemptedIDs,
				}),
			}

			selection, _, err := svc.SelectAccountWithScheduler(
				ctx, &groupID, "", "", p.model, nil, OpenAIUpstreamTransportAny, false,
			)

			require.NoError(t, err)
			require.NotNil(t, selection)
			require.NotNil(t, selection.Account)
			require.False(t, selection.Acquired)
			require.NotNil(t, selection.WaitPlan)
			require.Equal(t, selection.Account.ID, selection.WaitPlan.AccountID)
			if test.expectedAttempts == 1 {
				// The legacy scheduler tries one peer before returning its wait plan.
				require.Len(t, attemptedIDs, 1)
				require.Contains(t, []int64{1, 2}, attemptedIDs[0])
			} else {
				require.ElementsMatch(t, []int64{1, 2}, attemptedIDs)
			}
			require.Empty(t, p.primary.Domain)
			require.Empty(t, p.binding.Domain)
			require.False(t, p.capacityFallback)
			require.Nil(t, p.attempted)
		})
	}
}

func TestPromptCacheNoAnchorOpenAIPreservesAdvancedPeerRefresh(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
	for _, test := range []struct {
		name          string
		promptRouting bool
	}{
		{name: "without_prompt_routing"},
		{name: "without_anchor", promptRouting: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			groupID := int64(24)
			model := "gpt-5.1"
			accounts := []Account{promptTestAccount(1, "main"), promptTestAccount(2, "backup")}
			ctx := context.Background()
			if test.promptRouting {
				ctx = promptTestContext(&promptRouter{}, "{}", 7, t.Name())
				promptFrom(ctx).cfg.ColdAnchor = false
			}
			var attemptedIDs []int64
			cfg := newSchedulerTestSubscriptionPriorityConfig()
			cfg.Gateway.OpenAIWS.LBTopK = 2
			svc := &OpenAIGatewayService{
				accountRepo:      schedulerTestOpenAIAccountRepo{accounts: accounts},
				cfg:              cfg,
				rateLimitService: newOpenAIAdvancedSchedulerRateLimitService("true"),
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{
					acquireResults: map[int64]bool{1: false, 2: false},
					acquiredIDs:    &attemptedIDs,
				}),
			}

			selection, _, err := svc.SelectAccountWithScheduler(
				ctx, &groupID, "", "", model, nil, OpenAIUpstreamTransportAny, false,
			)

			require.NoError(t, err)
			require.NotNil(t, selection)
			require.NotNil(t, selection.Account)
			require.False(t, selection.Acquired)
			require.NotNil(t, selection.WaitPlan)
			require.Equal(t, selection.Account.ID, selection.WaitPlan.AccountID)
			// One advanced selection probes peers, refreshes load, then probes again.
			// Prompt routing without an anchor must preserve that single selection.
			require.ElementsMatch(t, []int64{1, 2, 1, 2}, attemptedIDs)
			scheduler := svc.getOpenAIAccountScheduler(ctx)
			require.NotNil(t, scheduler)
			require.Equal(t, int64(1), scheduler.SnapshotMetrics().SelectTotal)
			if p := promptFrom(ctx); p != nil {
				require.Empty(t, p.primary.Domain)
				require.Empty(t, p.binding.Domain)
				require.False(t, p.capacityFallback)
				require.Nil(t, p.attempted)
			}
		})
	}
}
