//go:build unit

package service

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type anthropicWindowLimitRepo struct {
	mockAccountRepoForGemini
	rateLimitCalls          int
	tempUnschedCalls        int
	lastRateLimitReset      time.Time
	modelRateLimitCalls     int
	lastModelRateLimitScope string
	lastModelRateLimitReset time.Time
	sessionWindowCalls      int
	lastExtraUpdates        map[string]any
}

func (r *anthropicWindowLimitRepo) SetRateLimited(_ context.Context, _ int64, resetAt time.Time) error {
	r.rateLimitCalls++
	r.lastRateLimitReset = resetAt
	return nil
}

func (r *anthropicWindowLimitRepo) SetTempUnschedulable(_ context.Context, _ int64, _ time.Time, _ string) error {
	r.tempUnschedCalls++
	return nil
}

func (r *anthropicWindowLimitRepo) SetModelRateLimit(_ context.Context, _ int64, scope string, resetAt time.Time, _ ...string) error {
	r.modelRateLimitCalls++
	r.lastModelRateLimitScope = scope
	r.lastModelRateLimitReset = resetAt
	return nil
}

func (r *anthropicWindowLimitRepo) UpdateSessionWindow(_ context.Context, _ int64, _, _ *time.Time, _ string) error {
	r.sessionWindowCalls++
	return nil
}

func (r *anthropicWindowLimitRepo) UpdateExtra(_ context.Context, _ int64, updates map[string]any) error {
	r.lastExtraUpdates = updates
	return nil
}

func anthropicAccountWithTemp429Rule() *Account {
	return &Account{
		ID:       42,
		Type:     AccountTypeOAuth,
		Platform: PlatformAnthropic,
		Credentials: map[string]any{
			"temp_unschedulable_enabled": true,
			"temp_unschedulable_rules": []any{
				map[string]any{
					"error_code":       float64(http.StatusTooManyRequests),
					"keywords":         []any{"rate limit"},
					"duration_minutes": float64(10),
				},
			},
		},
	}
}

func TestHandleUpstreamError_AnthropicWindowLimitPreemptsTempUnschedRule(t *testing.T) {
	resetAt := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "1.02")
	headers.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(resetAt.Unix(), 10))

	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := anthropicAccountWithTemp429Rule()

	svc.HandleUpstreamError(
		context.Background(),
		account,
		http.StatusTooManyRequests,
		headers,
		[]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`),
	)

	require.Zero(t, repo.tempUnschedCalls, "official Anthropic window limits should not be shortened by local temp-unsched rules")
	require.Equal(t, 1, repo.rateLimitCalls)
	require.Equal(t, resetAt, repo.lastRateLimitReset)
}

// fable429Headers 构造 7d_oi（Fable 专属 7d 窗口）触发 429 的完整响应头，
// 数值取自真实抓包（5h/7d 均 allowed，仅 7d_oi rejected）。
func fable429Headers(reset5h, resetOI time.Time) http.Header {
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(reset5h.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-5h-status", "allowed")
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "0.41")
	headers.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(resetOI.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-7d-status", "allowed")
	headers.Set("anthropic-ratelimit-unified-7d-utilization", "0.56")
	headers.Set("anthropic-ratelimit-unified-7d_oi-reset", strconv.FormatInt(resetOI.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-7d_oi-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-7d_oi-surpassed-threshold", "1.0")
	headers.Set("anthropic-ratelimit-unified-7d_oi-utilization", "1.0")
	headers.Set("anthropic-ratelimit-unified-fallback-percentage", "0.5")
	headers.Set("anthropic-ratelimit-unified-overage-disabled-reason", "org_level_disabled")
	headers.Set("anthropic-ratelimit-unified-overage-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-representative-claim", "seven_day_overage_included")
	headers.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(resetOI.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-status", "rejected")
	return headers
}

func TestHandleUpstreamError_Anthropic7dOiOnlyMarksModelRateLimit(t *testing.T) {
	now := time.Now()
	reset5h := now.Add(2 * time.Hour).Truncate(time.Second)
	resetOI := now.Add(80 * time.Hour).Truncate(time.Second)
	headers := fable429Headers(reset5h, resetOI)

	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := anthropicAccountWithTemp429Rule()

	shouldDisable := svc.HandleUpstreamError(
		context.Background(),
		account,
		http.StatusTooManyRequests,
		headers,
		[]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`),
		"claude-fable-5",
	)

	require.False(t, shouldDisable)
	require.Zero(t, repo.rateLimitCalls, "7d_oi (Fable-only) window must not mark the whole account rate limited")
	require.Zero(t, repo.tempUnschedCalls, "7d_oi window must not trigger local temp-unsched rules")
	require.Zero(t, repo.sessionWindowCalls, "7d_oi window must not rewrite the 5h session window as rejected")
	require.Equal(t, 1, repo.modelRateLimitCalls)
	require.Equal(t, anthropicFableRateLimitKey, repo.lastModelRateLimitScope)
	require.Equal(t, resetOI, repo.lastModelRateLimitReset)

	// 429 响应头也要被动采样，避免 7d F 进度条在限流期内冻结在旧值
	require.NotNil(t, repo.lastExtraUpdates)
	require.Equal(t, 1.0, repo.lastExtraUpdates["passive_usage_7d_oi_utilization"])
	require.Equal(t, resetOI.Unix(), repo.lastExtraUpdates["passive_usage_7d_oi_reset"])
	require.Equal(t, 0.41, repo.lastExtraUpdates["session_window_utilization"])
}

func TestHandleUpstreamError_AnthropicFableCreditsRequiredOnlyMarksModelRateLimit(t *testing.T) {
	resetAt := time.Now().Add(29 * 24 * time.Hour).Truncate(time.Second)
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(resetAt.Unix(), 10))

	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
	body := []byte(`{"type":"error","error":{"details":{"error_code":"credits_required","model":"claude-fable-5","disabled_reason":"org_level_disabled"},"message":"Usage credits are required for this model."}}`)

	shouldDisable := svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, body, "claude-fable-5")

	require.False(t, shouldDisable)
	require.Zero(t, repo.rateLimitCalls, "Fable entitlement failure must not rate limit the whole account")
	require.Zero(t, repo.sessionWindowCalls, "Fable entitlement failure must not rewrite the shared session window")
	require.Equal(t, 1, repo.modelRateLimitCalls)
	require.Equal(t, anthropicFableRateLimitKey, repo.lastModelRateLimitScope)
	require.Equal(t, resetAt, repo.lastModelRateLimitReset)
}

func TestHandleUpstreamError_AnthropicFableCreditsRequiredFallsBackToRequestedModel(t *testing.T) {
	startedAt := time.Now()
	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
	body := []byte(`{"type":"error","error":{"details":{"error_code":"credits_required"},"message":"Usage credits are required for this model."}}`)

	svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, http.Header{}, body, "claude-fable-5[1m]")

	require.Zero(t, repo.rateLimitCalls)
	require.Equal(t, 1, repo.modelRateLimitCalls)
	require.Equal(t, anthropicFableRateLimitKey, repo.lastModelRateLimitScope)
	require.True(t, repo.lastModelRateLimitReset.After(startedAt))
}

func TestHandleUpstreamError_AnthropicNonFableCreditsRequiredKeepsLegacyBehavior(t *testing.T) {
	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(resetAt.Unix(), 10))

	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
	body := []byte(`{"type":"error","error":{"details":{"error_code":"credits_required","model":"claude-opus-5"},"message":"Usage credits are required for this model."}}`)

	svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, body, "claude-opus-5")

	require.Zero(t, repo.modelRateLimitCalls)
	require.Equal(t, 1, repo.rateLimitCalls)
	require.Equal(t, resetAt, repo.lastRateLimitReset)
}

func TestHandleUpstreamError_AnthropicSharedWindowStillWinsWithFableCreditsRequired(t *testing.T) {
	now := time.Now()
	reset5h := now.Add(2 * time.Hour).Truncate(time.Second)
	reset7d := now.Add(80 * time.Hour).Truncate(time.Second)
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-5h-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "1.0")
	headers.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(reset5h.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-7d-status", "allowed")
	headers.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(reset7d.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(reset5h.Unix(), 10))

	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
	body := []byte(`{"type":"error","error":{"details":{"error_code":"credits_required","model":"claude-fable-5"}}}`)

	svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, body, "claude-fable-5")

	require.Equal(t, 1, repo.modelRateLimitCalls, "Fable-specific failure should still be recorded")
	require.Equal(t, 1, repo.rateLimitCalls, "an explicitly rejected shared window must still rate limit the account")
	require.Equal(t, reset5h, repo.lastRateLimitReset)
}

func TestHandleUpstreamError_AnthropicFableCreditsResetStaysModelScoped(t *testing.T) {
	const prefix = "anthropic-ratelimit-unified-"
	now := time.Now().Truncate(time.Second)
	reset5h := now.Add(2 * time.Hour)
	reset7d := now.Add(24 * time.Hour)
	fableReset := now.Add(6 * 24 * time.Hour)
	body := []byte(`{"type":"error","error":{"details":{"error_code":"credits_required","model":"claude-fable-5"}}}`)
	for _, tc := range []struct {
		name, raw5h, raw7d string
		wantAccountReset   time.Time
	}{
		{name: "missing shared resets"},
		{name: "invalid and expired resets", raw5h: "invalid", raw7d: strconv.FormatInt(now.Add(-time.Minute).Unix(), 10)},
		{name: "only 5h reset valid", raw5h: strconv.FormatInt(reset5h.Unix(), 10), wantAccountReset: reset5h},
		{name: "only 7d reset valid", raw7d: strconv.FormatInt(reset7d.Unix(), 10), wantAccountReset: reset7d},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			headers.Set(prefix+"reset", strconv.FormatInt(fableReset.Unix(), 10))
			headers.Set(prefix+"5h-status", "rejected")
			headers.Set(prefix+"7d-utilization", "1.0")
			if tc.raw5h != "" {
				headers.Set(prefix+"5h-reset", tc.raw5h)
			}
			if tc.raw7d != "" {
				headers.Set(prefix+"7d-reset", tc.raw7d)
			}

			repo := &anthropicWindowLimitRepo{}
			svc := NewRateLimitService(repo, nil, nil, nil, nil)
			account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
			svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, body)

			require.Equal(t, 1, repo.modelRateLimitCalls)
			require.Equal(t, anthropicFableRateLimitKey, repo.lastModelRateLimitScope)
			require.Equal(t, fableReset, repo.lastModelRateLimitReset)
			if tc.wantAccountReset.IsZero() {
				require.Zero(t, repo.rateLimitCalls)
			} else {
				require.Equal(t, 1, repo.rateLimitCalls)
				require.Equal(t, tc.wantAccountReset, repo.lastRateLimitReset)
			}
			require.Zero(t, repo.sessionWindowCalls)
		})
	}
}

func TestHandleUpstreamError_AnthropicFableSharedWeekRequiresExhaustion(t *testing.T) {
	const prefix = "anthropic-ratelimit-unified-"
	now := time.Now().Truncate(time.Second)
	reset5h := now.Add(2 * time.Hour)
	resetFable := now.Add(3 * time.Hour)
	reset7d := now.Add(6 * 24 * time.Hour)
	credits := []byte(`{"error":{"details":{"error_code":"credits_required","model":"claude-fable-5"}}}`)
	for _, source := range []string{"credits_required", "7d_oi"} {
		for _, tc := range []struct {
			name, status, usage, threshold string
			exhausted5h                    bool
			wantAccountReset               time.Time
		}{
			{name: "status only", status: "rejected"},
			{name: "status with low usage", status: "rejected", usage: "0.25", threshold: "false"},
			{name: "status with exhausted 5h", status: "rejected", exhausted5h: true, wantAccountReset: reset5h},
			{name: "allowed", status: "allowed", usage: "0.25"},
			{name: "only 5h exhausted", status: "allowed", usage: "0.25", exhausted5h: true, wantAccountReset: reset5h},
			{name: "both exhausted", status: "rejected", usage: "1.0", exhausted5h: true, wantAccountReset: reset7d},
			{name: "threshold exceeded", status: "rejected", threshold: "true", wantAccountReset: reset7d},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				headers := http.Header{}
				headers.Set(prefix+"reset", strconv.FormatInt(resetFable.Unix(), 10))
				headers.Set(prefix+"5h-reset", strconv.FormatInt(reset5h.Unix(), 10))
				headers.Set(prefix+"5h-status", "allowed")
				if tc.exhausted5h {
					headers.Set(prefix+"5h-status", "rejected")
				}
				headers.Set(prefix+"7d-reset", strconv.FormatInt(reset7d.Unix(), 10))
				headers.Set(prefix+"7d-status", tc.status)
				if tc.usage != "" {
					headers.Set(prefix+"7d-utilization", tc.usage)
				}
				if tc.threshold != "" {
					headers.Set(prefix+"7d-surpassed-threshold", tc.threshold)
				}
				var body []byte
				if source == "credits_required" {
					body = credits
				} else {
					headers.Set(prefix+"7d_oi-status", "rejected")
					headers.Set(prefix+"7d_oi-reset", strconv.FormatInt(resetFable.Unix(), 10))
				}
				original := headers.Clone()
				repo := &anthropicWindowLimitRepo{}
				svc := NewRateLimitService(repo, nil, nil, nil, nil)
				account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
				svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, body, "claude-fable-5")

				require.Equal(t, original, headers)
				require.Equal(t, 1, repo.modelRateLimitCalls)
				require.Equal(t, anthropicFableRateLimitKey, repo.lastModelRateLimitScope)
				require.Equal(t, resetFable, repo.lastModelRateLimitReset)
				require.Zero(t, repo.sessionWindowCalls)
				require.Equal(t, tc.wantAccountReset, repo.lastRateLimitReset)
			})
		}
	}
}

func TestHandleUpstreamError_AnthropicFableSharedWeekResetIsolation(t *testing.T) {
	const prefix = "anthropic-ratelimit-unified-"
	now := time.Now().Truncate(time.Second)
	weekReset := now.Add(6 * 24 * time.Hour)
	modelReset := now.Add(3 * time.Hour)
	for _, tc := range []struct {
		name                   string
		fableUsage, aggregate  string
		wantAccount, wantModel time.Time
	}{
		{name: "ordinary rejection", wantAccount: weekReset},
		{name: "Fable still available", fableUsage: "0.25", wantAccount: weekReset},
		{name: "Fable aggregate reset", fableUsage: "1.0", aggregate: strconv.FormatInt(modelReset.Unix(), 10), wantModel: modelReset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			headers.Set(prefix+"7d-status", "rejected")
			headers.Set(prefix+"7d-reset", strconv.FormatInt(weekReset.Unix(), 10))
			if tc.fableUsage != "" {
				headers.Set(prefix+"7d_oi-utilization", tc.fableUsage)
			}
			if tc.aggregate != "" {
				headers.Set(prefix+"reset", tc.aggregate)
			}
			repo := &anthropicWindowLimitRepo{}
			svc := NewRateLimitService(repo, nil, nil, nil, nil)
			account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
			svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, nil, "claude-fable-5")
			require.Equal(t, tc.wantAccount, repo.lastRateLimitReset)
			require.Equal(t, tc.wantModel, repo.lastModelRateLimitReset)
			require.Zero(t, repo.sessionWindowCalls)
		})
	}
}

func TestHandleUpstreamError_AnthropicFableSharedWeekWithoutModelReset(t *testing.T) {
	const prefix = "anthropic-ratelimit-unified-"
	now := time.Now().Truncate(time.Second)
	weekReset := now.Add(6 * 24 * time.Hour)
	shortReset := now.Add(2 * time.Hour)
	for _, tc := range []struct {
		name      string
		extra     map[string]string
		wantReset time.Time // Zero means the configured short cooldown.
	}{
		{name: "Fable reset missing", wantReset: weekReset},
		{name: "Fable reset invalid", extra: map[string]string{"7d_oi-reset": "invalid", "reset": "invalid"}, wantReset: weekReset},
		{
			name: "earlier shared reset",
			extra: map[string]string{
				"5h-status": "allowed",
				"5h-reset":  strconv.FormatInt(shortReset.Unix(), 10),
			},
			wantReset: shortReset,
		},
		{name: "5h rejected without reset", extra: map[string]string{"5h-status": "rejected"}, wantReset: weekReset},
		{name: "5h exhausted without reset", extra: map[string]string{"5h-utilization": "1.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			headers.Set(prefix+"7d-status", "rejected")
			headers.Set(prefix+"7d-reset", strconv.FormatInt(weekReset.Unix(), 10))
			headers.Set(prefix+"7d_oi-utilization", "1.0")
			for key, value := range tc.extra {
				headers.Set(prefix+key, value)
			}
			original := headers.Clone()
			repo := &anthropicWindowLimitRepo{}
			svc := NewRateLimitService(repo, nil, nil, nil, nil)
			account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
			before := time.Now()
			svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, nil, "claude-fable-5")
			after := time.Now()

			require.Equal(t, original, headers)
			require.Zero(t, repo.modelRateLimitCalls)
			require.Equal(t, 1, repo.rateLimitCalls)
			if tc.wantReset.IsZero() {
				cooldown := time.Duration(defaultRateLimit429CooldownSeconds) * time.Second
				require.WithinRange(t, repo.lastRateLimitReset, before.Add(cooldown), after.Add(cooldown))
				require.Zero(t, repo.sessionWindowCalls)
				return
			}
			require.Equal(t, tc.wantReset, repo.lastRateLimitReset)
			require.Equal(t, 1, repo.sessionWindowCalls)
		})
	}
}

func TestHandleUpstreamError_AnthropicFableSharedWeekAppliesTempRuleBeforeFallback(t *testing.T) {
	const prefix = "anthropic-ratelimit-unified-"
	headers := http.Header{}
	headers.Set(prefix+"7d-status", "rejected")
	headers.Set(prefix+"7d-reset", strconv.FormatInt(time.Now().Add(6*24*time.Hour).Unix(), 10))
	headers.Set(prefix+"7d_oi-status", "rejected")
	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := anthropicAccountWithTemp429Rule()
	body := []byte(`{"error":{"message":"rate limit"}}`)
	matched := svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, body, "claude-fable-5")

	require.True(t, matched)
	require.Equal(t, 1, repo.modelRateLimitCalls)
	require.Equal(t, "claude-fable-5", repo.lastModelRateLimitScope)
	require.Zero(t, repo.rateLimitCalls)
	require.Zero(t, repo.sessionWindowCalls)
}

func TestHandleUpstreamError_AnthropicFableSharedWeekKeepsFallback(t *testing.T) {
	const prefix = "anthropic-ratelimit-unified-"
	for _, reset := range []string{"", "invalid"} {
		t.Run("reset="+reset, func(t *testing.T) {
			headers := http.Header{}
			headers.Set(prefix+"5h-status", "allowed")
			headers.Set(prefix+"5h-reset", strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10))
			headers.Set(prefix+"7d-status", "rejected")
			headers.Set(prefix+"7d_oi-status", "rejected")
			if reset != "" {
				headers.Set(prefix+"7d-reset", reset)
				headers.Set(prefix+"7d_oi-reset", reset)
				headers.Set(prefix+"reset", reset)
			}
			repo := &anthropicWindowLimitRepo{}
			svc := NewRateLimitService(repo, nil, nil, nil, nil)
			account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
			before := time.Now()
			svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, nil, "claude-fable-5")
			after := time.Now()

			cooldown := time.Duration(defaultRateLimit429CooldownSeconds) * time.Second
			require.Equal(t, 1, repo.rateLimitCalls)
			require.WithinRange(t, repo.lastRateLimitReset, before.Add(cooldown), after.Add(cooldown))
			require.Zero(t, repo.modelRateLimitCalls)
			require.Zero(t, repo.sessionWindowCalls)
		})
	}
}

func TestHandleUpstreamError_Anthropic5hWindowStillWinsOver7dOi(t *testing.T) {
	// 5h 窗口 rejected 时必须仍按账号级限流处理（用 5h reset），同时记录 Fable 模型限流。
	now := time.Now()
	reset5h := now.Add(2 * time.Hour).Truncate(time.Second)
	resetOI := now.Add(80 * time.Hour).Truncate(time.Second)
	headers := fable429Headers(reset5h, resetOI)
	headers.Set("anthropic-ratelimit-unified-5h-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "1.0")

	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}

	svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, nil, "claude-fable-5")

	require.Equal(t, 1, repo.rateLimitCalls, "exhausted 5h window must still rate limit the account")
	require.Equal(t, reset5h, repo.lastRateLimitReset)
	require.Equal(t, 1, repo.modelRateLimitCalls)
	require.Equal(t, anthropicFableRateLimitKey, repo.lastModelRateLimitScope)
}

func TestHandleUpstreamError_AnthropicFableResetStaysModelScoped(t *testing.T) {
	const prefix = "anthropic-ratelimit-unified-"
	now := time.Now().Truncate(time.Second)
	fableReset := now.Add(6 * 24 * time.Hour)
	for _, tc := range []struct {
		name, window, reset string
	}{
		{"missing 5h reset", "5h", ""},
		{"invalid 5h reset", "5h", "invalid"},
		{"expired 5h reset", "5h", strconv.FormatInt(now.Add(-time.Minute).Unix(), 10)},
		{"missing 7d reset", "7d", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := fable429Headers(now.Add(2*time.Hour), fableReset)
			headers.Set(prefix+tc.window+"-status", "rejected")
			headers.Set(prefix+tc.window+"-utilization", "1.0")
			headers.Del(prefix + tc.window + "-reset")
			if tc.reset != "" {
				headers.Set(prefix+tc.window+"-reset", tc.reset)
			}

			repo := &anthropicWindowLimitRepo{}
			svc := NewRateLimitService(repo, nil, nil, nil, nil)
			account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
			svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, nil, "claude-fable-5")

			require.Equal(t, 1, repo.modelRateLimitCalls)
			require.Equal(t, anthropicFableRateLimitKey, repo.lastModelRateLimitScope)
			require.Equal(t, fableReset, repo.lastModelRateLimitReset)
			require.Zero(t, repo.rateLimitCalls, "unexpected account cooldown: %v", repo.lastRateLimitReset.Sub(now))
			require.Zero(t, repo.sessionWindowCalls)
		})
	}
}

func TestHandleUpstreamError_AnthropicAccountWindowStillWinsOver7dOi(t *testing.T) {
	// 7d 窗口真超限时必须仍按账号级限流处理，同时记录 Fable 模型限流。
	now := time.Now()
	reset5h := now.Add(2 * time.Hour).Truncate(time.Second)
	resetOI := now.Add(80 * time.Hour).Truncate(time.Second)
	headers := fable429Headers(reset5h, resetOI)
	headers.Set("anthropic-ratelimit-unified-7d-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-7d-utilization", "1.02")

	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}

	svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, nil, "claude-fable-5")

	require.Equal(t, 1, repo.rateLimitCalls, "exhausted 7d window must still rate limit the account")
	require.Equal(t, resetOI, repo.lastRateLimitReset)
	require.Equal(t, 1, repo.modelRateLimitCalls, "Fable model rate limit should also be recorded")
	require.Equal(t, anthropicFableRateLimitKey, repo.lastModelRateLimitScope)
}

func TestHandleUpstreamError_Anthropic429Without7dOiKeepsLegacyBehavior(t *testing.T) {
	// 无 7d_oi 头、5h/7d 均未超限的 429：保持旧行为（按较早 reset 标记账号限流）。
	now := time.Now()
	reset5h := now.Add(2 * time.Hour).Truncate(time.Second)
	reset7d := now.Add(80 * time.Hour).Truncate(time.Second)

	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(reset5h.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-5h-status", "allowed")
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "0.41")
	headers.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(reset7d.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-7d-status", "allowed")
	headers.Set("anthropic-ratelimit-unified-7d-utilization", "0.56")

	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}

	svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, nil, "claude-fable-5")

	require.Zero(t, repo.modelRateLimitCalls, "no 7d_oi signal → no model rate limit")
	require.Equal(t, 1, repo.rateLimitCalls)
	require.Equal(t, reset5h, repo.lastRateLimitReset, "legacy path picks the sooner reset")
	require.Equal(t, 1, repo.sessionWindowCalls)
}

func TestHandleUpstreamError_AnthropicSharedWindowResetOrder(t *testing.T) {
	const prefix = "anthropic-ratelimit-unified-"
	now := time.Now().Truncate(time.Second)
	short := now.Add(2 * time.Hour)
	week := now.Add(6 * 24 * time.Hour)
	early := now.Add(time.Hour)
	for _, tc := range []struct {
		name                        string
		status5h, used5h, used7d    string
		reset5h, reset7d, aggregate time.Time
		want                        time.Time
	}{
		{name: "weekly status with low usage", status5h: "rejected", used5h: "1", used7d: "0.25", reset5h: short, reset7d: week, want: short},
		{name: "both rejected without usage", status5h: "rejected", reset5h: short, reset7d: week, want: short},
		{name: "neither exceeded", status5h: "allowed", used7d: "0.25", reset5h: short, reset7d: week, want: short},
		{name: "weekly status without reset or usage", status5h: "allowed", reset5h: short, want: short},
		{name: "weekly status alone with earlier aggregate", status5h: "allowed", reset5h: short, aggregate: early, want: short},
		{name: "weekly status with missing reset and low usage", status5h: "allowed", used7d: "0.25", reset5h: short, want: short},
		{name: "expired weekly reset with low usage", status5h: "allowed", used7d: "0.25", reset5h: short, reset7d: now.Add(-time.Minute), aggregate: week, want: short},
		{name: "confirmed week without reset", status5h: "allowed", used7d: "1", reset5h: short, aggregate: week, want: week},
		{name: "5h has its own reset", used5h: "1", used7d: "1", reset5h: short, aggregate: week, want: short},
		{name: "7d has its own reset", used5h: "1", used7d: "1", reset7d: short, aggregate: week, want: short},
		{name: "confirmed week resets earlier", status5h: "rejected", used7d: "1", reset5h: short, reset7d: early, want: early},
		{name: "confirmed week resets later", used5h: "1", used7d: "1", reset5h: short, reset7d: week, want: week},
		{name: "5h exhausted without reset", used5h: "1", used7d: "0.25", reset7d: week},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			headers.Set(prefix+"7d-status", "rejected")
			for key, value := range map[string]string{"5h-status": tc.status5h, "5h-utilization": tc.used5h, "7d-utilization": tc.used7d} {
				if value != "" {
					headers.Set(prefix+key, value)
				}
			}
			for key, reset := range map[string]time.Time{"5h-reset": tc.reset5h, "7d-reset": tc.reset7d, "reset": tc.aggregate} {
				if !reset.IsZero() {
					headers.Set(prefix+key, strconv.FormatInt(reset.Unix(), 10))
				}
			}
			original := headers.Clone()
			repo := &anthropicWindowLimitRepo{}
			svc := NewRateLimitService(repo, nil, nil, nil, nil)
			account := &Account{ID: 42, Type: AccountTypeOAuth, Platform: PlatformAnthropic}
			before := time.Now()
			svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, nil, "claude-sonnet-4-6")
			require.Equal(t, original, headers)
			require.Zero(t, repo.modelRateLimitCalls)
			require.Equal(t, 1, repo.rateLimitCalls)
			if tc.want.IsZero() {
				cooldown := time.Duration(defaultRateLimit429CooldownSeconds) * time.Second
				require.WithinRange(t, repo.lastRateLimitReset, before.Add(cooldown), time.Now().Add(cooldown))
				return
			}
			require.Equal(t, tc.want, repo.lastRateLimitReset)
		})
	}
}

func TestHandleUpstreamError_AnthropicWeeklyStatusDoesNotOverrideModelRule(t *testing.T) {
	const prefix = "anthropic-ratelimit-unified-"
	for _, usage := range []string{"", "0.25", "1"} {
		t.Run("usage="+usage, func(t *testing.T) {
			repo := &anthropicWindowLimitRepo{}
			svc := NewRateLimitService(repo, nil, nil, nil, nil)
			headers := http.Header{}
			headers.Set(prefix+"7d-status", "rejected")
			headers.Set(prefix+"7d-utilization", usage)
			end := time.Now().Add(6 * 24 * time.Hour).Truncate(time.Second)
			headers.Set(prefix+"7d-reset", strconv.FormatInt(end.Unix(), 10))
			body := []byte(`{"error":{"message":"rate limit"}}`)
			matched := svc.HandleUpstreamError(context.Background(), anthropicAccountWithTemp429Rule(), http.StatusTooManyRequests, headers, body, "claude-sonnet-4-6")
			if usage == "1" {
				require.False(t, matched)
				require.Equal(t, end, repo.lastRateLimitReset)
				require.Zero(t, repo.modelRateLimitCalls)
				return
			}
			require.True(t, matched)
			require.Equal(t, "claude-sonnet-4-6", repo.lastModelRateLimitScope)
			require.Zero(t, repo.rateLimitCalls)
		})
	}
}

type extendingAnthropicRepo struct {
	anthropicWindowLimitRepo
}

func (r *extendingAnthropicRepo) SetRateLimitedIfLater(_ context.Context, _ int64, end time.Time) error {
	if end.After(r.lastRateLimitReset) {
		r.lastRateLimitReset = end
	}
	return nil
}

func TestAnthropicWindowLate429PreservesLongerDeadline(t *testing.T) {
	repo := &extendingAnthropicRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
	now := time.Now().Truncate(time.Second)
	end := now.Add(3 * time.Hour)
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-5h-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(end.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-7d-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(now.Add(time.Hour).Unix(), 10))
	svc.HandleUpstreamError(context.Background(), account, 429, headers, nil)
	require.Equal(t, end, repo.lastRateLimitReset)

	// In-flight requests carry a stale account snapshot, even after a successful write.
	for _, suffix := range []string{"reset", "5h-reset", ""} {
		headers = http.Header{}
		if suffix != "" {
			headers.Set("anthropic-ratelimit-unified-"+suffix, strconv.FormatInt(now.Add(2*time.Minute).Unix(), 10))
		}
		svc.HandleUpstreamError(context.Background(), account, 429, headers, nil)
		require.Equal(t, end, repo.lastRateLimitReset, suffix)
	}
	require.Zero(t, repo.rateLimitCalls)
}

func TestAnthropic429MissingExhaustedResetIgnoresAllowedWindow(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	short, long := now.Add(2*time.Hour), now.Add(6*24*time.Hour)
	const prefix = "anthropic-ratelimit-unified-"
	for _, tc := range []struct {
		blocked, allowed, usage string
		aggregate, other, want  time.Time
	}{
		{"5h", "7d", "", short, long, short},
		{"7d", "5h", "1", long, short, long},
		{"7d", "5h", "", long, short, short},
	} {
		t.Run(tc.blocked+"/usage="+tc.usage, func(t *testing.T) {
			for _, reset := range []string{"", strconv.FormatInt(now.Add(-time.Minute).Unix(), 10), "invalid"} {
				headers := http.Header{}
				headers.Set(prefix+tc.blocked+"-status", "rejected")
				headers.Set(prefix+tc.blocked+"-reset", reset)
				if tc.usage != "" {
					headers.Set(prefix+tc.blocked+"-utilization", tc.usage)
				}
				headers.Set(prefix+tc.allowed+"-status", "allowed")
				headers.Set(prefix+tc.allowed+"-reset", strconv.FormatInt(tc.other.Unix(), 10))
				result := calculateAnthropic429ResetTime(headers, now)
				if tc.want.Equal(tc.other) {
					require.NotNil(t, result)
					require.Equal(t, tc.want, result.resetAt, "a weekly status alone does not confirm exhaustion")
				} else {
					require.Nil(t, result, "no valid deadline for the exhausted window")
				}

				headers.Set(prefix+"reset", strconv.FormatInt(tc.aggregate.UnixMilli(), 10))
				repo := &anthropicWindowLimitRepo{}
				svc := NewRateLimitService(repo, nil, nil, nil, nil)
				account := &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
				svc.HandleUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, nil)
				require.Equal(t, tc.want, repo.lastRateLimitReset, "reset=%q", reset)
				require.Equal(t, 1, repo.rateLimitCalls)
			}
		})
	}
}

func TestAnthropicWindowMillisecondsWithoutStatus(t *testing.T) {
	end := time.Now().Add(time.Hour).Truncate(time.Second)
	for _, suffix := range []string{"reset", "5h-reset", "7d-reset"} {
		repo := &anthropicWindowLimitRepo{}
		svc := NewRateLimitService(repo, nil, nil, nil, nil)
		headers := http.Header{}
		headers.Set("anthropic-ratelimit-unified-"+suffix, strconv.FormatInt(end.UnixMilli(), 10))
		svc.HandleUpstreamError(context.Background(), &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeOAuth}, 429, headers, nil)
		require.Equal(t, end, repo.lastRateLimitReset, suffix)
	}
}
