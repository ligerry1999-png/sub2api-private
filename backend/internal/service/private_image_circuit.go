package service

import (
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Elapsed cooldown permits independent verification only, never customer traffic.
const (
	imageColdAfter     = 90 * time.Second
	imageFirstCooldown = 3 * time.Minute
	imageMaxCooldown   = 24 * time.Minute
)

type imageCircuit struct {
	imageGate
	lastGood    time.Time
	goodAccount int64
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
	once    sync.Once
}

func (h *imageCircuits) reserve(k imagePoolKey, now time.Time, spread bool) (*imagePermit, bool) {
	permit, overflow, _ := h.admit(k, k.account, false, now, spread, false)
	return permit, overflow
}

func (h *imageCircuits) admit(k imagePoolKey, account int64, edit bool, now time.Time, spread, repair bool) (permit *imagePermit, overflow, quarantined bool) {
	ok := h.change(k, func(st *imageCircuit) {
		if !st.Until.IsZero() {
			quarantined = true
			return
		}
		if repair && !st.repairReady(account, now) {
			return
		}
		var lease string
		if st.Ramp > 0 {
			// Recovery is already verified. Limit new traffic across workers
			// until two deliveries, then two at a time through five successes.
			slots := 1
			if st.Ramp >= 3 {
				slots = 2
			}
			for i := range slots {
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
		st.pending++
		permit = &imagePermit{owner: h, key: k, epoch: st.Epoch, account: account, edit: edit, lease: lease}
	})
	if !ok {
		return nil, false, false
	}
	return permit, overflow, quarantined
}

func (st *imageCircuit) trip(now time.Time, account int64, edit bool) {
	st.Epoch++
	st.FailedAccount = account
	st.Edit = edit
	st.Ramp = 0
	st.Leases = [2]imageRampLease{}
	if st.Cooldown == 0 {
		st.Cooldown = imageFirstCooldown
	} else {
		st.Cooldown = min(st.Cooldown*2, imageMaxCooldown)
	}
	st.Until = now.Add(st.Cooldown)
	st.lastGood = time.Time{}
	slog.Warn("image_route_quarantined", "account_id", account, "edit", edit, "epoch", st.Epoch, "probe_after", st.Until)
}

type imageHealthEvent uint8

const (
	imageNeutral imageHealthEvent = iota
	imageHealthy
	imageUnavailable
)

func (p *imagePermit) finish(now time.Time, outcome imageHealthEvent) {
	if p == nil {
		return
	}
	p.once.Do(func() {
		p.owner.change(p.key, func(st *imageCircuit) {
			if st.pending > 0 {
				st.pending--
			}
			if p.epoch != st.Epoch {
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
				if st.Ramp > 0 {
					st.Ramp++
					if st.Ramp > 5 {
						st.imageGate = imageGate{Version: 1, Epoch: st.Epoch}
					}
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
	switch {
	case result != nil && result.ImageCount > 0:
		event = imageHealthy
	case errors.Is(err, errImageOriginUncertain):
		event = imageUnavailable
	case errors.As(err, &fail):
		fail.RetryableOnSameAccount = false
		if fail.StatusCode == 429 || fail.StatusCode >= 500 || fail.StatusCode == 402 || fail.StatusCode == 401 {
			event = imageUnavailable
		}
	}
	s.imagePermit.finish(time.Now(), event)
}
