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

func TestGatewayCacheCompletesOverlappingStickyAttempts(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache, ok := NewGatewayCache(client).(*gatewayCache)
	require.True(t, ok)
	ctx := t.Context()
	const groupID, oldAccount, newAccount int64 = 7, 9401, 9499
	const session = "rebound-session"
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, newAccount, time.Minute))
	missing, err := cache.MarkSessionBindingRevision(ctx, groupID, session, oldAccount, time.Hour)
	require.NoError(t, err)
	require.Empty(t, missing)
	oldRevision, err := cache.MarkSessionBindingRevision(ctx, groupID, session, newAccount, time.Hour)
	require.NoError(t, err)
	require.NotEmpty(t, oldRevision)

	newRevision, err := cache.MarkSessionBindingRevision(ctx, groupID, session, newAccount, time.Hour)
	require.NoError(t, err)
	require.NotEmpty(t, newRevision)
	require.NotEqual(t, oldRevision, newRevision)
	deleted, err := cache.FinishSessionBindingAttempt(ctx, groupID, session, newAccount, oldRevision, true)
	require.NoError(t, err)
	require.False(t, deleted)
	deleted, err = cache.FinishSessionBindingAttempt(ctx, groupID, session, oldAccount, newRevision, true)
	require.NoError(t, err)
	require.False(t, deleted)
	account, err := cache.GetSessionAccountID(ctx, groupID, session)
	require.NoError(t, err)
	require.Equal(t, newAccount, account)
	deleted, err = cache.FinishSessionBindingAttempt(ctx, groupID, session, newAccount, newRevision, false)
	require.NoError(t, err)
	require.True(t, deleted)
	_, err = cache.GetSessionAccountID(ctx, groupID, session)
	require.ErrorIs(t, err, service.ErrStickySessionNotFound)
}

func TestGatewayCacheCompletesStickyAttemptAfterLaterOrdinaryFailure(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, accountID int64 = 7, 9499
	const session = "ordinary-failure-overlap"
	const ttl = time.Minute
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, ttl))
	first, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, time.Hour)
	require.NoError(t, err)
	require.NotEmpty(t, first)
	require.NoError(t, cache.RefreshSessionTTL(ctx, groupID, session, ttl))
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, ttl))
	second, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, time.Hour)
	require.NoError(t, err)
	require.NotEmpty(t, second)

	deleted, err := cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, second, false)
	require.NoError(t, err)
	require.False(t, deleted)
	deleted, err = cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, first, true)
	require.NoError(t, err)
	require.True(t, deleted)
	_, err = cache.GetSessionAccountID(ctx, groupID, session)
	require.ErrorIs(t, err, service.ErrStickySessionNotFound)
}

func TestGatewayCacheConfirmedStickyBindingCancelsPendingCleanup(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, accountID int64 = 7, 9499
	const session = "success-overlap"
	const ttl = time.Minute
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, ttl))
	first, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, time.Hour)
	require.NoError(t, err)
	second, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, time.Hour)
	require.NoError(t, err)
	deleted, err := cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, first, true)
	require.NoError(t, err)
	require.False(t, deleted)
	require.NoError(t, cache.ConfirmSessionBindingAttempt(ctx, groupID, session, accountID, second, ttl, false))
	deleted, err = cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, second, true)
	require.NoError(t, err)
	require.False(t, deleted)
	bound, err := cache.GetSessionAccountID(ctx, groupID, session)
	require.NoError(t, err)
	require.Equal(t, accountID, bound)
}

func TestGatewayCacheOldCompatibilityAttemptCannotConfirmReboundSession(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, accountID int64 = 7, 9499
	const session = "rebound-compat-session"
	const ttl = time.Minute
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, ttl))
	old, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, time.Hour)
	require.NoError(t, err)
	require.NotEmpty(t, old)

	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID+1, ttl))
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, ttl))
	current, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, time.Hour)
	require.NoError(t, err)
	require.NotEmpty(t, current)
	require.NoError(t, cache.ConfirmSessionBindingAttempt(ctx, groupID, session, accountID, old, 2*ttl, false))
	require.Equal(t, ttl, mr.TTL(buildSessionKey(groupID, session)))

	deleted, err := cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, current, true)
	require.NoError(t, err)
	require.True(t, deleted)
}

func TestGatewayCacheRenewedStickyBindingInvalidatesRevision(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, accountID int64 = 7, 9401
	const session = "renewed-session"
	const ttl = time.Minute

	for name, renew := range map[string]func(*testing.T){
		"same account write": func(t *testing.T) {
			require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, ttl))
		},
		"same account compare and bind": func(t *testing.T) {
			bound, err := cache.CompareAndBindSessionAccountID(ctx, groupID, session, accountID, ttl)
			require.NoError(t, err)
			require.True(t, bound)
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, cache.DeleteSessionAccountID(ctx, groupID, session))
			revision, err := cache.ReserveSessionAccountID(ctx, groupID, session, accountID, ttl, true)
			require.NoError(t, err)
			require.NotEmpty(t, revision)
			renew(t)
			deleted, err := cache.CompareAndDeleteSessionAccountID(ctx, groupID, session, accountID, revision)
			require.NoError(t, err)
			require.False(t, deleted)
			boundAccountID, err := cache.GetSessionAccountID(ctx, groupID, session)
			require.NoError(t, err)
			require.Equal(t, accountID, boundAccountID)
		})
	}
}

func TestGatewayCacheReservedStickyBindingWaitsForOtherAttempts(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, firstAccount, secondAccount int64 = 7, 9401, 9499
	const session = "provisional-stream"
	const ttl = time.Minute

	for _, test := range []struct {
		name             string
		secondSucceeds   bool
		secondUsesCompat bool
	}{
		{name: "both forwards fail"},
		{name: "second forward confirms", secondSucceeds: true},
		{name: "in-flight compat request confirms", secondSucceeds: true, secondUsesCompat: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, cache.DeleteSessionAccountID(ctx, groupID, session))
			unaccepted, err := cache.ReserveSessionAccountID(ctx, groupID, session, firstAccount, ttl, false)
			require.NoError(t, err)
			require.Empty(t, unaccepted)
			first, err := cache.ReserveSessionAccountID(ctx, groupID, session, firstAccount, ttl, true)
			require.NoError(t, err)
			require.NotEmpty(t, first)

			var second string
			if test.secondUsesCompat {
				second, err = cache.MarkSessionBindingRevision(ctx, groupID, session, firstAccount, ttl)
			} else {
				second, err = cache.ReserveSessionAccountID(ctx, groupID, session, firstAccount, ttl, false)
			}
			require.NoError(t, err)
			require.NotEmpty(t, second)
			require.NotEqual(t, first, second)
			require.NoError(t, cache.RefreshSessionTTL(ctx, groupID, session, 2*ttl))
			require.Equal(t, ttl, mr.TTL(buildSessionKey(groupID, session)))
			require.Equal(t, ttl, mr.TTL(sessionRevisionKey(buildSessionKey(groupID, session))))

			deleted, err := cache.CompareAndDeleteSessionAccountID(ctx, groupID, session, firstAccount, first)
			require.NoError(t, err)
			require.False(t, deleted)
			competing, err := cache.ReserveSessionAccountID(ctx, groupID, session, secondAccount, ttl, true)
			require.NoError(t, err)
			require.Empty(t, competing)
			account, err := cache.GetSessionAccountID(ctx, groupID, session)
			require.NoError(t, err)
			require.Equal(t, firstAccount, account)

			if test.secondUsesCompat {
				require.NoError(t, cache.ConfirmSessionBindingAttempt(ctx, groupID, session, firstAccount, second, ttl, false))
			} else if test.secondSucceeds {
				bound, err := cache.CompareAndBindSessionAccountID(ctx, groupID, session, firstAccount, ttl)
				require.NoError(t, err)
				require.True(t, bound)
			}
			deleted, err = cache.CompareAndDeleteSessionAccountID(ctx, groupID, session, firstAccount, second)
			require.NoError(t, err)
			require.Equal(t, !test.secondSucceeds, deleted)
			bound, err := cache.CompareAndBindSessionAccountID(ctx, groupID, session, secondAccount, ttl)
			require.NoError(t, err)
			require.Equal(t, !test.secondSucceeds, bound)
		})
	}
}

func TestGatewayCacheCompatibilityCleanupKeepsInFlightForward(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, accountID int64 = 7, 9401
	const session = "compat-empty-while-forward-active"
	const ttl = time.Minute
	forward, err := cache.ReserveSessionAccountID(ctx, groupID, session, accountID, ttl, true)
	require.NoError(t, err)
	require.NotEmpty(t, forward)
	compat, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, ttl)
	require.NoError(t, err)
	require.NotEmpty(t, compat)
	deleted, err := cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, compat, true)
	require.NoError(t, err)
	require.False(t, deleted)
	current, err := cache.GetSessionAccountID(ctx, groupID, session)
	require.NoError(t, err)
	require.Equal(t, accountID, current)
	bound, err := cache.CompareAndBindSessionAccountID(ctx, groupID, session, accountID, ttl)
	require.NoError(t, err)
	require.True(t, bound)
	deleted, err = cache.CompareAndDeleteSessionAccountID(ctx, groupID, session, accountID, forward)
	require.NoError(t, err)
	require.False(t, deleted)
}

func TestGatewayCacheRefreshStickyTTLWithPositiveSubsecondDuration(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, accountID int64 = 7, 9401
	const session = "subsecond-refresh"
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, time.Minute))
	require.NoError(t, cache.RefreshSessionTTL(ctx, groupID, session, 500*time.Microsecond))
	bound, err := cache.GetSessionAccountID(ctx, groupID, session)
	require.NoError(t, err)
	require.Equal(t, accountID, bound)
	require.Equal(t, time.Second, mr.TTL(buildSessionKey(groupID, session)))
}

func TestGatewayCacheCompatibilityAttemptUsesRenewedBindingTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, accountID int64 = 7, 9401
	const session = "renewed-compat-session"
	const ttl = time.Minute
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, ttl))
	first, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, time.Hour)
	require.NoError(t, err)
	require.NotEmpty(t, first)

	mr.FastForward(ttl - time.Second)
	require.NoError(t, cache.RefreshSessionTTL(ctx, groupID, session, ttl))
	require.Equal(t, ttl, mr.TTL(sessionCompatAttemptsKey(buildSessionKey(groupID, session))))
	second, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, time.Hour)
	require.NoError(t, err)
	require.NotEmpty(t, second)
	mr.FastForward(2 * time.Second)

	deleted, err := cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, first, false)
	require.NoError(t, err)
	require.False(t, deleted)
	deleted, err = cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, second, true)
	require.NoError(t, err)
	require.True(t, deleted)
}

func TestGatewayCacheExpiredCompatibilityAttemptDoesNotBlockCleanup(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, accountID int64 = 7, 9401
	const session = "compat-abandoned"
	const attemptTTL = time.Minute
	now := time.Date(2026, time.November, 28, 12, 0, 0, 0, time.UTC)
	mr.SetTime(now)
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, time.Hour))
	old, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, attemptTTL)
	require.NoError(t, err)
	require.NotEmpty(t, old)

	mr.SetTime(now.Add(2 * attemptTTL))
	require.NoError(t, cache.RefreshSessionTTL(ctx, groupID, session, time.Hour))
	fresh, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, attemptTTL)
	require.NoError(t, err)
	require.NotEmpty(t, fresh)
	require.NoError(t, cache.ConfirmSessionBindingAttempt(ctx, groupID, session, accountID, old, time.Hour, false))

	deleted, err := cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, fresh, true)
	require.NoError(t, err)
	require.True(t, deleted)
	_, err = cache.GetSessionAccountID(ctx, groupID, session)
	require.ErrorIs(t, err, service.ErrStickySessionNotFound)
}

func TestGatewayCacheLateSuccessfulReservation(t *testing.T) {
	const groupID, accountID, anotherAccountID int64 = 7, 9401, 9499
	const session = "late-success"
	const ttl = time.Minute

	for _, tt := range []struct {
		name           string
		restoreMissing bool
		replacement    int64
		wantAccount    int64
	}{
		{name: "restore expired binding", restoreMissing: true, wantAccount: accountID},
		{name: "preserve a new attempt at the same account", restoreMissing: true, replacement: accountID, wantAccount: accountID},
		{name: "preserve a new attempt at another account", restoreMissing: true, replacement: anotherAccountID, wantAccount: anotherAccountID},
		{name: "confirmation without restore keeps the session unbound"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = client.Close() })
			cache := &gatewayCache{rdb: client}
			ctx := t.Context()

			revision, err := cache.ReserveSessionAccountID(ctx, groupID, session, accountID, ttl, true)
			require.NoError(t, err)
			require.NotEmpty(t, revision)
			mr.FastForward(2 * ttl)
			_, err = cache.GetSessionAccountID(ctx, groupID, session)
			require.ErrorIs(t, err, service.ErrStickySessionNotFound)

			var replacementRevision string
			if tt.replacement != 0 {
				replacementRevision, err = cache.ReserveSessionAccountID(ctx, groupID, session, tt.replacement, ttl, true)
				require.NoError(t, err)
				require.NotEmpty(t, replacementRevision)
			}

			require.NoError(t, cache.ConfirmSessionBindingAttempt(ctx, groupID, session, accountID, revision, ttl, tt.restoreMissing))
			bound, err := cache.GetSessionAccountID(ctx, groupID, session)
			if tt.wantAccount == 0 {
				require.ErrorIs(t, err, service.ErrStickySessionNotFound)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantAccount, bound)
			if replacementRevision != "" {
				deleted, err := cache.FinishSessionBindingAttempt(ctx, groupID, session, tt.replacement, replacementRevision, true)
				require.NoError(t, err)
				require.True(t, deleted, "late success must leave the current attempt in control")
			}
		})
	}
}

func TestGatewayCacheLastExpiredAttemptCompletesPendingCleanup(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, accountID int64 = 7, 9401
	const session = "compat-pending-cleanup"
	const attemptTTL = time.Minute
	now := time.Date(2026, time.November, 28, 12, 0, 0, 0, time.UTC)
	mr.SetTime(now)
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, time.Hour))
	first, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, attemptTTL)
	require.NoError(t, err)
	require.NotEmpty(t, first)
	second, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, attemptTTL)
	require.NoError(t, err)
	require.NotEmpty(t, second)
	deleted, err := cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, first, true)
	require.NoError(t, err)
	require.False(t, deleted)

	mr.FastForward(attemptTTL + time.Second)
	mr.SetTime(now.Add(attemptTTL + time.Second))
	require.NoError(t, cache.RefreshSessionTTL(ctx, groupID, session, time.Hour))
	deleted, err = cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, second, false)
	require.NoError(t, err)
	require.True(t, deleted)
	_, err = cache.GetSessionAccountID(ctx, groupID, session)
	require.ErrorIs(t, err, service.ErrStickySessionNotFound)
}

func TestGatewayCacheLookupCleansAbandonedCompatibilityAttempt(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const groupID, accountID int64 = 7, 9401
	const session = "abandoned-cleanup-before-scheduling"
	const attemptTTL = time.Minute
	now := time.Date(2026, time.November, 28, 12, 0, 0, 0, time.UTC)
	mr.SetTime(now)
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, accountID, time.Hour))
	first, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, attemptTTL)
	require.NoError(t, err)
	require.NotEmpty(t, first)
	abandoned, err := cache.MarkSessionBindingRevision(ctx, groupID, session, accountID, attemptTTL)
	require.NoError(t, err)
	require.NotEmpty(t, abandoned)
	deleted, err := cache.FinishSessionBindingAttempt(ctx, groupID, session, accountID, first, true)
	require.NoError(t, err)
	require.False(t, deleted)
	bound, err := cache.GetSessionAccountID(ctx, groupID, session)
	require.NoError(t, err)
	require.Equal(t, accountID, bound)

	mr.FastForward(attemptTTL + time.Second)
	mr.SetTime(now.Add(attemptTTL + time.Second))
	require.NoError(t, cache.RefreshSessionTTL(ctx, groupID, session, time.Hour))
	_, err = cache.GetSessionAccountID(ctx, groupID, session)
	require.ErrorIs(t, err, service.ErrStickySessionNotFound)
	boundElsewhere, err := cache.CompareAndBindSessionAccountID(ctx, groupID, session, accountID+1, time.Hour)
	require.NoError(t, err)
	require.True(t, boundElsewhere)
}

func TestGatewayCacheCompareAndBindSessionAccountID(t *testing.T) {
	const (
		groupID    = int64(7)
		session    = "cas-session"
		account    = int64(9401)
		other      = int64(9499)
		bindTTL    = 10 * time.Minute
		initialTTL = 2 * time.Minute
	)
	for _, tt := range []struct {
		name        string
		current     int64 // 0 = 键不存在
		replaceable []int64
		write       bool
		// refresh keeps the value and only renews the TTL.
		refresh   bool
		wantValue int64
	}{
		{name: "missing key is written", write: true, wantValue: account},
		{name: "account itself only refreshes", current: account, refresh: true, wantValue: account},
		{name: "different account is left alone", current: other, wantValue: other},
		{name: "tentative fallback may be replaced after retry", current: other, replaceable: []int64{other}, write: true, wantValue: account},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = client.Close() })
			cache := NewGatewayCache(client)
			comparable, ok := cache.(service.GatewayStickySessionCompareCache)
			require.True(t, ok, "the Redis cache must expose the compare capability")
			ctx := context.Background()
			if tt.current != 0 {
				require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, tt.current, initialTTL))
			}

			bound, err := comparable.CompareAndBindSessionAccountID(ctx, groupID, session, account, bindTTL, tt.replaceable...)
			require.NoError(t, err)
			require.Equal(t, tt.write || tt.refresh, bound, "the write must be decided on the current value alone")

			got, err := cache.GetSessionAccountID(ctx, groupID, session)
			require.NoError(t, err)
			require.Equal(t, tt.wantValue, got)
			ttl := mr.TTL(buildSessionKey(groupID, session))
			if tt.write || tt.refresh {
				require.Greater(t, ttl, bindTTL-time.Minute, "a write must carry the new TTL")
				require.LessOrEqual(t, ttl, bindTTL)
				return
			}
			require.Greater(t, ttl, initialTTL-time.Minute, "a left-alone key keeps its TTL")
			require.LessOrEqual(t, ttl, initialTTL)
		})
	}
}

func TestGatewayCacheCompareAndRollbackSessionAccountID(t *testing.T) {
	const (
		groupID     = int64(7)
		session     = "rollback-session"
		tentative   = int64(9499)
		original    = int64(9401)
		concurrent  = int64(8123)
		initialTTL  = 3 * time.Minute
		fallbackTTL = 10 * time.Minute
	)
	for _, tt := range []struct {
		name      string
		current   int64 // 0 = missing
		restore   int64 // 0 = delete
		wantActed bool
		wantValue int64 // 0 = expect missing
	}{
		{name: "matching tentative restores original", current: tentative, restore: original, wantActed: true, wantValue: original},
		{name: "matching tentative deletes when restore is zero", current: tentative, restore: 0, wantActed: true, wantValue: 0},
		{name: "concurrent rebind is left untouched on restore", current: concurrent, restore: original, wantActed: false, wantValue: concurrent},
		{name: "concurrent rebind is left untouched on delete", current: concurrent, restore: 0, wantActed: false, wantValue: concurrent},
		{name: "missing key is no-op", current: 0, restore: original, wantActed: false, wantValue: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = client.Close() })
			cache := NewGatewayCache(client)
			rollbackable, ok := cache.(service.GatewayStickySessionRollbackCache)
			require.True(t, ok, "the Redis cache must expose the rollback capability")
			ctx := context.Background()
			if tt.current != 0 {
				require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, tt.current, initialTTL))
			}

			acted, err := rollbackable.CompareAndRollbackSessionAccountID(ctx, groupID, session, tentative, tt.restore, fallbackTTL)
			require.NoError(t, err)
			require.Equal(t, tt.wantActed, acted)

			got, err := cache.GetSessionAccountID(ctx, groupID, session)
			if tt.wantValue == 0 {
				require.ErrorIs(t, err, service.ErrStickySessionNotFound)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantValue, got)
			ttl := mr.TTL(buildSessionKey(groupID, session))
			require.Greater(t, ttl, initialTTL-time.Minute, "restored or untouched key preserves remaining TTL")
			require.LessOrEqual(t, ttl, initialTTL)
		})
	}

	t.Run("restoring a persisted key without TTL applies fallbackTTL", func(t *testing.T) {
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		cache := NewGatewayCache(client)
		rollbackable, ok := cache.(service.GatewayStickySessionRollbackCache)
		require.True(t, ok)
		ctx := context.Background()
		key := buildSessionKey(groupID, session)
		require.NoError(t, mr.Set(key, "9499"))

		acted, err := rollbackable.CompareAndRollbackSessionAccountID(ctx, groupID, session, tentative, original, fallbackTTL)
		require.NoError(t, err)
		require.True(t, acted)

		got, err := cache.GetSessionAccountID(ctx, groupID, session)
		require.NoError(t, err)
		require.Equal(t, original, got)
		ttl := mr.TTL(key)
		require.Greater(t, ttl, fallbackTTL-time.Minute)
		require.LessOrEqual(t, ttl, fallbackTTL)
	})
}
