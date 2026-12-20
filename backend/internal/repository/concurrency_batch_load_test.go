package repository

import (
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestChunkedSlotLoads(t *testing.T) {
	mr := miniredis.RunT(t)
	now := time.Now()
	mr.SetTime(now)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { require.NoError(t, rdb.Close()) }()
	c, ok := NewConcurrencyCache(rdb, 1, 60).(*concurrencyCache)
	require.True(t, ok)
	ctx := t.Context()
	var accounts []service.AccountWithConcurrency
	var users []service.UserWithConcurrency
	for id := int64(1); id <= 35; id++ {
		accounts = append(accounts, service.AccountWithConcurrency{ID: id, MaxConcurrency: 4})
		users = append(users, service.UserWithConcurrency{ID: id, MaxConcurrency: 2})
		suffix := strconv.FormatInt(id, 10)
		for _, prefix := range []string{accountSlotKeyPrefix, liveAccountSlotKeyPrefix, userSlotKeyPrefix} {
			require.NoError(t, rdb.ZAdd(ctx, prefix+suffix, redis.Z{Score: float64(now.Unix()), Member: "live"}, redis.Z{Score: 1, Member: "expired"}).Err())
		}
		require.NoError(t, rdb.Set(ctx, accountWaitKeyPrefix+suffix, id, 0).Err())
	}
	loads, err := c.GetAccountsLoadBatch(ctx, accounts)
	require.NoError(t, err)
	require.Len(t, loads, 35)
	for id, a := range loads {
		require.Equal(t, 2, a.CurrentConcurrency)
		require.Equal(t, int(id), a.WaitingCount)
		require.Equal(t, int(id+2)*25, a.LoadRate)
	}
	userLoads, err := c.GetUsersLoadBatch(ctx, users)
	require.NoError(t, err)
	require.Len(t, userLoads, 35)
	require.Equal(t, 50, userLoads[17].LoadRate)
	fallback, err := c.pipelineLoads(ctx, []string{accountSlotKeyPrefix + "17", liveAccountSlotKeyPrefix + "17", accountWaitKeyPrefix + "17"})
	require.NoError(t, err)
	require.Equal(t, []slotLoad{{active: 2, waiting: 17}}, fallback)
	require.NoError(t, rdb.Set(ctx, accountSlotKeyPrefix+"1", "wrong type", 0).Err())
	_, err = c.GetAccountsLoadBatch(ctx, accounts)
	require.Error(t, err)
}
