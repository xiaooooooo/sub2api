//go:build unit

package service

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/DATA-DOG/go-sqlmock"
	dbent "github.com/Wei-Shaw/sub2api/ent"

	"github.com/stretchr/testify/require"
)

type accountRepoStubForClearAccountError struct {
	mockAccountRepoForGemini
	account                  *Account
	clearErrorCalls          int
	clearRateLimitCalls      int
	clearAntigravityCalls    int
	clearModelRateLimitCalls int
	clearTempUnschedCalls    int
}

func (r *accountRepoStubForClearAccountError) GetByID(ctx context.Context, id int64) (*Account, error) {
	return r.account, nil
}

func (r *accountRepoStubForClearAccountError) ClearError(ctx context.Context, id int64) error {
	r.clearErrorCalls++
	r.account.Status = StatusActive
	r.account.ErrorMessage = ""
	return nil
}

func (r *accountRepoStubForClearAccountError) ClearRateLimit(ctx context.Context, id int64) error {
	r.clearRateLimitCalls++
	r.account.RateLimitedAt = nil
	r.account.RateLimitResetAt = nil
	return nil
}

func (r *accountRepoStubForClearAccountError) ClearAntigravityQuotaScopes(ctx context.Context, id int64) error {
	r.clearAntigravityCalls++
	return nil
}

func (r *accountRepoStubForClearAccountError) ClearModelRateLimits(ctx context.Context, id int64) error {
	r.clearModelRateLimitCalls++
	return nil
}

func (r *accountRepoStubForClearAccountError) ClearModelRateLimit(ctx context.Context, id int64, scope string) error {
	return nil
}

func (r *accountRepoStubForClearAccountError) ClearTempUnschedulable(ctx context.Context, id int64) error {
	r.clearTempUnschedCalls++
	r.account.TempUnschedulableUntil = nil
	r.account.TempUnschedulableReason = ""
	return nil
}

func TestAdminService_ClearAccountError_AlsoClearsRecoverableRuntimeState(t *testing.T) {
	until := time.Now().Add(10 * time.Minute)
	resetAt := time.Now().Add(5 * time.Minute)
	repo := &accountRepoStubForClearAccountError{
		account: &Account{
			ID:                      31,
			Platform:                PlatformOpenAI,
			Type:                    AccountTypeOAuth,
			Status:                  StatusError,
			ErrorMessage:            "refresh failed",
			RateLimitResetAt:        &resetAt,
			TempUnschedulableUntil:  &until,
			TempUnschedulableReason: "missing refresh token",
		},
	}
	blocker := &runtimeBlockRecorder{}
	svc := &adminServiceImpl{accountRepo: repo, runtimeBlocker: blocker}

	updated, err := svc.ClearAccountError(context.Background(), 31)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.Equal(t, 1, repo.clearErrorCalls)
	require.Equal(t, 1, repo.clearRateLimitCalls)
	require.Equal(t, 1, repo.clearAntigravityCalls)
	require.Equal(t, 1, repo.clearModelRateLimitCalls)
	require.Equal(t, 1, repo.clearTempUnschedCalls)
	require.Nil(t, updated.RateLimitResetAt)
	require.Nil(t, updated.TempUnschedulableUntil)
	require.Empty(t, updated.TempUnschedulableReason)
	require.Equal(t, []int64{31}, blocker.clearedIDs)
}

type adminFailedWindowRepo struct {
	accountRepoStubForClearAccountError
}

func (r *adminFailedWindowRepo) SetRateLimitedIfLater(context.Context, int64, time.Time) error {
	return context.DeadlineExceeded
}

func (r *adminFailedWindowRepo) UpdateExtra(context.Context, int64, map[string]any) error {
	return nil
}

func TestAdminService_ClearAccountError_ObservedWindowAfterCommit(t *testing.T) {
	for _, mode := range []string{"commit", "rollback", "new rejection"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
			account := &Account{ID: 42, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: true}
			repo := &adminFailedWindowRepo{accountRepoStubForClearAccountError{account: account}}
			limits := newRateLimitServiceForTest(repo)
			gateway := &GatewayService{rateLimitService: limits}
			admin := &adminServiceImpl{accountRepo: repo, runtimeBlocker: &OpenAIGatewayService{rateLimitService: limits}}
			headers := http.Header{}
			headers.Set("anthropic-ratelimit-unified-7d-utilization", "1")
			headers.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(time.Now().Add(144*time.Hour).Unix(), 10))
			limits.HandleUpstreamError(ctx, account, http.StatusTooManyRequests, headers, nil)
			require.False(t, gateway.isAccountSchedulableForSelection(account))

			mock.ExpectBegin()
			tx, err := client.Tx(ctx)
			require.NoError(t, err)
			_, err = admin.ClearAccountError(dbent.NewTxContext(ctx, tx), account.ID)
			require.NoError(t, err)
			require.False(t, gateway.isAccountSchedulableForSelection(account))
			if mode == "new rejection" {
				headers.Del("anthropic-ratelimit-unified-7d-reset")
				headers.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
				limits.HandleUpstreamError(ctx, account, http.StatusTooManyRequests, headers, nil)
			}
			if mode == "rollback" {
				mock.ExpectRollback()
				require.NoError(t, tx.Rollback())
			} else {
				mock.ExpectCommit()
				require.NoError(t, tx.Commit())
			}
			require.NoError(t, mock.ExpectationsWereMet())
			require.Equal(t, mode == "commit", gateway.isAccountSchedulableForSelection(account))
		})
	}
}
