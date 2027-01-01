package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

type ImageVerification struct {
	ID        int64  `json:"id"`
	Operation string `json:"operation"`
	Epoch     uint64 `json:"epoch"`
}
type imageVerificationBudget struct {
	Enabled    bool  `json:"enabled"`
	CallsLeft  int   `json:"callsLeft"`
	MicrosLeft int64 `json:"microsLeft"`
}
type ImageRouteUpdate struct {
	Verify  *ImageVerification `json:"verify,omitempty"`
	Version string             `json:"version"`
	ImageRouteSettings
}

// Require the exact writable shape; mixed-case aliases and duplicate keys
// must not be interpreted differently by the UI and the gateway.
func DecodeImageRouteUpdate(raw []byte) (*ImageRouteUpdate, error) {
	var u ImageRouteUpdate
	if decodeImageSettings(string(raw), &u) != nil || len(u.Version) != 64 {
		return nil, ErrImageRouteInvalid
	}
	root := gjson.ParseBytes(raw)
	if check := u.Verify; check != nil {
		op := root.Get("verify")
		if !root.IsObject() || hasDuplicateJSONObjectKeys(root) || len(root.Map()) != 2 || root.Get("version").Type != gjson.String || !op.IsObject() || hasDuplicateJSONObjectKeys(op) || len(op.Map()) != 3 ||
			op.Get("id").Type != gjson.Number || op.Get("epoch").Type != gjson.Number || op.Get("operation").Type != gjson.String ||
			check.ID <= 0 || check.Epoch == 0 || (check.Operation != "edit" && check.Operation != "generation") {
			return nil, ErrImageRouteInvalid
		}
		return &u, nil
	}
	if len(u.Order) < 1 || len(u.Order) > 32 {
		return nil, ErrImageRouteInvalid
	}
	a := root.Get("adaptive")
	if !root.IsObject() || hasDuplicateJSONObjectKeys(root) || len(root.Map()) != 3 || root.Get("version").Type != gjson.String || (a.Type != gjson.True && a.Type != gjson.False) || !root.Get("order").IsArray() {
		return nil, ErrImageRouteInvalid
	}
	for _, v := range root.Get("order").Array() {
		if !v.IsObject() || hasDuplicateJSONObjectKeys(v) || len(v.Map()) != 2 || v.Get("id").Type != gjson.Number || v.Get("mode").Type != gjson.String {
			return nil, ErrImageRouteInvalid
		}
	}
	return &u, nil
}

type imageLineStatus struct {
	Epoch     uint64 `json:"epoch,omitempty"`
	CanVerify bool   `json:"canVerify"`
	Requested bool   `json:"requested"`
	Operation string `json:"operation"`
	Health    string `json:"health"`
	After     int64  `json:"after,omitempty"`
	Samples   int    `json:"samples"`
	Failures  int    `json:"failures"`
	Reason    string `json:"reason,omitempty"`
}

type imageRouteRow struct {
	Lines    []imageLineStatus `json:"lines,omitempty"`
	Priority int               `json:"priority"`
	ImageRouteChoice
	Label       string   `json:"label"`
	Statement   string   `json:"statement,omitempty"`
	ReserveOnly bool     `json:"reserveOnly"`
	CanReserve  bool     `json:"canReserve"`
	Operations  []string `json:"operations"`
	Tiers       []string `json:"tiers"`
	UnitMicros  int64    `json:"unitMicros"`
	MaxMicros   int64    `json:"maxMicros"`
	Limit       int      `json:"limit"`
	Used        *int     `json:"used"`
	Health      string   `json:"health"`
	Probe       bool     `json:"probe"`
	After       int64    `json:"after,omitempty"`
	imageSample
}

type ImageRouteView struct {
	Verification    imageVerificationBudget `json:"verification"`
	NativeScheduler bool                    `json:"nativeScheduler"`
	Model           string                  `json:"model"`
	Version         string                  `json:"version"`
	Adaptive        bool                    `json:"adaptive"`
	Rows            []imageRouteRow         `json:"rows"`
	Recent          []imageDispatch         `json:"recent"`
	DailyCalls      int                     `json:"dailyCalls"`
	DailyMicros     int64                   `json:"dailyMicros"`
	UsedCalls       int                     `json:"usedCalls"`
	UsedMicros      int64                   `json:"usedMicros"`
	LedgerOK        bool                    `json:"ledgerOk"`
	BusyWaitMS      int                     `json:"busyWaitMs"`
	UserLimit       int                     `json:"userLimit"`
	UserUsed        *int                    `json:"userUsed"`
}

func (v imageSupplier) matches(a *Account, model string) bool {
	return a != nil && a.ID == v.ID && strings.HasPrefix(a.GetOpenAIBaseURL(), "https://") && imageHost(a.GetOpenAIBaseURL()) == v.Host &&
		a.IsOpenAIApiKey() && a.IsModelSupported(model) && a.GetMappedModel(model) == model
}

// Show only sizes admitted both by the operator and the actual account.
func (v imageSupplier) effectiveTiers(a *Account) []string {
	if len(v.Tiers) == 0 {
		return a.OpenAIImageSizeTiers()
	}
	var tiers []string
	for _, tier := range v.Tiers {
		if a.SupportsOpenAIImageSizeTier(tier) {
			tiers = append(tiers, tier)
		}
	}
	return tiers
}

func (p *imageRoutePlan) validate(order []ImageRouteChoice, accounts map[int64]*Account) bool {
	if len(order) != len(p.suppliers) {
		return false
	}
	seen := map[int64]bool{}
	normal := false
	for _, row := range order {
		v, ok := p.suppliers[row.ID]
		if !ok || seen[row.ID] {
			return false
		}
		seen[row.ID] = true
		if row.Mode == "off" {
			continue
		}
		a := accounts[row.ID]
		if a == nil || !a.IsActive() {
			return false
		}
		switch row.Mode {
		case "normal":
			if v.ReserveOnly {
				return false
			}
			normal = true
		case "reserve":
			if !p.canReserve(v) {
				return false
			}
		default:
			return false
		}
	}
	return normal
}

// Bind optimistic writes to registry, key, group, exact model, account
// membership and the previous revision, never to live load measurements.
func (p *imageRoutePlan) version(accounts map[int64]*Account) string {
	active := map[int64]bool{}
	for id, a := range accounts {
		active[id] = a.IsActive()
	}
	raw, _ := json.Marshal([]any{p.file, p.registry, p.base, p.imageRouteRecord, active})
	return sha256Hex(raw)
}

// The control endpoint never updates the group's shared routing table or
// sends requests to suppliers. Only a save takes the per-scope writer lock.
func (s *OpenAIGatewayService) ManageImageRoutes(ctx context.Context, key *APIKey, model string, update *ImageRouteUpdate) (*ImageRouteView, error) {
	if key == nil || key.Group == nil || !key.Group.IsActive() || key.Group.Platform != PlatformOpenAI || !GroupAllowsImageGeneration(key.Group) || !key.Group.ModelAllowlist.Allows(model) || !factoryImageModel.MatchString(model) {
		return nil, ErrImageRouteAbsent
	}
	p, err := s.imagePlan(key, model)
	if err != nil {
		return nil, err
	}
	if s.accountRepo == nil || s.IsModelRestricted(ctx, key.Group.ID, model) || s.ResolveChannelMapping(ctx, key.Group.ID, model).MappedModel != model {
		return nil, ErrImageRouteAbsent
	}
	if update != nil {
		lock, e := imageLock(p.dir, p.file, true)
		if e != nil {
			return nil, e
		}
		defer releaseImageLock(lock)
		p, err = s.imagePlan(key, model)
		if err != nil {
			return nil, err
		}
	}
	ids := make([]int64, 0, len(p.suppliers))
	for id := range p.suppliers {
		ids = append(ids, id)
	}
	found, err := s.accountRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	accounts := map[int64]*Account{}
	for _, a := range found {
		if a == nil || !a.matchesSchedulingGroup(key.GroupID) || strings.TrimSpace(a.GetOpenAIApiKey()) == "" {
			continue
		}
		v := p.suppliers[a.ID]
		if v.matches(a, model) && (len(v.Tiers) == 0 || len(v.effectiveTiers(a)) > 0) {
			accounts[a.ID] = a
		}
	}
	if update != nil {
		if update.Version != p.version(accounts) {
			return nil, ErrImageRouteConflict
		}
		if check := update.Verify; check != nil {
			now := time.Now()
			policy, left := verificationBudget(p.dir, now)
			t, ok := policy.target(key.Group.ID, check.ID, p.model)
			edit := check.Operation == "edit"
			if !ok || !left.permits(t) || !s.probeAuthorized(t, key.Group, accounts[check.ID], edit) ||
				!slices.Contains(p.Order, ImageRouteChoice{check.ID, "normal"}) {
				return nil, ErrImageRouteInvalid
			}
			if !s.imageHealth().requestCheck(t, edit, check.Epoch, now) {
				return nil, ErrImageRouteConflict
			}
			return s.routeView(ctx, key, p, accounts), nil
		}
		if !p.validate(update.Order, accounts) {
			return nil, ErrImageRouteInvalid
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		p.imageRouteRecord = imageRouteRecord{p.Revision + 1, ImageRouteSettings{Order: update.Order}}
		if err = writeImageRecord(filepath.Join(p.dir, p.file+".json"), p.imageRouteRecord); err != nil {
			return nil, err
		}
	}
	return s.routeView(ctx, key, p, accounts), nil
}

func (s *OpenAIGatewayService) routeView(ctx context.Context, key *APIKey, p *imageRoutePlan, accounts map[int64]*Account) *ImageRouteView {
	h, now := s.imageHealth(), time.Now()
	recent := h.routeHistory(p.file, now)
	stats := recentSamples(recent)
	spent, ok := readImageSpend(filepath.Join(p.dir, reserveFile), now, reserveLimit, reserveMicros)
	view := &ImageRouteView{Model: p.model, Version: p.version(accounts), NativeScheduler: true, Rows: []imageRouteRow{}, Recent: recent[:min(8, len(recent))],
		DailyCalls: p.registry.DailyCalls, DailyMicros: p.registry.DailyMicros, BusyWaitMS: 30000, UsedCalls: spent.Calls, UsedMicros: spent.Micros, LedgerOK: ok}
	var load map[int64]int
	if key.User != nil {
		view.UserLimit = key.User.Concurrency
	}
	if c := s.concurrencyService; c != nil && c.cache != nil {
		ids := make([]int64, 0, len(accounts))
		for id := range accounts {
			ids = append(ids, id)
		}
		if current, err := c.GetAccountConcurrencyBatch(ctx, ids); err == nil {
			load = current
		}
		if key.UserID > 0 {
			if n, err := c.cache.GetUserConcurrency(ctx, key.UserID); err == nil {
				view.UserUsed = &n
			}
		}
	}
	policy, left := verificationBudget(p.dir, now)
	view.Verification = left
	for _, row := range p.Order {
		v, exists := p.suppliers[row.ID]
		if !exists {
			continue
		}
		item := imageRouteRow{ImageRouteChoice: row, Label: v.Label, Statement: v.Statement, ReserveOnly: v.ReserveOnly, CanReserve: p.canReserve(v), Operations: v.Operations,
			Tiers: v.Tiers, UnitMicros: v.UnitMicros, MaxMicros: v.MaxMicros, Health: "unavailable", imageSample: stats[row.ID]}
		if a := accounts[row.ID]; a != nil {
			item.Limit = a.Concurrency
			if n, known := load[row.ID]; known {
				item.Used = &n
			}
			item.Tiers = v.effectiveTiers(a)
			target, configured := policy.target(key.Group.ID, a.ID, p.model)
			item.Probe = configured && target.Host == v.Host && row.Mode == "normal" && target.Cost >= v.MaxMicros
			fault, readable := h.accountFault(a.ID)
			item.Priority = a.Priority
			item.Health = "ready"
			if !a.IsSchedulable() {
				item.Health = "unavailable"
			} else if item.Used != nil && item.Limit > 0 && *item.Used >= item.Limit {
				item.Health = "busy"
			}
			for _, op := range []string{"generation", "edit"} {
				if !slices.Contains(v.Operations, op) {
					continue
				}
				line := imageLineStatus{Operation: op, Health: item.Health}
				if !h.change(imageRouteKey(key.Group.ID, a.ID, v.Host, p.model).line(a.ID, op == "edit"), func(st *imageCircuit) {
					st.reopenIfProven(now)
					for _, e := range st.events {
						if e.At > now.Add(-imageSampleWindow).UnixMilli() {
							line.Samples++
							if e.Failed {
								line.Failures++
							}
						}
					}
					switch {
					case !st.Until.IsZero():
						line.Health, line.After, line.Reason = "isolated", st.Until.UnixMilli(), "verification"
						if st.Technical {
							line.Reason = "technical"
						}
					case now.Before(st.AvoidUntil):
						line.Health, line.After, line.Reason = "busy", st.AvoidUntil.UnixMilli(), "rate_limit"
					case st.Ramp > 0:
						line.Health = "ramp"
					}
				}) {
					line.Health = "unknown"
				}
				if !readable {
					line.Health = "unknown"
				} else if fault.AccountFault {
					line.Health, line.After, line.Reason = "isolated", fault.Until.UnixMilli(), "account"
				}
				if line.Health == "isolated" && item.Probe {
					gate, ok := h.gate(target, op == "edit", now)
					if ok && gate.Edit == (op == "edit") && gate.FailedAccount == a.ID && !gate.Until.IsZero() &&
						(!gate.AccountFault || gate.FaultLine == target.key().line(a.ID, gate.Edit).fileID()) {
						line.Requested = gate.Requested
						line.Epoch = gate.Epoch
						line.CanVerify = !gate.Requested && !now.Before(gate.Until) && left.permits(target) &&
							s.probeAuthorized(target, key.Group, a, gate.Edit)
					}
				}
				item.Lines = append(item.Lines, line)
			}
			// Legacy clients get a conservative summary; operation-specific
			// clients can still see that the other line is healthy.
			for _, line := range item.Lines {
				if line.Health != "ready" && item.Health != "isolated" {
					item.Health, item.After = line.Health, line.After
				}
			}

		}
		view.Rows = append(view.Rows, item)
	}
	return view
}

func verificationBudget(dir string, now time.Time) (imageProbePolicy, imageVerificationBudget) {
	p, _ := imageProbeConfig(os.Getenv("PRIVATE_IMAGE_PROBES"))
	return p, p.remaining(dir, now)
}

func (p imageProbePolicy) remaining(dir string, now time.Time) imageVerificationBudget {
	if !p.Enabled {
		return imageVerificationBudget{}
	}
	used, ok := readImageSpend(filepath.Join(dir, "probe-budget.json"), now, 4, 1000000)
	if !ok {
		return imageVerificationBudget{}
	}
	left := min(p.Budget, 100000) - used.Micros
	if left < 0 {
		left = 0
	}
	return imageVerificationBudget{true, max(0, min(p.Limit, 4)-used.Calls), left}
}
func (b imageVerificationBudget) permits(t imageProbeTarget) bool {
	return b.Enabled && b.CallsLeft > 0 && t.Cost > 0 && t.Cost <= min(b.MicrosLeft, 25000)
}
func (p imageProbePolicy) target(group, id int64, model string) (imageProbeTarget, bool) {
	for _, t := range p.Targets {
		if t.Account == id && t.Group == group && t.Model == model && t.Cost <= 25000 {
			return t, true
		}
	}
	return imageProbeTarget{}, false
}
