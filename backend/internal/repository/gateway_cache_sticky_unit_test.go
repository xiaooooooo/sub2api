//go:build unit

package repository

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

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
