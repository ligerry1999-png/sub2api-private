package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Elapsed cooldown permits independent verification only, never customer traffic.
const (
	imageSampleWindow  = 5 * time.Minute
	imageColdAfter     = 90 * time.Second
	imageFirstCooldown = 3 * time.Minute
	imageMaxCooldown   = 24 * time.Minute
)

type imageCircuit struct {
	imageGate
	lastGood    time.Time
	goodAccount int64
	events      map[string]imageOutcome
	pending     int
}
type imageCircuits struct {
	mu     sync.Mutex
	state  map[imagePoolKey]imageCircuit
	routes map[string][]imageDispatch
	dir    string
}

type imagePermit struct {
	owner   *imageCircuits
	key     imagePoolKey
	epoch   uint64
	account int64
	edit    bool
	lease   string
	scope   imageHealthScope
	wait    time.Duration
	once    sync.Once
}

func (h *imageCircuits) reserve(k imagePoolKey, now time.Time, spread bool) (*imagePermit, bool) {
	permit, overflow, _ := h.admit(k, k.account, false, now, spread, false)
	return permit, overflow
}

func (h *imageCircuits) admit(k imagePoolKey, account int64, edit bool, now time.Time, spread, repair bool) (permit *imagePermit, overflow, quarantined bool) {
	if g, ok := h.accountFault(account); !ok || g.AccountFault {
		return nil, false, true
	}
	k = k.line(account, edit)
	ok := h.change(k, func(st *imageCircuit) {
		st.reopenIfProven(now)
		if !st.Until.IsZero() || now.Before(st.AvoidUntil) {
			quarantined = true
			return
		}
		if repair && !st.repairReady(account, now) {
			return
		}
		var lease string
		if st.Ramp > 0 {
			// This is an upper bound. The native account limit still applies.
			for i := range st.Leases {
				if !now.Before(st.Leases[i].Until) {
					lease = uuid.NewString()
					st.Leases[i] = imageRampLease{lease, now.Add(35 * time.Minute)}
					break
				}
			}
			if lease == "" {
				return
			}
		} else if spread && st.pending > 0 && (st.lastGood.IsZero() || now.Sub(st.lastGood) >= imageColdAfter) {
			overflow = true
			return
		}
		// A restart must not let an old permit reopen a later quarantine.
		if h.dir != "" && st.Epoch == 0 {
			st.Epoch = 1
		}
		st.pending++
		permit = &imagePermit{owner: h, key: k, epoch: st.Epoch, account: account, edit: edit, lease: lease}
	})
	if !ok {
		return nil, false, false
	}
	return permit, overflow, quarantined
}

// Only the internal, authenticated queue binds a page to its original task.
// Never treat a missing task, a gateway request ID or a poll as a new task.
type imageHealthKey struct{}
type imageHealthScope struct{ task, page string }
type imageOutcome struct {
	Task   string
	At     int64
	Failed bool
}

func WithImageHealthScope(ctx context.Context, task, page string) context.Context {
	if task == "" || page == "" {
		return ctx
	}
	return context.WithValue(ctx, imageHealthKey{}, imageHealthScope{
		sha256Hex([]byte(task))[:32], sha256Hex([]byte(page))[:32],
	})
}

// Count an independent page once, even after a worker restart. A later
// delivery corrects its failure, but a duplicate failure cannot undo success.
func (st *imageCircuit) observe(scope imageHealthScope, now time.Time, failed bool) bool {
	if scope.task == "" || scope.page == "" {
		return false
	}
	if st.events == nil {
		st.events = make(map[string]imageOutcome)
	}
	cutoff := now.Add(-imageSampleWindow).UnixMilli()
	for page, v := range st.events {
		if v.At <= cutoff {
			delete(st.events, page)
		}
	}
	if old, ok := st.events[scope.page]; ok && (failed || !old.Failed || old.Task != scope.task) {
		return false
	}
	st.events[scope.page] = imageOutcome{scope.task, now.UnixMilli(), failed}
	st.Revision++
	if !failed || len(st.events) < 3 {
		return false
	}
	failures, otherTask := 0, false
	for _, v := range st.events {
		if v.Failed {
			failures++
			otherTask = otherTask || v.Task != scope.task
		}
	}
	return otherTask && failures*5 >= len(st.events)*4
}

func (st *imageCircuit) trip(now time.Time, account int64, edit bool) {
	st.imageGate = imageGate{Version: 1, Epoch: st.Epoch + 1, FailedAccount: account, Edit: edit,
		Cooldown: imageFirstCooldown, Until: now.Add(imageFirstCooldown)}
	st.goodAccount = 0
	st.lastGood = time.Time{}
	slog.Warn("image_route_quarantined", "account_id", account, "edit", edit, "epoch", st.Epoch, "probe_after", st.Until)
}

func (st *imageCircuit) reopenIfProven(now time.Time) {
	if st.Technical && st.InflightSuccess && !now.Before(st.Until) {
		st.reopen(now)
	}
}
func (st *imageCircuit) reopen(now time.Time) {
	st.imageGate = imageGate{Version: 1, Epoch: st.Epoch + 1, Edit: st.Edit, FailedAccount: st.FailedAccount,
		Ramp: 1, Cooldown: imageFirstCooldown, LastProbe: st.LastProbe}
	st.lastGood = now
	st.events = nil
}

type imageHealthEvent uint8

const (
	imageNeutral imageHealthEvent = iota
	imageHealthy
	imageTransient
	imageLimited
	imageUnavailable
	imageAccountFault
)

func (p *imagePermit) finish(now time.Time, outcome imageHealthEvent) {
	if p == nil {
		return
	}
	p.once.Do(func() {
		if outcome == imageAccountFault {
			// Close admissions before returning the failed request's lease.
			recorded := p.owner.change(accountGateKey(p.account), func(st *imageCircuit) {
				if st.AccountFault {
					return
				}
				st.trip(now, p.account, p.edit)
				st.AccountFault, st.FaultLine = true, p.key.fileID()
				slog.Warn("image_account_disabled", "account_id", p.account, "reason", "credential_or_balance")
			})
			if !recorded {
				outcome = imageUnavailable
			}
		}
		p.owner.change(p.key, func(st *imageCircuit) {
			if st.pending > 0 {
				st.pending--
			}
			if p.epoch != st.Epoch {
				// A delivery already in flight when this exact route paused
				// can replace a paid probe. It cannot override account faults.
				if outcome == imageHealthy && st.Technical && st.Epoch == p.epoch+1 &&
					st.FailedAccount == p.account && st.Edit == p.edit && !now.Before(st.Until.Add(-st.Cooldown)) {
					st.InflightSuccess = true
					st.observe(p.scope, now, false)
					st.reopenIfProven(now)
				}
				return
			}
			if p.lease != "" && st.Ramp > 0 {
				found := false
				for i, l := range st.Leases {
					if l.ID == p.lease {
						st.Leases[i] = imageRampLease{}
						found = true
					}
				}
				if !found {
					return
				}
			}
			switch outcome {
			case imageHealthy:
				st.lastGood = now
				st.goodAccount = p.account
				st.observe(p.scope, now, false)
				if st.Ramp > 0 {
					st.Ramp++
					if st.Ramp > 2 {
						st.Ramp, st.Cooldown, st.Leases = 0, 0, [2]imageRampLease{}
					}
				}
			case imageTransient:
				if st.Ramp > 0 {
					st.Ramp = 1
				}
				if st.observe(p.scope, now, true) {
					st.trip(now, p.account, p.edit)
					st.Technical = true
				}
			case imageLimited:
				if until := now.Add(p.wait); until.After(st.AvoidUntil) {
					st.AvoidUntil = until
				}
			case imageUnavailable:
				st.trip(now, p.account, p.edit)
			}
		})
	})
}

// A cancelled request, a moderation refusal or a slot veto does not prove
// either health or failure. Release the concurrency lease nonetheless.
func (s *AccountSelectionResult) ReleaseImagePermit() {
	s.imagePermit.finish(time.Now(), imageNeutral)
}

func (s *AccountSelectionResult) ReportOrderedImage(result *OpenAIForwardResult, err error) {
	if s.imagePermit == nil {
		return
	}
	event := imageNeutral
	var fail *UpstreamFailoverError
	var held *imageHTTPHold
	switch {
	case result != nil && result.ImageCount > 0:
		event = imageHealthy
	case errors.As(err, &held):
		event = imageHTTPHealth(held.status)
		s.imagePermit.wait = held.wait
	case errors.As(err, &fail):
		fail.RetryableOnSameAccount = false
		event = imageHTTPHealth(fail.StatusCode)
		s.imagePermit.wait = fail.UpstreamRetryAfter
		if delay, ok := parseUpstreamRetryAfterDelay(fail.ResponseHeaders, fail.ResponseBody); ok {
			s.imagePermit.wait = delay
		}
		_, accountFault := classifyImageRejection(fail)
		switch {
		case accountFault:
			event = imageAccountFault
		case fail.Source == "private_image_capacity" || fail.Source == "private_image_task_rejected" || fail.RequestScopedTransient:
			event = imageNeutral
		}
	}
	if event == imageLimited && s.imagePermit.wait <= 0 {
		s.imagePermit.wait = 30 * time.Second
	}
	s.imagePermit.finish(time.Now(), event)
}

// A lost receipt remains a payment hold. Only verified supplier faults count.
func imageHTTPHealth(status int) imageHealthEvent {
	switch {
	case status == 429:
		return imageLimited
	case status == 408 || (status >= 500 && status < 600):
		return imageTransient
	default:
		return imageNeutral
	}
}
