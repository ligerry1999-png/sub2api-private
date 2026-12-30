package service

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// Only ordered image gateways use this directory. Keep it on the same private,
// durable volume as image_jobs. A damaged record excludes its route, not its peers.
func (s *OpenAIGatewayService) imageHealth() *imageCircuits {
	s.imageHealthOnce.Do(func() {
		s.orderedHealth = &imageCircuits{state: make(map[imagePoolKey]imageCircuit), dir: filepath.Join(s.imageDeliveryDataDir(), "private_image_circuits")}
		// An operator can import a known outage once when upgrading a legacy
		// in-memory gateway. A restarted healthy route never gets re-seeded.
		if p, ok := imageProbeConfig(os.Getenv("PRIVATE_IMAGE_PROBES")); ok {
			for _, t := range p.Targets {
				if t.InitialFailure == "" {
					continue
				}
				s.orderedHealth.change(t.key(), func(st *imageCircuit) {
					if st.Epoch == 0 {
						st.trip(time.Now(), t.Account, t.InitialFailure == "edit")
					}
				})
			}
		}
	})
	return s.orderedHealth
}

func imageLock(dir, name string, wait bool) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = lockImageFile(f, wait); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func releaseImageLock(lock *os.File) {
	if err := lock.Close(); err != nil {
		slog.Warn("image_lock_close_failed", "error", err)
	}
}

func writeImageRecord(path string, v any) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".image-state-*")
	if err != nil {
		return err
	}
	defer func() {
		if e := os.Remove(f.Name()); e != nil && !errors.Is(e, os.ErrNotExist) {
			slog.Warn("image_state_cleanup_failed", "error", e)
		}
	}()
	err = json.NewEncoder(f).Encode(v)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncImageDir(dir)
}

func (k imagePoolKey) fileID() string {
	return sha256Hex([]byte(strconv.FormatInt(k.account, 10) + "\x00" + k.model))
}

// Only the gate, not normal traffic, needs a durable transition. A monotonic
// generation survives successful recovery and fences stale completions.
type imageGate struct {
	Version       int
	Epoch         uint64
	Until         time.Time
	Cooldown      time.Duration
	FailedAccount int64
	Edit          bool
	Ramp          int
	Leases        [2]imageRampLease
}
type imageRampLease struct {
	ID    string
	Until time.Time
}

func (g imageGate) valid() bool {
	if g.Version != 1 || g.Epoch == 0 || g.Cooldown < 0 || g.Cooldown > imageMaxCooldown || g.Ramp < 0 || g.Ramp > 5 {
		return false
	}
	if !g.Until.IsZero() {
		return g.Ramp == 0 && g.Cooldown > 0 && g.FailedAccount > 0
	}
	return (g.Ramp == 0 && g.Cooldown == 0) || (g.Ramp > 0 && g.Cooldown > 0)
}

func (h *imageCircuits) change(k imagePoolKey, fn func(*imageCircuit)) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.update(k, fn); err != nil {
		slog.Error("image_circuit_record_unavailable", "route", k.fileID()[:12], "error", err)
		return false
	}
	return true
}

func (h *imageCircuits) update(k imagePoolKey, fn func(*imageCircuit)) error {
	st := h.state[k]
	path := ""
	if h.dir != "" {
		id := k.fileID()
		lock, err := imageLock(h.dir, id, true)
		if err != nil {
			return err
		}
		defer releaseImageLock(lock)
		path = filepath.Join(h.dir, id+".json")
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			var g imageGate
			if json.Unmarshal(data, &g) != nil || !g.valid() || g.Epoch < st.Epoch {
				return errors.New("invalid or stale image gate")
			}
			if g.Epoch != st.Epoch {
				st.lastGood = time.Time{}
			}
			st.imageGate = g
		case !os.IsNotExist(err):
			return err
		case st.Epoch > 0:
			return errors.New("missing image gate")
		}
	}
	prev := st.imageGate
	fn(&st)
	if prev != st.imageGate && path != "" {
		st.Version = 1
		if !st.valid() {
			return errors.New("invalid image gate transition")
		}
		if err := writeImageRecord(path, st.imageGate); err != nil {
			// Never fall back to ordinary traffic after failing to persist a trip.
			if !st.Until.IsZero() {
				h.state[k] = st
			}
			return err
		}
	}
	if st.pending == 0 && st.lastGood.IsZero() && st.Epoch == 0 {
		delete(h.state, k)
	} else {
		h.state[k] = st
	}
	return nil
}
