package service

import (
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPrivateImageCircuit(t *testing.T) {
	h := imageCircuits{state: make(map[imagePoolKey]imageCircuit)}
	k := imagePoolKey{156, "model"}
	now := time.Now()
	take := func(key imagePoolKey, at time.Time) *imagePermit {
		p, _ := h.reserve(key, at, false)
		return p
	}
	first, late := take(k, now), take(k, now)
	first.finish(now, imageUnavailable)
	late.finish(now.Add(time.Second), imageHealthy)
	require.Nil(t, take(k, now.Add(time.Minute)))
	require.NotNil(t, take(imagePoolKey{154, "model"}, now))
	later := now.Add(3 * time.Minute)
	trial := take(k, later)
	require.NotNil(t, trial)
	require.Nil(t, take(k, later))
	trial.finish(later, imageHealthy)
	require.NotNil(t, take(k, later))
	require.NotNil(t, take(k, later))
	require.False(t, HasOrderedImages(WithOrderedImages(t.Context(), &Group{}, "model")))
}
func TestPrivateImageTimeout(t *testing.T) {
	r, stop, cancel := imageHeaderBudget(httptest.NewRequest("POST", "/", nil), time.Millisecond)
	defer cancel()
	select {
	case <-r.Context().Done():
		require.False(t, stop())
	case <-time.After(time.Second):
		t.Fatal("no timeout")
	}
}

func TestPrivateImageRouteSnapshot(t *testing.T) {
	g := &Group{ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"m": {0, 10, 10, 20, 30, 40, -1}}}
	ctx := WithOrderedImages(t.Context(), g, "m")
	g.ModelRouting["m"][1] = 999
	require.Equal(t, []int64{10, 20, 30, 40}, ctx.Value(orderedImagesKey{}))
	require.Equal(t, 3, OrderedImageSwitchLimit(ctx, 10))
	require.Equal(t, 2, OrderedImageSwitchLimit(ctx, 2))
	require.Equal(t, 10, OrderedImageSwitchLimit(WithOrderedImages(t.Context(), g, "other"), 10))
}

func TestPrivateImageChainSkipsBusyAndCoolingWithoutRewinding(t *testing.T) {
	h := imageCircuits{state: make(map[imagePoolKey]imageCircuit)}
	ids := []int64{10, 20, 30, 40}
	accounts := []Account{{ID: 40}, {ID: 30}, {ID: 20}, {ID: 10}, {ID: 50}}
	down, _ := h.reserve(imagePoolKey{20, "m"}, time.Now(), false)
	down.finish(time.Now(), imageUnavailable)
	calls := []int64{}
	pick := func(skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		for i := range accounts {
			id := accounts[i].ID
			if _, ignored := skip[id]; ignored {
				continue
			}
			calls = append(calls, id)
			result := &AccountSelectionResult{Account: &accounts[i], Acquired: true}
			if id == 10 && len(calls) == 1 {
				result.Acquired = false
				result.WaitPlan = &AccountWaitPlan{}
			}
			return result, OpenAIAccountScheduleDecision{}, nil
		}
		return nil, OpenAIAccountScheduleDecision{}, ErrNoAvailableAccounts
	}
	first, _, err := h.selectOrdered(t.Context(), ids, accounts, "m", nil, pick)
	require.NoError(t, err)
	require.Equal(t, int64(30), first.Account.ID)
	next, _, err := h.selectOrdered(t.Context(), ids, accounts, "m", map[int64]struct{}{30: {}}, pick)
	require.NoError(t, err)
	require.Equal(t, int64(40), next.Account.ID)
	_, _, err = h.selectOrdered(t.Context(), ids, accounts, "m", map[int64]struct{}{40: {}}, pick)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Equal(t, []int64{10, 30, 40}, calls)
	// The next independent request gets the primary again.
	fresh, _, err := h.selectOrdered(t.Context(), ids, accounts, "m", nil, pick)
	require.NoError(t, err)
	require.Equal(t, int64(10), fresh.Account.ID)
}

func TestPrivateImageRefusal(t *testing.T) {
	require.NotNil(t, orderedImageRefusal([]byte(`{"code":"moderation_blocked","data":[]}`)))
	require.Nil(t, orderedImageRefusal([]byte(`{"error":{"code":"service_unavailable","message":"moderation service unavailable"}}`)))
	require.Nil(t, orderedImageRefusal([]byte(`{"data":[],"prompt":"content policy"}`)))
}
