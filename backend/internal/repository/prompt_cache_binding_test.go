package repository

import (
	"context"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestPromptCacheRedisSlidingAndCAS(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() { _ = client.Close() }()
	cache, ok := NewGatewayCache(client).(service.PromptBindingStore)
	require.True(t, ok)
	call := func(old, next, want string) {
		value, err := cache.PromptBinding(context.Background(), "test", old, next, 10*time.Minute)
		require.NoError(t, err)
		require.Equal(t, want, value)
	}
	call("", "a", "a")
	server.FastForward(9 * time.Minute)
	call("", "", "a")
	require.Equal(t, 10*time.Minute, server.TTL("prompt_cache:v1:test"))
	server.FastForward(9 * time.Minute)
	call("", "b", "a")
	call("a", "b", "b")
	call("a", "c", "b")
	server.FastForward(11 * time.Minute)
	call("", "", "")
	call("a", "b", "b")
}

func TestPromptCacheRedisCircuitStateSharedAcrossInstances(t *testing.T) {
	server := miniredis.RunT(t)
	firstClient := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() { _ = firstClient.Close() }()
	secondClient := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() { _ = secondClient.Close() }()
	first, ok := NewGatewayCache(firstClient).(service.PromptFailureStore)
	require.True(t, ok)
	second, ok := NewGatewayCache(secondClient).(service.PromptFailureStore)
	require.True(t, ok)
	members := []int64{11, 12}
	call := func(store service.PromptFailureStore, accountID int64, hard bool) bool {
		tripped, err := store.PromptFailure(context.Background(), "shared-route", accountID, hard, members, 2, time.Minute)
		require.NoError(t, err)
		return tripped
	}

	require.False(t, call(first, 11, true))
	require.False(t, call(second, 12, true))
	require.False(t, call(first, 11, true))
	require.True(t, call(second, 12, true))
	require.False(t, call(first, 12, false))
	require.False(t, call(second, 12, true))
}

func TestPromptCacheColdStartLockSharedAcrossInstances(t *testing.T) {
	server := miniredis.RunT(t)
	firstClient := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() { _ = firstClient.Close() }()
	secondClient := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() { _ = secondClient.Close() }()
	first, ok := NewGatewayCache(firstClient).(service.PromptColdStartStore)
	require.True(t, ok)
	second, ok := NewGatewayCache(secondClient).(service.PromptColdStartStore)
	require.True(t, ok)
	ctx := context.Background()

	acquired, err := first.AcquirePromptColdStart(ctx, "shared-prefix", "owner-a", 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)

	acquired, err = second.AcquirePromptColdStart(ctx, "shared-prefix", "owner-b", 30*time.Second)
	require.NoError(t, err)
	require.False(t, acquired)
	active, err := second.PromptColdStartActive(ctx, "shared-prefix")
	require.NoError(t, err)
	require.True(t, active)

	require.NoError(t, second.ReleasePromptColdStart(ctx, "shared-prefix", "owner-b"))
	active, err = first.PromptColdStartActive(ctx, "shared-prefix")
	require.NoError(t, err)
	require.True(t, active)
	require.NoError(t, first.ReleasePromptColdStart(ctx, "shared-prefix", "owner-a"))
	active, err = second.PromptColdStartActive(ctx, "shared-prefix")
	require.NoError(t, err)
	require.False(t, active)
}
