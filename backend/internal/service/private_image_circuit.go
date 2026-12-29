package service

import (
	"errors"
	"sync"
	"time"
)

// Only explicit, ordered image routes use this process-local guard. The
// account scheduler remains the owner of capacity and all real slot leases.
const (
	imageColdAfter     = 90 * time.Second
	imageFirstCooldown = 3 * time.Minute
	imageMaxCooldown   = 24 * time.Minute
)

type imageCircuit struct {
	until, lastGood time.Time
	cooldown        time.Duration
	epoch           uint64
	pending         int
	probing         bool
}
type imageCircuits struct {
	mu    sync.Mutex
	state map[imagePoolKey]imageCircuit
}

var privateImageHealth = imageCircuits{state: make(map[imagePoolKey]imageCircuit)}

type imagePermit struct {
	owner *imageCircuits
	key   imagePoolKey
	epoch uint64
	once  sync.Once
}

// Limit a cold primary to one outstanding request while alternatives exist.
// Overflow may use the ordinary scheduler if none of the alternatives can
// serve it. This never bypasses an open or half-open circuit.
func (h *imageCircuits) reserve(k imagePoolKey, now time.Time, spread bool) (permit *imagePermit, overflow bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.state[k]
	if now.Before(st.until) || st.probing {
		return nil, false
	}
	if !st.until.IsZero() {
		st.probing = true
	} else if spread && st.pending > 0 && (st.lastGood.IsZero() || now.Sub(st.lastGood) >= imageColdAfter) {
		return nil, true
	}
	st.pending++
	h.state[k] = st
	return &imagePermit{owner: h, key: k, epoch: st.epoch}, false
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
		h := p.owner
		h.mu.Lock()
		defer h.mu.Unlock()
		st := h.state[p.key]
		st.pending--
		if p.epoch == st.epoch {
			st.probing = false
			switch outcome {
			case imageHealthy:
				st.lastGood = now
				st.until = time.Time{}
				st.cooldown = 0
			case imageUnavailable:
				st.epoch++ // Responses from earlier in-flight requests cannot end or extend this outage.
				if st.cooldown == 0 {
					st.cooldown = imageFirstCooldown
				} else if st.cooldown < imageMaxCooldown {
					st.cooldown *= 2
				}
				st.until = now.Add(st.cooldown)
			}
		}
		if st.pending == 0 && st.until.IsZero() && st.lastGood.IsZero() {
			delete(h.state, p.key)
		} else {
			h.state[p.key] = st
		}
	})
}

// A cancelled request, a moderation refusal or a slot veto does not prove
// either health or failure. In particular it must not strand a trial slot.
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
