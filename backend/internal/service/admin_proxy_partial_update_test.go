//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAdminProxyPartialUpdatePreservesOmittedSettings(t *testing.T) {
	for _, input := range []*UpdateProxyInput{{Status: "inactive"}, {Name: "renamed"}, {Host: "new.example"}} {
		expiry := time.Now().Add(24 * time.Hour)
		backup := int64(10)
		original := &Proxy{ID: 9, Name: "original", Host: "old.example", Status: StatusActive, ExpiresAt: &expiry, FallbackMode: FallbackModeProxy, BackupProxyID: &backup, ExpiryWarnDays: 7}
		repo := &updatingProxyRepoStub{proxyRepoStub: &proxyRepoStub{}, proxy: original}
		svc := &adminServiceImpl{proxyRepo: repo}
		got, err := svc.UpdateProxy(context.Background(), 9, input)
		require.NoError(t, err)
		require.Equal(t, original.ExpiresAt, got.ExpiresAt)
		require.Equal(t, original.FallbackMode, got.FallbackMode)
		require.Equal(t, original.BackupProxyID, got.BackupProxyID)
		require.Equal(t, original.ExpiryWarnDays, got.ExpiryWarnDays)
		require.Equal(t, 1, repo.updateCalls)
	}
}

type proxyLatencyPromotionRecorder struct {
	ProxyLatencyCache
	promotedID   int64
	digest       string
	configAt     time.Time
	verified     bool
	beforeCheck  func()
	observations map[int64]*ProxyLatencyInfo
}

func (r *proxyLatencyPromotionRecorder) AdvanceUnchangedProxyLatency(ctx context.Context, id int64, digest string, configAt, _ time.Time, verifyCurrent func(context.Context) (bool, error)) error {
	r.promotedID, r.digest, r.configAt = id, digest, configAt
	if r.beforeCheck != nil {
		r.beforeCheck()
	}
	var err error
	r.verified, err = verifyCurrent(ctx)
	return err
}

func (r *proxyLatencyPromotionRecorder) GetProxyLatencies(context.Context, []int64) (map[int64]*ProxyLatencyInfo, error) {
	return r.observations, nil
}

func TestAdminProxyRenamePromotesTheObservationForThePreviousConnection(t *testing.T) {
	proxy := &Proxy{ID: 9, Name: "original", Protocol: "http", Host: "proxy.example", Port: 8080, UpdatedAt: time.Now()}
	repo := &updatingProxyRepoStub{proxyRepoStub: &proxyRepoStub{}, proxy: proxy}
	cache := &proxyLatencyPromotionRecorder{}
	svc := &adminServiceImpl{proxyRepo: repo, proxyLatencyCache: cache}

	updated, err := svc.UpdateProxy(t.Context(), proxy.ID, &UpdateProxyInput{Name: "renamed"})
	require.NoError(t, err)
	require.Equal(t, "renamed", updated.Name)
	require.Equal(t, proxy.ID, cache.promotedID)
	require.Equal(t, proxyConnectionDigest(proxy), cache.digest)
	require.Equal(t, proxy.UpdatedAt, cache.configAt)
	require.True(t, cache.verified)

	cache.promotedID = 0
	_, err = svc.UpdateProxy(t.Context(), proxy.ID, &UpdateProxyInput{Host: "new.example"})
	require.NoError(t, err)
	require.Zero(t, cache.promotedID)
}

func TestAdminProxyRenameDoesNotRevalidateAfterConcurrentConnectionChange(t *testing.T) {
	proxy := &Proxy{ID: 9, Name: "original", Protocol: "http", Host: "proxy.example", Port: 8080, UpdatedAt: time.Now()}
	repo := &updatingProxyRepoStub{proxyRepoStub: &proxyRepoStub{}, proxy: proxy}
	cache := &proxyLatencyPromotionRecorder{beforeCheck: func() {
		repo.proxy.Host = "other.example"
		repo.proxy.UpdatedAt = repo.proxy.UpdatedAt.Add(time.Second)
	}}
	svc := &adminServiceImpl{proxyRepo: repo, proxyLatencyCache: cache}
	_, err := svc.UpdateProxy(t.Context(), proxy.ID, &UpdateProxyInput{Name: "renamed"})
	require.NoError(t, err)
	require.Equal(t, proxy.ID, cache.promotedID)
	require.False(t, cache.verified)
}

func TestAdminProxyIgnoresOldObservationForRevertedConnection(t *testing.T) {
	oldConfigAt := time.Now()
	proxy := Proxy{ID: 9, Protocol: "http", Host: "proxy.example", Port: 8080, UpdatedAt: oldConfigAt.Add(time.Minute)}
	info := &ProxyLatencyInfo{
		Success: true, ProxyConnectionDigest: proxyConnectionDigest(&proxy), ProxyConfigUpdatedAt: oldConfigAt,
		QualityStatus: "healthy", UpdatedAt: oldConfigAt.Add(time.Second),
	}
	cache := &proxyLatencyPromotionRecorder{observations: map[int64]*ProxyLatencyInfo{proxy.ID: info}}
	svc := &adminServiceImpl{proxyLatencyCache: cache}
	proxies := []ProxyWithAccountCount{{Proxy: proxy}}
	svc.attachProxyLatency(t.Context(), proxies)
	require.Empty(t, proxies[0].LatencyStatus)
	require.Empty(t, proxies[0].QualityStatus)

	info.ProxyConfigUpdatedAt = proxy.UpdatedAt
	svc.attachProxyLatency(t.Context(), proxies)
	require.Equal(t, "success", proxies[0].LatencyStatus)
	require.Equal(t, "healthy", proxies[0].QualityStatus)
}

func TestAdminProxyPartialUpdateClearsAndSetsSettings(t *testing.T) {
	expiry := time.Now().Add(time.Hour)
	backup := int64(10)
	zero := 0
	repo := &updatingProxyRepoStub{proxyRepoStub: &proxyRepoStub{}, proxy: &Proxy{ID: 9, ExpiresAt: &expiry, FallbackMode: FallbackModeProxy, BackupProxyID: &backup, ExpiryWarnDays: 7}}
	svc := &adminServiceImpl{proxyRepo: repo}
	got, err := svc.UpdateProxy(context.Background(), 9, &UpdateProxyInput{
		ClearExpiresAt: true, FallbackMode: FallbackModeNone, ClearBackupID: true, ExpiryWarnDays: &zero,
	})
	require.NoError(t, err)
	require.Nil(t, got.ExpiresAt)
	require.Nil(t, got.BackupProxyID)
	require.Equal(t, FallbackModeNone, got.FallbackMode)
	require.Zero(t, got.ExpiryWarnDays)
	days := 3
	got, err = svc.UpdateProxy(context.Background(), 9, &UpdateProxyInput{
		ExpiresAt: &expiry, FallbackMode: FallbackModeProxy, BackupProxyID: &backup, ExpiryWarnDays: &days,
	})
	require.NoError(t, err)
	require.Equal(t, &expiry, got.ExpiresAt)
	require.Equal(t, &backup, got.BackupProxyID)
	require.Equal(t, FallbackModeProxy, got.FallbackMode)
	require.Equal(t, days, got.ExpiryWarnDays)
}

func TestAdminProxyPartialUpdateValidatesMergedFallback(t *testing.T) {
	backup := int64(10)
	self := int64(9)
	negative := -1
	for _, tc := range []struct {
		name      string
		input     UpdateProxyInput
		wantError bool
	}{
		{name: "reuse existing backup", input: UpdateProxyInput{FallbackMode: FallbackModeProxy}},
		{name: "clear required backup", input: UpdateProxyInput{ClearBackupID: true}, wantError: true},
		{name: "self backup", input: UpdateProxyInput{BackupProxyID: &self}, wantError: true},
		{name: "negative warning", input: UpdateProxyInput{ExpiryWarnDays: &negative}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &updatingProxyRepoStub{proxyRepoStub: &proxyRepoStub{}, proxy: &Proxy{ID: 9, FallbackMode: FallbackModeProxy, BackupProxyID: &backup}}
			svc := &adminServiceImpl{proxyRepo: repo}
			_, err := svc.UpdateProxy(context.Background(), 9, &tc.input)
			if tc.wantError {
				require.Error(t, err)
				require.Zero(t, repo.updateCalls)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
