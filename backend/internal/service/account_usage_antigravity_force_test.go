//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/stretchr/testify/require"
)

// A manual refresh (force=true) must not be answered from the antigravity usage cache: an
// account upgraded or reset upstream otherwise keeps showing old figures for the cache TTL.
func TestCachedAntigravityUsage_ForceSkipsFreshCache(t *testing.T) {
	s := &AccountUsageService{cache: NewUsageCache()}
	account := &Account{ID: 6}
	resetsAt := time.Now().Add(2 * time.Hour)
	stored := &UsageInfo{FiveHour: &UsageProgress{ResetsAt: &resetsAt}}
	s.storeAntigravityUsage(t.Context(), account, &antigravityUsageCache{usageInfo: stored, timestamp: time.Now()})

	usage, ok := s.cachedAntigravityUsage(t.Context(), account, false)
	if !ok || usage == nil {
		t.Fatalf("fresh cache should answer a normal query, got ok=%v", ok)
	}
	if usage.FiveHour.RemainingSeconds <= 0 {
		t.Fatalf("remaining seconds should be recalculated, got %d", usage.FiveHour.RemainingSeconds)
	}
	if stored.FiveHour.RemainingSeconds != 0 {
		t.Fatal("recalculating a response must leave the cached observation untouched")
	}
	if usage, ok := s.cachedAntigravityUsage(t.Context(), account, true); ok || usage != nil {
		t.Fatalf("a forced query must skip the cache")
	}
}

func TestAntigravityQuotaCacheKeepsLatestStartedObservation(t *testing.T) {
	s := &AccountUsageService{cache: NewUsageCache()}
	account := &Account{ID: 7}
	now := time.Now()
	s.storeAntigravityUsage(t.Context(), account, &antigravityUsageCache{
		usageInfo: &UsageInfo{Source: "newer"}, timestamp: now, startedAt: now.Add(-time.Second),
	})
	s.storeAntigravityUsage(t.Context(), account, &antigravityUsageCache{
		usageInfo: &UsageInfo{Error: "older request failed"}, timestamp: now, startedAt: now.Add(-time.Minute),
		degraded: true,
	})
	usage, ok := s.cachedAntigravityUsage(t.Context(), account, false)
	if !ok || usage.Source != "newer" || usage.Error != "" {
		t.Fatalf("expected the latest observation, got %+v", usage)
	}
}

func TestAntigravityQuotaCacheKeepsSuccessfulObservationThroughTransientFailure(t *testing.T) {
	for _, failureFirst := range []bool{false, true} {
		s := &AccountUsageService{cache: NewUsageCache()}
		account := &Account{ID: 7}
		now := time.Now()
		good := &antigravityUsageCache{
			usageInfo: &UsageInfo{Source: "upstream", FiveHour: &UsageProgress{Utilization: 12}},
			timestamp: now, startedAt: now.Add(-5 * time.Second),
		}
		failed := &antigravityUsageCache{
			usageInfo: &UsageInfo{Error: "short network failure"},
			timestamp: now, startedAt: now.Add(-time.Second), degraded: true,
		}
		if failureFirst {
			s.storeAntigravityUsage(t.Context(), account, failed)
			s.storeAntigravityUsage(t.Context(), account, good)
		} else {
			s.storeAntigravityUsage(t.Context(), account, good)
			s.storeAntigravityUsage(t.Context(), account, failed)
		}
		if usage, ok := s.cachedAntigravityUsage(t.Context(), account, false); !ok || usage.FiveHour == nil || usage.Error != "" {
			t.Fatalf("expected the successful observation, got %+v", usage)
		}
	}
}

func TestAntigravityForcedUnauthorizedReplacesFreshQuota(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "UNAUTHENTICATED", http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)
	baseURLs := antigravity.BaseURLs
	t.Cleanup(func() { antigravity.BaseURLs = baseURLs })
	antigravity.BaseURLs = []string{upstream.URL}
	account := &Account{
		ID: 7, Platform: PlatformAntigravity, Type: AccountTypeOAuth, Status: StatusActive,
		Credentials: map[string]any{"access_token": "fixture", "project_id": "fixture"},
	}
	svc := &AccountUsageService{
		cache: NewUsageCache(), antigravityQuotaFetcher: NewAntigravityQuotaFetcher(nil, &config.Config{}),
	}
	now := time.Now()
	svc.storeAntigravityUsage(t.Context(), account, &antigravityUsageCache{
		usageInfo: &UsageInfo{FiveHour: &UsageProgress{Utilization: 12}}, timestamp: now, startedAt: now.Add(-time.Second),
	})

	forced, err := svc.getUsageForAccount(t.Context(), account, true)
	require.NoError(t, err)
	require.True(t, forced.NeedsReauth)
	ordinary, err := svc.getUsageForAccount(t.Context(), account, false)
	require.NoError(t, err)
	require.True(t, ordinary.NeedsReauth)
	require.Equal(t, errorCodeUnauthenticated, ordinary.ErrorCode)
	require.Nil(t, ordinary.FiveHour)
}

func TestAntigravityOlderSuccessfulProbeCannotRecoverAfterUnauthorized(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	var probes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path != "/v1internal:fetchAvailableModels" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		switch probes.Add(1) {
		case 1:
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
		case 2:
			http.Error(w, "UNAUTHENTICATED", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{"quotaInfo":{"remainingFraction":0.25}}}}`))
	}))
	t.Cleanup(upstream.Close)
	baseURLs := antigravity.BaseURLs
	t.Cleanup(func() { antigravity.BaseURLs = baseURLs })
	antigravity.BaseURLs = []string{upstream.URL}
	account := Account{
		ID: 7, Platform: PlatformAntigravity, Type: AccountTypeOAuth, Status: StatusError,
		ErrorMessage: "token refresh failed",
		Credentials:  map[string]any{"access_token": "fixture", "project_id": "fixture"},
	}
	repo := &antigravityUsageErrorRepo{
		usageErrorAccountRepo: usageErrorAccountRepo{stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{account}}},
	}
	svc := &AccountUsageService{
		accountRepo: repo, cache: NewUsageCache(),
		antigravityQuotaFetcher: NewAntigravityQuotaFetcher(nil, &config.Config{}),
	}
	type result struct {
		usage *UsageInfo
		err   error
	}
	ordinaryDone := make(chan result, 1)
	go func() {
		ordinaryAccount := account
		usage, err := svc.getUsageForAccount(ctx, &ordinaryAccount, false)
		ordinaryDone <- result{usage: usage, err: err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("ordinary probe did not start")
	}
	forcedAccount := account
	forced, err := svc.getUsageForAccount(ctx, &forcedAccount, true)
	require.NoError(t, err)
	require.True(t, forced.NeedsReauth)
	release <- struct{}{}
	select {
	case ordinary := <-ordinaryDone:
		require.NoError(t, ordinary.err)
		require.True(t, ordinary.usage.NeedsReauth)
	case <-ctx.Done():
		t.Fatal("ordinary probe did not finish")
	}
	require.Zero(t, repo.clearCalls)

	recovered, err := svc.getUsageForAccount(ctx, &forcedAccount, true)
	require.NoError(t, err)
	require.False(t, recovered.NeedsReauth)
	require.Equal(t, 1, repo.clearCalls)
}

func TestCachedAntigravityUsage_ExpiredOrMissing(t *testing.T) {
	s := &AccountUsageService{cache: NewUsageCache()}
	account := &Account{ID: 7}
	if _, ok := s.cachedAntigravityUsage(t.Context(), account, false); ok {
		t.Fatalf("missing entry must miss")
	}
	s.storeAntigravityUsage(t.Context(), account, &antigravityUsageCache{usageInfo: &UsageInfo{}, timestamp: time.Now().Add(-time.Hour)})
	if _, ok := s.cachedAntigravityUsage(t.Context(), account, false); ok {
		t.Fatalf("expired entry must miss")
	}
}

type antigravityUsageErrorRepo struct {
	usageErrorAccountRepo
	failRecovery bool
	onClear      func()
}

func (r *antigravityUsageErrorRepo) ClearUsageErrorIfUnchanged(ctx context.Context, id int64, message string, revision time.Time) (bool, error) {
	if r.onClear != nil {
		r.onClear()
	}
	account, err := r.GetByID(ctx, id)
	if err != nil {
		return false, err
	}
	if account.Status != StatusError || account.ErrorMessage != message || !account.UpdatedAt.Equal(revision) {
		return false, nil
	}
	if r.failRecovery {
		r.failRecovery = false
		r.clearCalls++
		return false, errors.New("temporary write failure")
	}
	err = r.ClearError(ctx, id)
	return err == nil, err
}

func TestAntigravityCachedQuotaRetriesOnlyTheAcceptedRecovery(t *testing.T) {
	now := time.Now()
	account := Account{ID: 7, Status: StatusError, ErrorMessage: "token refresh failed", UpdatedAt: now}
	for _, newerUnauthorized := range []bool{false, true} {
		repo := &antigravityUsageErrorRepo{
			usageErrorAccountRepo: usageErrorAccountRepo{stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{account}}},
			failRecovery:          true,
		}
		svc := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
		repo.onClear = func() {
			state := svc.cache.antigravityUsageState(account.ID)
			if state.mu.TryLock() {
				state.mu.Unlock()
				t.Fatal("recovery write must be serialized with observation changes")
			}
		}
		good := &antigravityUsageCache{
			usageInfo: &UsageInfo{FiveHour: &UsageProgress{Utilization: 12}}, timestamp: now, startedAt: now,
		}
		require.True(t, svc.storeAntigravityUsage(t.Context(), &account, good))
		require.Equal(t, 1, repo.clearCalls)
		if newerUnauthorized {
			require.True(t, svc.storeAntigravityUsage(t.Context(), &account, &antigravityUsageCache{
				usageInfo: &UsageInfo{NeedsReauth: true, ErrorCode: errorCodeUnauthenticated},
				timestamp: now, startedAt: now.Add(time.Second),
			}))
		}
		usage, ok := svc.cachedAntigravityUsage(t.Context(), &account, false)
		require.True(t, ok)
		require.Equal(t, newerUnauthorized, usage.NeedsReauth)
		if newerUnauthorized {
			require.Equal(t, 1, repo.clearCalls)
		} else {
			require.Equal(t, 2, repo.clearCalls)
			require.Equal(t, 12.0, usage.FiveHour.Utilization)
			_, ok = svc.cachedAntigravityUsage(t.Context(), &account, false)
			require.True(t, ok)
			require.Equal(t, 2, repo.clearCalls)
		}
	}
}

func TestAntigravityScopedQuotaReadDefersRecoveryForFullAdmin(t *testing.T) {
	now := time.Now()
	account := Account{ID: 7, Status: StatusError, ErrorMessage: "token refresh failed", UpdatedAt: now}
	repo := &antigravityUsageErrorRepo{
		usageErrorAccountRepo: usageErrorAccountRepo{stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{account}}},
	}
	svc := &AccountUsageService{cache: NewUsageCache(), accountRepo: repo}
	scoped := adminaccess.WithPrincipal(t.Context(), &adminaccess.Principal{})
	require.True(t, svc.storeAntigravityUsage(scoped, &account, &antigravityUsageCache{
		usageInfo: &UsageInfo{FiveHour: &UsageProgress{Utilization: 12}}, timestamp: now, startedAt: now,
	}))
	_, ok := svc.cachedAntigravityUsage(scoped, &account, false)
	require.True(t, ok)
	require.Zero(t, repo.clearCalls)

	newer := account
	newer.UpdatedAt = now.Add(time.Second)
	_, ok = svc.cachedAntigravityUsage(t.Context(), &newer, false)
	require.True(t, ok)
	require.Zero(t, repo.clearCalls)

	usage, ok := svc.cachedAntigravityUsage(t.Context(), &account, false)
	require.True(t, ok)
	require.Equal(t, 12.0, usage.FiveHour.Utilization)
	require.Equal(t, 1, repo.clearCalls)
}
