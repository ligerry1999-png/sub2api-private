package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPrivateImageBurstAndFaultIsolation(t *testing.T) {
	h := imageCircuits{state: make(map[imagePoolKey]imageCircuit)}
	ids := []int64{31, 32, 33}
	accounts := []Account{{ID: 31}, {ID: 32}, {ID: 33}}
	pick := func(skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		for i, id := range ids {
			if _, ignored := skip[id]; !ignored {
				return &AccountSelectionResult{Account: &accounts[i], Acquired: true}, OpenAIAccountScheduleDecision{}, nil
			}
		}
		return nil, OpenAIAccountScheduleDecision{}, ErrNoAvailableAccounts
	}
	selectOne := func(ctx context.Context) (*AccountSelectionResult, error) {
		a, _, e := h.selectOrdered(ctx, ids, accounts, "m", nil, pick)
		return a, e
	}
	// Keep all five calls outstanding until the scheduler has made every choice.
	var wg sync.WaitGroup
	ctx := t.Context()
	batch := make(chan *AccountSelectionResult, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); s, _ := selectOne(ctx); batch <- s }()
	}
	wg.Wait()
	close(batch)
	counts := map[int64]int{}
	for s := range batch {
		require.NotNil(t, s)
		counts[s.Account.ID]++
		if s.Account.ID == 31 {
			s.ReportOrderedImage(nil, errImageOriginUncertain)
		} else {
			s.ReportOrderedImage(&OpenAIForwardResult{ImageCount: 1}, nil)
		}
		s.ReleaseImagePermit()
	}
	require.Equal(t, map[int64]int{31: 1, 32: 1, 33: 3}, counts)
	next, e := selectOne(ctx)
	require.NoError(t, e)
	require.Equal(t, int64(32), next.Account.ID)
	next.ReleaseImagePermit()
	// Polling a saved origin never consumes the new-generation probe.
	ctx = context.WithValue(ctx, originJournalKey{}, imageOriginJournal{previous: &ImageOriginReceipt{AccountID: 31}})
	read, e := selectOne(ctx)
	require.NoError(t, e)
	require.Equal(t, int64(31), read.Account.ID)
	read.ReportOrderedImage(&OpenAIForwardResult{ImageCount: 1}, nil)
	require.True(t, h.state[imagePoolKey{31, "m"}].Until.After(time.Now()))
}

func TestPrivateImageNoCustomerProbeAndStaleSuccess(t *testing.T) {
	h := imageCircuits{state: make(map[imagePoolKey]imageCircuit)}
	k := imagePoolKey{31, "m"}
	now := time.Now()
	stale, _ := h.reserve(k, now, false)
	fault, _ := h.reserve(k, now, false)
	fault.finish(now, imageUnavailable)
	stale.finish(now.Add(7*time.Minute), imageHealthy)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			permit, _ := h.reserve(k, now.Add(24*time.Hour), false)
			if permit != nil {
				t.Error("customer acquired a quarantined route")
			}
		}()
	}
	wg.Wait()
	require.Equal(t, 3*time.Minute, h.state[k].Cooldown)
	require.Zero(t, h.state[k].pending)
}

func TestPrivateImageBusyTrialAndColdOverflow(t *testing.T) {
	h := imageCircuits{state: make(map[imagePoolKey]imageCircuit)}
	k := imagePoolKey{31, "m"}
	p, _ := h.reserve(k, time.Now(), false)
	p.finish(time.Now().Add(-4*time.Minute), imageUnavailable)
	ids := []int64{31, 32}
	accounts := []Account{{ID: 31}, {ID: 32}}
	busy := func(skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		return nil, OpenAIAccountScheduleDecision{}, ErrNoAvailableAccounts
	}
	_, _, e := h.selectOrdered(t.Context(), ids, accounts, "m", nil, busy)
	require.ErrorIs(t, e, ErrNoAvailableAccounts)
	trial, _ := h.reserve(k, time.Now(), true)
	require.Nil(t, trial)
	k.model = "other"
	p, _ = h.reserve(k, time.Now(), true)
	defer p.finish(time.Now(), imageHealthy)
	result, _, e := h.selectOrdered(t.Context(), ids, accounts, "other", nil, func(skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		if _, skipPrimary := skip[31]; skipPrimary {
			return busy(skip)
		}
		return &AccountSelectionResult{Account: &accounts[0], Acquired: true}, OpenAIAccountScheduleDecision{}, nil
	})
	require.NoError(t, e)
	require.Equal(t, k.account, result.Account.ID)
	result.ReleaseImagePermit()
}

func TestOrderedImageQuarantineNotLocalBusy(t *testing.T) {
	h := imageCircuits{state: make(map[imagePoolKey]imageCircuit)}
	k := imagePoolKey{31, "m"}
	busy := func(skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		return nil, OpenAIAccountScheduleDecision{}, ErrNoAvailableAccounts
	}
	pick := func(ids ...int64) error {
		_, _, err := h.selectOrdered(t.Context(), ids, []Account{{ID: 31}, {ID: 32}}, k.model, nil, busy)
		return err
	}
	require.ErrorIs(t, pick(31), ErrNoAvailableAccounts)
	require.NotErrorIs(t, pick(31), ErrOrderedImageQuarantined)
	permit, _ := h.reserve(k, time.Now(), false)
	permit.finish(time.Now(), imageUnavailable)
	require.ErrorIs(t, pick(31), ErrOrderedImageQuarantined)
	require.NotErrorIs(t, pick(31, 32), ErrOrderedImageQuarantined)
	h.state[k] = imageCircuit{imageGate: imageGate{Ramp: 1}}
	stage, _ := h.reserve(k, time.Now(), false)
	require.NotNil(t, stage)
	require.NotErrorIs(t, pick(31), ErrOrderedImageQuarantined)
	stage.finish(time.Now(), imageNeutral)
	require.True(t, orderedCapacityRejection(503, []byte("No available compatible accounts")))
}
