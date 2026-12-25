package service

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// Only explicit model routes on image groups opt in. Reuse the standard
// scheduler for auth, model support, rate limits, size rules and slot leases.
type orderedImagesKey struct{}
type imagePoolKey struct {
	account int64
	model   string
}
type imageCircuit struct{ until, probeUntil time.Time }
type imageCircuits struct {
	mu    sync.Mutex
	state map[imagePoolKey]imageCircuit
}

var privateImageHealth = imageCircuits{state: make(map[imagePoolKey]imageCircuit)}

func WithOrderedImages(ctx context.Context, group *Group, model string) context.Context {
	if group == nil || !group.ModelRoutingEnabled || len(group.ModelRouting[model]) == 0 {
		return ctx
	}
	return context.WithValue(ctx, orderedImagesKey{}, group.ModelRouting[model])
}
func HasOrderedImages(ctx context.Context) bool { return ctx.Value(orderedImagesKey{}) != nil }

func (h *imageCircuits) allow(k imagePoolKey, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.state[k]
	if !ok {
		return true
	}
	if now.Before(st.until) || now.Before(st.probeUntil) {
		return false
	}
	st.probeUntil = now.Add(130 * time.Second)
	h.state[k] = st
	return true
}
func (h *imageCircuits) result(k imagePoolKey, now time.Time, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ok {
		// Late successes already in flight must not close a fresh cooldown.
		if !now.Before(h.state[k].until) {
			delete(h.state, k)
		}
		return
	}
	h.state[k] = imageCircuit{until: now.Add(3 * time.Minute)}
}
func ReportOrderedImage(ctx context.Context, id int64, model string, result *OpenAIForwardResult, err error) {
	if !HasOrderedImages(ctx) {
		return
	}
	k := imagePoolKey{id, model}
	if result != nil && result.ImageCount > 0 {
		privateImageHealth.result(k, time.Now(), true)
		return
	}
	var fail *UpstreamFailoverError
	if errors.As(err, &fail) {
		fail.RetryableOnSameAccount = false
		if fail.StatusCode == 429 || fail.StatusCode >= 500 || fail.StatusCode == 402 || fail.StatusCode == 401 {
			privateImageHealth.result(k, time.Now(), false)
		}
	}
}

type imagePick func(map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error)

func (h *imageCircuits) selectOrdered(ids []int64, accounts []Account, model string, excluded map[int64]struct{}, pick imagePick) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	var decision OpenAIAccountScheduleDecision
	for _, id := range ids {
		if _, skip := excluded[id]; skip {
			continue
		}
		skip := make(map[int64]struct{}, len(accounts)+len(excluded))
		for other := range excluded {
			skip[other] = struct{}{}
		}
		found := false
		for i := range accounts {
			if accounts[i].ID == id {
				found = true
			} else {
				skip[accounts[i].ID] = struct{}{}
			}
		}
		if !found || !h.allow(imagePoolKey{id, model}, time.Now()) {
			continue
		}
		selected, d, e := pick(skip)
		decision = d
		if e != nil && !errors.Is(e, ErrNoAvailableAccounts) {
			return nil, d, e
		}
		if selected == nil || selected.Account == nil {
			continue
		}
		if selected.Account.ID == id && e == nil && (selected.Acquired || selected.WaitPlan == nil) {
			return selected, d, nil
		}
		if selected.ReleaseFunc != nil {
			selected.ReleaseFunc()
		}
	}
	return nil, decision, ErrNoAvailableAccounts
}

// Bound only the wait for response headers. Keep the existing long body
// download deadline, and never replay a flushed or partially delivered result.
func imageHeaderBudget(r *http.Request, budget time.Duration) (*http.Request, func() bool, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	timer := time.AfterFunc(budget, cancel)
	return r.WithContext(ctx), timer.Stop, cancel
}
