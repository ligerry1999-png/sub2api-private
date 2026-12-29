package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// Only explicit model routes on image groups opt in. Reuse the standard
// scheduler for auth, model support, rate limits, size rules and slot leases.
type orderedImagesKey struct{}
type imagePoolKey struct {
	account int64
	model   string
}

func WithOrderedImages(ctx context.Context, group *Group, model string) context.Context {
	if group == nil || !group.ModelRoutingEnabled || len(group.ModelRouting[model]) == 0 {
		return ctx
	}
	// Snapshot and de-duplicate the configured chain without changing the
	// cached group. An invalid nonempty list must not unlock unrelated accounts.
	ids := make([]int64, 0, len(group.ModelRouting[model]))
	seen := make(map[int64]bool)
	for _, id := range group.ModelRouting[model] {
		if id > 0 && !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	return context.WithValue(ctx, orderedImagesKey{}, ids)
}
func HasOrderedImages(ctx context.Context) bool { return ctx.Value(orderedImagesKey{}) != nil }

// OrderedImageSwitchLimit counts transitions, never the first attempt.
// Keep the gateway-wide cap as the upper bound even for a very long list.
func OrderedImageSwitchLimit(ctx context.Context, limit int) int {
	if ids, ok := ctx.Value(orderedImagesKey{}).([]int64); ok {
		return max(0, min(limit, len(ids)-1))
	}
	return limit
}

// Some relays wrap a policy refusal in a 5xx or 200. Inspect error fields,
// not user prompts. A refusal must never be retried down the account chain.
func orderedImageRefusal(body []byte) *OpenAIImagesUpstreamError {
	if !gjson.GetBytes(body, "error").Exists() && !gjson.GetBytes(body, "code").Exists() {
		return nil
	}
	code := strings.ToLower(extractUpstreamErrorCode(body))
	if code == "" {
		code = strings.ToLower(gjson.GetBytes(body, "code").String())
	}
	kind := strings.ToLower(gjson.GetBytes(body, "error.type").String())
	text := strings.ToLower(extractUpstreamErrorMessage(body))
	signal := strings.NewReplacer("_", " ", "-", " ").Replace(code + " " + kind + " " + text)
	refused := false
	for _, marker := range []string{"content policy", "content filter", "safety violation", "safety policy", "policy violation", "moderation blocked", "moderation rejected", "安全策略", "内容审核未通过", "违反内容政策"} {
		if strings.Contains(signal, marker) {
			refused = true
			break
		}
	}
	if !refused {
		return nil
	}
	return &OpenAIImagesUpstreamError{StatusCode: http.StatusBadRequest, ErrorType: "image_generation_user_error", Code: "content_policy_violation", Message: "Image request rejected by upstream safety policy"}
}

type imagePick func(map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error)

func (h *imageCircuits) selectOrdered(ctx context.Context, ids []int64, accounts []Account, model string, excluded map[int64]struct{}, pick imagePick) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	var decision OpenAIAccountScheduleDecision
	// Busy, cooling and otherwise unavailable entries before the last
	// failed pick stay behind us, even if they become ready mid-request.
	start := 0
	for i, id := range ids {
		if _, used := excluded[id]; used {
			start = i + 1
		}
	}
	journal, _ := ctx.Value(originJournalKey{}).(imageOriginJournal)
	// A previously accepted order is a GET pinned to its original account.
	// It must not be rerouted or consume the one new-order trial.
	resume := journal.previous != nil
	history := withFailedImageHosts(ctx, accounts, excluded)
	candidates := append([]int64(nil), ids[start:]...)
	primaryCount := len(candidates)
	for index := 0; index < len(candidates); index++ {
		id := candidates[index]
		if resume && journal.previous.AccountID != id {
			continue
		}
		skip := make(map[int64]struct{}, len(accounts)+len(excluded))
		for other := range excluded {
			skip[other] = struct{}{}
		}
		found := false
		for i := range accounts {
			if accounts[i].ID == id {
				found = resume || history.allows(&accounts[i])
			} else {
				skip[accounts[i].ID] = struct{}{}
			}
		}
		if !found {
			continue
		}
		var permit *imagePermit
		if !resume {
			var overflow bool
			if history.repair != 0 {
				permit = h.reserveRepair(imagePoolKey{id, model}, time.Now())
			} else {
				permit, overflow = h.reserve(imagePoolKey{id, model}, time.Now(), index+1 < primaryCount)
			}
			if overflow {
				candidates = append(candidates, id)
			}
			if permit == nil {
				continue
			}
		}
		selected, d, e := pick(skip)
		decision = d
		if e == nil && selected != nil && selected.Account != nil && selected.Account.ID == id && (selected.Acquired || selected.WaitPlan == nil) {
			selected.imagePermit = permit
			return selected, d, nil
		}
		permit.finish(time.Now(), imageNeutral)
		if selected != nil && selected.ReleaseFunc != nil {
			selected.ReleaseFunc()
		}
		if e != nil && !errors.Is(e, ErrNoAvailableAccounts) {
			return nil, d, e
		}
	}
	return nil, decision, ErrNoAvailableAccounts
}

// Stop the header clock when headers arrive. The separate delivery clock
// allows late observation without cancelling the underlying HTTP request.
func imageHeaderBudget(r *http.Request, budget time.Duration) (*http.Request, func() bool, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	timer := time.AfterFunc(budget, cancel)
	return r.WithContext(ctx), timer.Stop, cancel
}
