package repository

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestProxyLatencyCacheKeepsNewerQualityWithinTheSameSecond(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := NewProxyLatencyCache(client)
	ctx := t.Context()
	older := time.Unix(1700000000, 100000000).UTC()
	newer := older.Add(100 * time.Millisecond)
	checkedAt := newer.Unix()

	require.NoError(t, cache.SetProxyLatency(ctx, 1, &service.ProxyLatencyInfo{
		Success: true, UpdatedAt: newer, QualityStatus: "pass",
		QualityCheckedAt: &checkedAt, QualityObservedAt: &newer,
	}))
	require.NoError(t, cache.SetProxyLatency(ctx, 1, &service.ProxyLatencyInfo{
		UpdatedAt: older, QualityStatus: "fail",
		QualityCheckedAt: &checkedAt, QualityObservedAt: &older,
	}))
	snapshots, err := cache.GetProxyLatencies(ctx, []int64{1})
	require.NoError(t, err)
	require.True(t, snapshots[1].Success)
	require.Equal(t, "pass", snapshots[1].QualityStatus)

	later := newer.Add(time.Second)
	require.NoError(t, cache.SetProxyLatency(ctx, 1, &service.ProxyLatencyInfo{UpdatedAt: later}))
	snapshots, err = cache.GetProxyLatencies(ctx, []int64{1})
	require.NoError(t, err)
	require.True(t, snapshots[1].UpdatedAt.Equal(later))
	require.Equal(t, "pass", snapshots[1].QualityStatus)
	require.True(t, snapshots[1].QualityObservedAt.Equal(newer))
}
