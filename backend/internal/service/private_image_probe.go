package service

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type imageProbeTarget struct {
	Group          int64  `json:"group_id"`
	Account        int64  `json:"account_id"`
	Host           string `json:"host"`
	Model          string `json:"model"`
	Cost           int64  `json:"unit_max_cny_micros"`
	InitialFailure string `json:"initial_failure,omitempty"`
}
type imageProbePolicy struct {
	Enabled bool               `json:"enabled"`
	Limit   int                `json:"daily_limit"`
	Budget  int64              `json:"daily_max_cny_micros"`
	Targets []imageProbeTarget `json:"targets"`
}

func imageProbeConfig(raw string) (imageProbePolicy, bool) {
	var p imageProbePolicy
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&p) != nil || d.Decode(new(any)) != io.EOF || !p.Enabled || p.Limit < 1 || p.Limit > 4 || p.Budget <= 0 || p.Budget > 1_000_000 || len(p.Targets) == 0 || len(p.Targets) > 16 {
		return imageProbePolicy{}, false
	}
	claimed := make(map[imagePoolKey]bool)
	for _, t := range p.Targets {
		if t.InitialFailure != "" {
			if (t.InitialFailure != "edit" && t.InitialFailure != "generation") || claimed[t.key()] {
				return imageProbePolicy{}, false
			}
			claimed[t.key()] = true
		}
		if t.Account <= 0 || t.Group <= 0 || t.Host == "" || imageHost("https://"+t.Host) != t.Host || !factoryImageModel.MatchString(t.Model) || t.Cost <= 0 || t.Cost > min(p.Budget, 500_000) {
			return imageProbePolicy{}, false
		}
	}
	return p, true
}

// Serialized by the global probe lock. Record the full configured upper bound
// before POST. Crashes and indeterminate outcomes never return a reservation.
func (p imageProbePolicy) charge(dir string, t imageProbeTarget, now time.Time) bool {
	if !p.Enabled || !slices.Contains(p.Targets, t) {
		return false
	}
	return reserveImageSpend(filepath.Join(dir, "probe-budget.json"), now, t.Cost, p.Limit, p.Budget, 4, 1_000_000)
}

func (t imageProbeTarget) key() imagePoolKey {
	return imageRouteKey(t.Group, t.Account, t.Host, t.Model)
}
func (h *imageCircuits) due(t imageProbeTarget, now time.Time) (imageGate, bool) {
	var g imageGate
	ok := h.change(t.key(), func(st *imageCircuit) { g = st.imageGate })
	return g, ok && g.FailedAccount == t.Account && !g.Until.IsZero() && !now.Before(g.Until)
}

// The sole recovery signal is an independently verified, pinned probe. There is
// no HTTP header, admin flag, user response or old result that can unlock a gate.
func (h *imageCircuits) verify(t imageProbeTarget, prior imageGate, p imageProbePolicy, now time.Time, send func() bool) bool {
	lock, err := imageLock(h.dir, "probe", false)
	if err != nil {
		return false
	}
	defer releaseImageLock(lock)
	g, ready := h.due(t, now)
	if !ready || g != prior || !p.charge(h.dir, t, now) {
		return false
	}
	var ticket uint64
	if !h.change(t.key(), func(st *imageCircuit) {
		if st.imageGate != g {
			return
		}
		st.Epoch++
		ticket = st.Epoch
		st.Until = now.Add(35 * time.Minute) // permit expires even on a process crash
	}) || ticket == 0 {
		return false
	}
	success := send()
	done := time.Now()
	restored := false
	ok := h.change(t.key(), func(st *imageCircuit) {
		if st.Epoch != ticket || !done.Before(st.Until) {
			return
		}
		if !success {
			st.trip(done, t.Account, g.Edit)
			return
		}
		st.Epoch++
		st.Until = time.Time{}
		st.Ramp = 1
		st.lastGood = done
		restored = true
	})
	slog.Info("image_probe_finished", "account_id", t.Account, "group_id", t.Group, "edit", g.Edit, "reserved_cny_micros", t.Cost, "verified", ok && restored)
	return ok && restored
}

func (s *OpenAIGatewayService) RunImageProbes(ctx context.Context) {
	raw := os.Getenv("PRIVATE_IMAGE_PROBES")
	if strings.TrimSpace(raw) == "" {
		return
	}
	policy, ok := imageProbeConfig(raw)
	if !ok {
		slog.Warn("image_probes_disabled_invalid_configuration")
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, t := range policy.Targets {
				if ctx.Err() != nil {
					return
				}
				s.probeImageRoute(ctx, policy, t)
			}
		}
	}
}

func (s *OpenAIGatewayService) probeImageRoute(ctx context.Context, p imageProbePolicy, t imageProbeTarget) {
	defer func() {
		if recover() != nil {
			slog.Error("image_probe_panicked", "account_id", t.Account)
		}
	}()
	h := s.imageHealth()
	gate, due := h.due(t, time.Now())
	if !due || s.schedulerSnapshot == nil || s.accountRepo == nil || s.concurrencyService == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	group, err := s.schedulerSnapshot.GetGroupByID(ctx, t.Group)
	if err != nil {
		return
	}
	account, err := s.accountRepo.GetByID(ctx, t.Account)
	if err != nil || !s.probeAuthorized(t, group, account, gate.Edit) || s.IsModelRestricted(ctx, t.Group, t.Model) || s.ResolveChannelMapping(ctx, t.Group, t.Model).MappedModel != t.Model {
		return
	}
	slot, err := s.tryAcquireAccountSlot(ctx, t.Account, account.Concurrency)
	if err != nil || slot == nil || !slot.Acquired {
		return
	}
	defer slot.ReleaseFunc()
	if ctx.Err() != nil {
		return
	}
	h.verify(t, gate, p, time.Now(), func() bool {
		return ctx.Err() == nil && s.sendImageProbe(ctx, group, account, t.Model, gate.Edit)
	})
}

func (t imageProbeTarget) matches(g *Group, a *Account) bool {
	if g == nil || g.ID != t.Group || !g.IsActive() || !GroupAllowsImageGeneration(g) || !g.ModelRoutingEnabled || len(g.ModelRouting[t.Model]) == 0 {
		return false
	}
	return a != nil && a.ID == t.Account && a.IsOpenAIApiKey() && a.matchesSchedulingGroup(&t.Group) && a.IsSchedulable() && a.GetOpenAIApiKey() != "" &&
		a.IsModelSupported(t.Model) && a.GetMappedModel(t.Model) == t.Model && strings.HasPrefix(a.GetOpenAIBaseURL(), "https://") && imageHost(a.GetOpenAIBaseURL()) == t.Host
}

// A reserve may be absent from the shared priority list. Only an explicit
// probe target and an enabled key-specific enrollment together may test it.
func (s *OpenAIGatewayService) probeAuthorized(t imageProbeTarget, g *Group, a *Account, edit bool) bool {
	if !t.matches(g, a) || !g.ModelAllowlist.Allows(t.Model) || !a.SupportsOpenAIImageSizeTier("1K") {
		return false
	}
	reg, err := imageRegistry(os.Getenv("PRIVATE_IMAGE_ROUTING"))
	if err == ErrImageRouteInvalid {
		return false
	}
	scoped := false
	for _, b := range reg.Bindings {
		if b.Group != g.ID || !slices.Contains(b.Models, t.Model) {
			continue
		}
		scoped = true
		p, e := s.imagePlan(&APIKey{ID: b.Key, GroupID: &g.ID, Group: g}, t.Model)
		if e != nil {
			continue
		}
		v, ok := p.suppliers[a.ID]
		if !ok || v.Host != t.Host || t.Cost < v.MaxMicros {
			continue
		}
		req := &OpenAIImagesRequest{SizeTier: "1K"}
		if edit {
			req.Endpoint = openAIImagesEditsEndpoint
		}
		if v.accepts(req) && slices.ContainsFunc(p.Order, func(row ImageRouteChoice) bool {
			return row.ID == a.ID && ((row.Mode == "normal" && !v.ReserveOnly) || (row.Mode == "reserve" && p.canReserve(v)))
		}) {
			return true
		}
	}
	return !scoped && slices.Contains(g.ModelRouting[t.Model], t.Account)
}
