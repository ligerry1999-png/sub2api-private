package repository

import (
	"context"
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

func TestProxyLatencyCacheDoesNotCarryQualityAcrossConnectionChanges(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := NewProxyLatencyCache(client)
	ctx := t.Context()
	created := time.Unix(1700000000, 0)
	checkTime := created.Add(time.Second)
	editTime := created.Add(2 * time.Second)
	past := checkTime.Unix()
	old := &service.ProxyLatencyInfo{
		ProxyConnectionDigest: "old", ProxyConfigUpdatedAt: created,
		Success: true, IPAddress: "192.0.2.1", UpdatedAt: checkTime,
		QualityStatus: "healthy", QualityCheckedAt: &past, QualityObservedAt: &checkTime,
	}
	for i, tc := range []struct{ name, digest string }{
		{"different endpoint", "new"},
		{"reverted endpoint with the old digest", "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := int64(i + 1)
			require.NoError(t, cache.SetProxyLatency(ctx, id, old))
			fresh := &service.ProxyLatencyInfo{
				ProxyConnectionDigest: tc.digest, ProxyConfigUpdatedAt: editTime,
				Success: true, IPAddress: "192.0.2.2", UpdatedAt: editTime.Add(time.Second),
			}
			require.NoError(t, cache.SetProxyLatency(ctx, id, fresh))
			late := *old
			late.UpdatedAt = editTime.Add(2 * time.Second)
			require.NoError(t, cache.SetProxyLatency(ctx, id, &late))
			snapshots, err := cache.GetProxyLatencies(ctx, []int64{id})
			require.NoError(t, err)
			require.Equal(t, fresh.IPAddress, snapshots[id].IPAddress)
			require.Nil(t, snapshots[id].QualityCheckedAt)
			require.Empty(t, snapshots[id].QualityStatus)
		})
	}
}

func TestProxyLatencyCacheChecksLegacyQualityTimeSeparately(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := NewProxyLatencyCache(client)
	ctx := t.Context()
	editTime := time.Unix(1700000000, 0)
	for i, tc := range []struct {
		name       string
		qualityAt  time.Time
		wantStatus string
	}{
		{name: "quality before edit", qualityAt: editTime.Add(-time.Second)},
		{name: "quality after edit", qualityAt: editTime.Add(time.Second), wantStatus: "healthy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := int64(i + 1)
			legacyQualityAt := tc.qualityAt.Unix()
			require.NoError(t, cache.SetProxyLatency(ctx, id, &service.ProxyLatencyInfo{
				UpdatedAt: editTime.Add(2 * time.Second), QualityStatus: "healthy", QualityCheckedAt: &legacyQualityAt,
			}))
			require.NoError(t, cache.SetProxyLatency(ctx, id, &service.ProxyLatencyInfo{
				ProxyConnectionDigest: "new", ProxyConfigUpdatedAt: editTime, UpdatedAt: editTime.Add(3 * time.Second),
			}))
			snapshots, err := cache.GetProxyLatencies(ctx, []int64{id})
			require.NoError(t, err)
			require.Equal(t, "new", snapshots[id].ProxyConnectionDigest)
			require.Equal(t, tc.wantStatus, snapshots[id].QualityStatus)
		})
	}
}

func TestProxyLatencyCacheAdvancesOnlyObservationsForTheVerifiedUnchangedConnection(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := NewProxyLatencyCache(client)
	ctx := t.Context()
	configAt := time.Unix(1700000000, 0)
	before := configAt.Add(-time.Second)
	after := configAt.Add(time.Second)
	savedAt := after.Add(time.Second)
	for _, tc := range []struct {
		name        string
		info        service.ProxyLatencyInfo
		wantDigest  string
		wantQuality string
		changed     bool
	}{
		{"matching quality", service.ProxyLatencyInfo{UpdatedAt: after, QualityStatus: "healthy", QualityObservedAt: &after}, "unchanged", "healthy", false},
		{"older quality", service.ProxyLatencyInfo{UpdatedAt: after, QualityStatus: "unrelated", QualityObservedAt: &before}, "unchanged", "", false},
		{"older snapshot", service.ProxyLatencyInfo{UpdatedAt: before}, "", "", false},
		{"different digest", service.ProxyLatencyInfo{UpdatedAt: after, ProxyConnectionDigest: "other"}, "other", "", false},
		{"matching tagged revision", service.ProxyLatencyInfo{UpdatedAt: after, ProxyConnectionDigest: "unchanged", ProxyConfigUpdatedAt: configAt, QualityStatus: "healthy"}, "unchanged", "healthy", false},
		{"different database revision", service.ProxyLatencyInfo{UpdatedAt: after, QualityStatus: "healthy"}, "", "healthy", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := int64(5)
			require.NoError(t, client.Del(ctx, proxyLatencyKey(id)).Err())
			tc.info.IPAddress = "192.0.2.1"
			require.NoError(t, cache.SetProxyLatency(ctx, id, &tc.info))
			require.NoError(t, cache.AdvanceUnchangedProxyLatency(ctx, id, "unchanged", configAt, savedAt,
				func(context.Context) (bool, error) { return !tc.changed, nil }))
			snapshots, err := cache.GetProxyLatencies(ctx, []int64{id})
			require.NoError(t, err)
			require.Equal(t, tc.wantDigest, snapshots[id].ProxyConnectionDigest)
			require.Equal(t, tc.wantQuality, snapshots[id].QualityStatus)
			if tc.wantDigest == "unchanged" {
				require.True(t, snapshots[id].ProxyConfigUpdatedAt.Equal(savedAt))
			}
			require.Equal(t, tc.info.IPAddress, snapshots[id].IPAddress)
			require.True(t, snapshots[id].UpdatedAt.Equal(tc.info.UpdatedAt))
		})
	}
}

func TestProxyLatencyCachePreservesQualityWhenCurrentProbeBeatsMetadataAdvance(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := NewProxyLatencyCache(client)
	ctx := t.Context()
	previousAt := time.Unix(1700000000, 0)
	qualityAt := previousAt.Add(time.Second)
	currentAt := previousAt.Add(2 * time.Second)
	checked := qualityAt.Unix()
	for _, verified := range []bool{false, true} {
		id := int64(8)
		require.NoError(t, client.Del(ctx, proxyLatencyKey(id)).Err())
		require.NoError(t, cache.SetProxyLatency(ctx, id, &service.ProxyLatencyInfo{
			ProxyConnectionDigest: "same", ProxyConfigUpdatedAt: previousAt, UpdatedAt: qualityAt,
			QualityStatus: "healthy", QualityCheckedAt: &checked, QualityObservedAt: &qualityAt,
			IPAddress: "192.0.2.1",
		}))
		fresh := &service.ProxyLatencyInfo{
			ProxyConnectionDigest: "same", ProxyConfigUpdatedAt: currentAt, UpdatedAt: currentAt.Add(time.Second),
			Success: true, IPAddress: "192.0.2.2",
		}
		require.NoError(t, cache.SetProxyLatency(ctx, id, fresh))
		snapshots, err := cache.GetProxyLatencies(ctx, []int64{id})
		require.NoError(t, err)
		require.Nil(t, snapshots[id].QualityCheckedAt)
		require.NoError(t, cache.AdvanceUnchangedProxyLatency(ctx, id, "same", previousAt, currentAt,
			func(context.Context) (bool, error) { return verified, nil }))
		snapshots, err = cache.GetProxyLatencies(ctx, []int64{id})
		require.NoError(t, err)
		require.Equal(t, fresh.IPAddress, snapshots[id].IPAddress)
		require.Equal(t, fresh.UpdatedAt, snapshots[id].UpdatedAt)
		if verified {
			require.Equal(t, "healthy", snapshots[id].QualityStatus)
			require.Equal(t, &checked, snapshots[id].QualityCheckedAt)
		} else {
			require.Nil(t, snapshots[id].QualityCheckedAt)
		}
	}
}
