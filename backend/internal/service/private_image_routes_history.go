package service

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"time"
)

// Short-lived delivery diagnostics, never used for billing. Each worker keeps
// only the last 100 dispatches per authorized model. No customer inputs,
// upstream messages, credentials, URLs or complete job identifiers.
type imageStep struct {
	ID     int64  `json:"id"`
	Reason string `json:"reason"`
	MS     int64  `json:"ms,omitempty"`
	Status int    `json:"status,omitempty"`
}
type imageDispatch struct {
	At        int64       `json:"at"`
	Ref       string      `json:"ref,omitempty"`
	Operation string      `json:"operation"`
	Tier      string      `json:"tier"`
	Steps     []imageStep `json:"steps"`
}
type imageSample struct {
	Calls   int   `json:"calls"`
	Success int   `json:"success"`
	MeanMS  int64 `json:"meanMs"`
}

var routeJobPattern = regexp.MustCompile(`^imgjob_[a-f0-9]{32}$`)

func (p *imageRoutePlan) note(id int64, reason string) {
	if p != nil && len(p.trace.Steps) < 128 {
		p.trace.Steps = append(p.trace.Steps, imageStep{ID: id, Reason: reason})
	}
}

func RecordImageAttempt(ctx context.Context, id int64, result *OpenAIForwardResult, err error, ms int64) {
	p := requestPlan(ctx)
	if p == nil {
		return
	}
	journal, _ := ctx.Value(originJournalKey{}).(imageOriginJournal)
	if journal.previous != nil {
		p.note(id, "resume")
		return
	}
	reason := "failed"
	var fail *UpstreamFailoverError
	var rejection *OpenAIImagesUpstreamError
	switch {
	case result != nil && result.ImageCount > 0:
		reason = "success"
	case errors.Is(err, errImageOriginUncertain):
		reason = "unknown"
	case errors.As(err, &rejection) && !IsOpenAIImagesRetryableUpstreamError(rejection):
		reason = "refused"
	case errors.As(err, &fail):
		if ConfirmedImageRejection(fail) {
			reason = "declined"
		} else {
			reason = "unknown"
		}
	}
	if ms <= 0 {
		ms = 1
	}
	if len(p.trace.Steps) < 128 {
		p.trace.Steps = append(p.trace.Steps, imageStep{ID: id, Reason: reason, MS: ms, Status: p.lastStatus})
	}
	p.lastStatus = 0
}

func (s *OpenAIGatewayService) FinishImageRoute(ctx context.Context) {
	p := requestPlan(ctx)
	if p == nil || len(p.trace.Steps) == 0 {
		return
	}
	// A public job ID header is not proof of an internal queue job.
	if journal, _ := ctx.Value(originJournalKey{}).(imageOriginJournal); journal.save == nil {
		p.trace.Ref = ""
	}
	h := s.imageHealth()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.routes == nil {
		h.routes = map[string][]imageDispatch{}
	}
	p.trace.At = time.Now().UnixMilli()
	existing := h.routes[p.file]
	h.routes[p.file] = append([]imageDispatch{p.trace}, existing[:min(len(existing), 99)]...)
}

func (h *imageCircuits) routeHistory(file string, now time.Time) []imageDispatch {
	h.mu.Lock()
	defer h.mu.Unlock()
	log := h.routes[file]
	n := 0
	for n < len(log) && log[n].At >= now.Add(-30*time.Minute).UnixMilli() {
		n++
	}
	if n == 0 {
		return []imageDispatch{}
	}
	return slices.Clone(log[:n])
}

func recentSamples(log []imageDispatch, op, tier string) map[int64]imageSample {
	stats := map[int64]imageSample{}
	for _, r := range log {
		if op != "" && (r.Operation != op || r.Tier != tier) {
			continue
		}
		for _, e := range r.Steps {
			if e.MS == 0 || (op != "" && e.Reason == "refused") {
				continue
			}
			v := stats[e.ID]
			v.Calls++
			if e.Reason == "success" {
				v.Success++
				v.MeanMS += e.MS
			}
			stats[e.ID] = v
		}
	}
	for id, v := range stats {
		if v.Success > 0 {
			v.MeanMS /= int64(v.Success)
			stats[id] = v
		}
	}
	return stats
}

// Opt-in only. Never change tiers, never promote an unmeasured station on a
// price guess. First demote unhealthy routes; only compare cost among peers.
func (p *imageRoutePlan) prioritize(h *imageCircuits) {
	if !p.Adaptive || len(p.primary) < 2 {
		return
	}
	stats := recentSamples(h.routeHistory(p.file, time.Now()), p.trace.Operation, p.trace.Tier)
	rank := func(id int64) int {
		v := stats[id]
		if v.Calls < 5 {
			return 0
		}
		if 5*v.Success < 4*v.Calls {
			return 2
		}
		if v.MeanMS >= 90000 {
			return 1
		}
		return 0
	}
	initial := slices.Clone(p.primary)
	slices.SortStableFunc(p.primary, func(a, b int64) int { return rank(a) - rank(b) })
	// Preserve the operator's priority if reliability is uneven. Only adjacent
	// successful routes with similar latency can exchange places for cost.
	for i := 1; i < len(p.primary); i++ {
		for j := i; j > 0; j-- {
			a, b := p.primary[j-1], p.primary[j]
			x, y := stats[a], stats[b]
			ca, cb := p.suppliers[a].UnitMicros, p.suppliers[b].UnitMicros
			if rank(a) != 0 || rank(b) != 0 || x.Calls < 5 || y.Calls < 5 || x.Success != x.Calls || y.Success != y.Calls || ca <= 0 || cb <= 0 || cb >= ca || y.MeanMS*4 > x.MeanMS*5 {
				break
			}
			p.primary[j-1], p.primary[j] = b, a
		}
	}
	if initial[0] != p.primary[0] {
		if rank(initial[0]) == 0 {
			p.note(p.primary[0], "lower_cost")
		} else {
			p.note(initial[0], "degraded")
		}
	}
}
