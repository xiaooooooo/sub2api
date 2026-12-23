//go:build unit

package repository

import (
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestGatewayCacheStickyPair(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	u := service.OpenAIStickyUpdate{GroupID: 1, Primary: "openai:new", Legacy: "openai:old", ReadLegacy: true, WriteLegacy: true, TTL: time.Hour, LegacyTTL: time.Minute}
	update := func(op service.OpenAIStickyOperation, id int64) bool {
		change := u
		change.Operation, change.AccountID = op, id
		applied, err := cache.UpdateOpenAISticky(ctx, change)
		if err != nil {
			t.Error(err)
		}
		return applied
	}
	primary, legacy := buildSessionKey(1, u.Primary), buildSessionKey(1, u.Legacy)
	require.NoError(t, server.Set(legacy, "1"))
	require.False(t, update(service.OpenAIStickyBind, 2))
	require.True(t, update(service.OpenAIStickyBind, 1))
	// A promotion replaces both keys atomically. A stale second promotion loses.
	u.ReplaceableAccountID = 1
	require.True(t, update(service.OpenAIStickyBind, 2))
	require.False(t, update(service.OpenAIStickyBind, 3))
	for _, key := range []string{primary, legacy} {
		value, err := server.Get(key)
		require.NoError(t, err)
		require.Equal(t, "2", value)
	}
	u.ReplaceableAccountID = 0
	require.True(t, update(service.OpenAIStickySet, 1))
	server.FastForward(10 * time.Second)
	require.False(t, update(service.OpenAIStickyRefresh, 2))
	require.Equal(t, 50*time.Second, server.TTL(legacy))
	require.True(t, update(service.OpenAIStickyRefresh, 1))
	require.Equal(t, time.Minute, server.TTL(legacy))
	require.Equal(t, time.Hour, server.TTL(primary))
	var wg sync.WaitGroup
	for id := int64(2); id <= 24; id++ {
		wg.Go(func() {
			update(service.OpenAIStickyDelete, 1)
			update(service.OpenAIStickyBind, id)
			update(service.OpenAIStickyRefresh, 1)
		})
	}
	wg.Wait()
	winner, err := server.Get(primary)
	require.NoError(t, err)
	require.NotEqual(t, "1", winner)
	migrated, err := server.Get(legacy)
	require.NoError(t, err)
	require.Equal(t, winner, migrated)
	require.True(t, update(service.OpenAIStickySet, 42))
	update(service.OpenAIStickyDelete, 42)
	require.False(t, update(service.OpenAIStickyRefresh, 42))
	require.False(t, server.Exists(primary))
	require.False(t, server.Exists(legacy))
}

func TestGatewayCacheStickyStaleCleanup(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const key = "openai:thread"
	bound, err := cache.CompareAndBindSessionAccountID(ctx, 10, key, 178, nil, time.Minute)
	require.NoError(t, err)
	require.True(t, bound)
	bound, err = cache.CompareAndBindSessionAccountID(ctx, 10, key, 156, nil, time.Minute)
	require.NoError(t, err)
	require.False(t, bound)
	require.NoError(t, cache.DeleteSessionAccountIDIfBound(ctx, 10, key, 178))
	bound, err = cache.CompareAndBindSessionAccountID(ctx, 10, key, 156, nil, time.Minute)
	require.NoError(t, err)
	require.True(t, bound)
	require.NoError(t, cache.DeleteSessionAccountIDIfBound(ctx, 10, key, 178))
	current, err := cache.GetSessionAccountID(ctx, 10, key)
	require.NoError(t, err)
	require.Equal(t, int64(156), current)
}
