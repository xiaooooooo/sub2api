package service

import (
	"context"
	"errors"
)

// One request can go through several image-size passes and legacy retries.
// Share one snapshot across them so that hints and load balancing use the same tier.
type openAIAccountPriorityTier struct {
	accounts        []Account
	stickyID        int64
	multiple        bool
	preserveBinding bool
}

type openAIAccountPriorityKey struct{}

func openAIAccountPriorityTierFromContext(ctx context.Context) *openAIAccountPriorityTier {
	tier, _ := ctx.Value(openAIAccountPriorityKey{}).(*openAIAccountPriorityTier)
	return tier
}

func (tier *openAIAccountPriorityTier) contains(id int64) bool {
	if id <= 0 {
		return false
	}
	for i := range tier.accounts {
		if tier.accounts[i].ID == id {
			return true
		}
	}
	return false
}

// Only promote the observed owner, never an unrelated concurrent binding.
func (tier *openAIAccountPriorityTier) promotedOwner(accountID int64) int64 {
	if tier == nil || !tier.multiple || tier.preserveBinding || tier.stickyID <= 0 || tier.contains(tier.stickyID) || !tier.contains(accountID) {
		return 0
	}
	return tier.stickyID
}

func openAIPriorityGroups(groups [][]Account, stickyID int64) []openAIAccountPriorityTier {
	if len(groups) == 0 {
		return []openAIAccountPriorityTier{{}}
	}
	tiers := make([]openAIAccountPriorityTier, len(groups))
	preserve := false
	for i, group := range groups {
		tiers[i] = openAIAccountPriorityTier{accounts: group, stickyID: stickyID, multiple: len(groups) > 1, preserveBinding: preserve}
		// A temporary spill to a lower priority must not
		// replace the session owner, including after waiting for a slot.
		if tiers[i].multiple && tiers[i].contains(stickyID) {
			preserve = true
		}
	}
	return tiers
}

func (s *OpenAIGatewayService) priorityStickyOwner(ctx context.Context, req OpenAIAccountScheduleRequest, accounts []Account) int64 {
	if req.SessionHash == "" || s.cache == nil {
		return 0
	}
	id, err := s.getStickySessionAccountID(ctx, req.GroupID, req.SessionHash)
	if err != nil || id <= 0 {
		return 0
	}
	for i := range accounts {
		if accounts[i].ID == id {
			// A disabled owner can still appear in a stale scheduling snapshot.
			if !accounts[i].IsActive() || !accounts[i].Schedulable {
				if !preserveOpenAIGuardianParentBinding(ctx, req.SessionHash) {
					_ = s.deleteOpenAIStickyIfBound(ctx, req.GroupID, req.SessionHash, id)
				}
				return 0
			}
			// An endpoint the owner cannot serve may establish its own binding.
			if !accountSupportsOpenAICapabilities(&accounts[i], req.RequiredCapability, req.RequiredImageCapability) {
				return 0
			}
			// An unsupported model alone is a temporary spillover. Do not
			// preserve an owner already ineligible for other reasons.
			if !openAISchedulingModelSupported(ctx, &accounts[i], req.RequestedModel, req.RequireCompact) && !s.shouldPreserveStickyForRequest(ctx, &accounts[i], req) {
				return 0
			}
			return id
		}
	}
	// The tier filters skip direct sticky lookups for absent owners. Preserve
	// temporary exclusions and clear a confirmed stale binding just as before.
	if _, excluded := req.ExcludedIDs[id]; excluded || preserveOpenAIGuardianParentBinding(ctx, req.SessionHash) {
		return 0
	}
	owner, err := s.getSchedulableAccount(ctx, id)
	if owner != nil && compositePoolPlatformDenied(ctx, owner.Platform) {
		return 0
	}
	stale := err == nil && owner != nil && (!owner.IsActive() || !owner.Schedulable ||
		!openAISchedulingPlatformMatchesAccount(ctx, owner, req.Platform) ||
		!s.openAIAccountMatchesSchedulingGroup(owner, req.GroupID))
	if errors.Is(err, ErrAccountNotFound) || stale {
		_ = s.deleteOpenAIStickyIfBound(ctx, req.GroupID, req.SessionHash, id)
	}
	return 0
}

func (s *OpenAIGatewayService) selectByAccountPriority(ctx context.Context, req OpenAIAccountScheduleRequest, selectTier openAIAccountSelectFunc) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	accounts, err := s.listSchedulableAccounts(ctx, req.GroupID, req.Platform)
	if err != nil {
		return nil, OpenAIAccountScheduleDecision{}, err
	}
	var stickyID int64
	router := promptRouting(ctx, req.GroupID)
	if router != nil {
		previousCapacityFallback := router.capacityFallback
		previousAttempted := router.attempted
		router.capacityFallback = false
		router.attempted = nil
		defer func() {
			router.capacityFallback = previousCapacityFallback
			router.attempted = previousAttempted
		}()
	}
	groups := router.tiers(ctx, accountPriorityTiers(accounts), req.RequestedModel, req.ExcludedIDs)
	if len(groups) == 0 && len(accounts) > 0 {
		return nil, OpenAIAccountScheduleDecision{}, ErrNoAvailableAccounts
	}
	if router == nil && hasMultipleAccountPriorities(accounts) {
		stickyID = s.priorityStickyOwner(ctx, req, accounts)
	}
	var waiting *AccountSelectionResult
	var waitDecision, decision OpenAIAccountScheduleDecision
	var lastErr error
	passes := 1
	if router != nil && router.primary.Domain != "" {
		passes = 2
	}
	for pass := 0; pass < passes; pass++ {
		if pass > 0 {
			if waiting == nil {
				break
			}
			router.capacityFallback = true
			groups = router.tiers(ctx, accountPriorityTiers(accounts), req.RequestedModel, req.ExcludedIDs)
		}
		for _, tier := range openAIPriorityGroups(groups, stickyID) {
			if ctx.Err() != nil {
				return nil, decision, ctx.Err()
			}
			selection, d, err := selectTier(context.WithValue(ctx, openAIAccountPriorityKey{}, &tier))
			if !tier.multiple {
				if router != nil && err == nil && selection != nil && selection.Account != nil && !selection.Acquired && selection.WaitPlan != nil {
					router.markAttempted(selection.Account.ID)
					if waiting == nil {
						waiting, waitDecision = selection, d
					}
					continue
				}
				return selection, d, err
			}
			if err != nil {
				if !errors.Is(err, ErrNoAvailableAccounts) && !errors.Is(err, ErrNoAvailableCompactAccounts) {
					return nil, d, err
				}
				if lastErr == nil || errors.Is(err, ErrNoAvailableCompactAccounts) {
					lastErr, decision = err, d
				}
				continue
			}
			if selection == nil || selection.Account == nil {
				continue
			}
			if router != nil {
				if tier.multiple {
					for i := range tier.accounts {
						router.markAttempted(tier.accounts[i].ID)
					}
				} else {
					router.markAttempted(selection.Account.ID)
				}
			}
			selection.promotedStickyOwner = tier.promotedOwner(selection.Account.ID)
			if tier.preserveBinding {
				selection.preserveStickyBinding = true
			}
			if selection.Acquired || selection.WaitPlan == nil || d.Layer == openAIAccountScheduleLayerPreviousResponse {
				return selection, d, nil
			}
			if waiting == nil {
				waiting, waitDecision = selection, d
			}
		}
	}
	if waiting != nil {
		// Sequential legacy routing binds its queued choice eagerly. Only do
		// that once the final queue is known and no lower tier has capacity.
		if !waiting.ProfitGateActive() && !s.schedulingConfig().LoadBatchEnabled && s.getOpenAIAccountScheduler(ctx) == nil {
			s.bindLegacyStickyCandidate(ctx, req.GroupID, waiting.SessionHashForBinding(req.SessionHash), waiting.Account, req.RequiredTransport)
		}
		return waiting, waitDecision, nil
	}
	return nil, decision, lastErr
}
