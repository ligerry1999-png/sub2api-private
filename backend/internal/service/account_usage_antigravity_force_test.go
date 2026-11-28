//go:build unit

package service

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/stretchr/testify/require"
)

// A manual refresh (force=true) must not be answered from the antigravity usage cache: an
// account upgraded or reset upstream otherwise keeps showing old figures for the cache TTL.
func TestCachedAntigravityUsage_ForceSkipsFreshCache(t *testing.T) {
	s := &AccountUsageService{cache: NewUsageCache()}
	resetsAt := time.Now().Add(2 * time.Hour)
	stored := &UsageInfo{FiveHour: &UsageProgress{ResetsAt: &resetsAt}}
	s.cache.antigravityCache.Store(int64(6), &antigravityUsageCache{usageInfo: stored, timestamp: time.Now()})

	usage, ok := s.cachedAntigravityUsage(6, false)
	if !ok || usage == nil {
		t.Fatalf("fresh cache should answer a normal query, got ok=%v", ok)
	}
	if usage.FiveHour.RemainingSeconds <= 0 {
		t.Fatalf("remaining seconds should be recalculated, got %d", usage.FiveHour.RemainingSeconds)
	}
	if stored.FiveHour.RemainingSeconds != 0 {
		t.Fatal("recalculating a response must leave the cached observation untouched")
	}
	if usage, ok := s.cachedAntigravityUsage(6, true); ok || usage != nil {
		t.Fatalf("a forced query must skip the cache")
	}
}

func TestAntigravityQuotaCacheKeepsLatestStartedObservation(t *testing.T) {
	s := &AccountUsageService{cache: NewUsageCache()}
	now := time.Now()
	s.cache.storeAntigravityUsage(7, &antigravityUsageCache{
		usageInfo: &UsageInfo{Source: "newer"}, timestamp: now, startedAt: now.Add(-time.Second),
	})
	s.cache.storeAntigravityUsage(7, &antigravityUsageCache{
		usageInfo: &UsageInfo{Error: "older request failed"}, timestamp: now, startedAt: now.Add(-time.Minute),
		degraded: true,
	})
	usage, ok := s.cachedAntigravityUsage(7, false)
	if !ok || usage.Source != "newer" || usage.Error != "" {
		t.Fatalf("expected the latest observation, got %+v", usage)
	}
}

func TestAntigravityQuotaCacheKeepsSuccessfulObservationThroughTransientFailure(t *testing.T) {
	for _, failureFirst := range []bool{false, true} {
		s := &AccountUsageService{cache: NewUsageCache()}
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
			s.cache.storeAntigravityUsage(7, failed)
			s.cache.storeAntigravityUsage(7, good)
		} else {
			s.cache.storeAntigravityUsage(7, good)
			s.cache.storeAntigravityUsage(7, failed)
		}
		if usage, ok := s.cachedAntigravityUsage(7, false); !ok || usage.FiveHour == nil || usage.Error != "" {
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
	svc.cache.storeAntigravityUsage(account.ID, &antigravityUsageCache{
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

func TestCachedAntigravityUsage_ExpiredOrMissing(t *testing.T) {
	s := &AccountUsageService{cache: NewUsageCache()}
	if _, ok := s.cachedAntigravityUsage(7, false); ok {
		t.Fatalf("missing entry must miss")
	}
	s.cache.antigravityCache.Store(int64(7), &antigravityUsageCache{usageInfo: &UsageInfo{}, timestamp: time.Now().Add(-time.Hour)})
	if _, ok := s.cachedAntigravityUsage(7, false); ok {
		t.Fatalf("expired entry must miss")
	}
}
