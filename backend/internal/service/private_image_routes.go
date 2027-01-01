package service

// Narrow, opt-in routing for one factory key, group and exact model. The
// gateway's own group membership, per-account limits and leases remain binding.
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type imageRouteBinding struct {
	Key    int64    `json:"key"`
	Group  int64    `json:"group"`
	Models []string `json:"models"`
}

type imageSupplier struct {
	ID          int64    `json:"id"`
	Label       string   `json:"label"`
	Statement   string   `json:"statement,omitempty"`
	Host        string   `json:"host"`
	UnitMicros  int64    `json:"unitMicros"`          // indicative, never a debit
	MaxMicros   int64    `json:"maxMicros,omitempty"` // operator-approved upper bound
	ReserveOnly bool     `json:"reserveOnly,omitempty"`
	Models      []string `json:"models,omitempty"`
	Operations  []string `json:"operations"`
	Tiers       []string `json:"tiers,omitempty"`
}

type imageRouteRegistry struct {
	Bindings    []imageRouteBinding `json:"bindings"`
	Suppliers   []imageSupplier     `json:"suppliers"`
	DailyCalls  int                 `json:"dailyCalls"`
	DailyMicros int64               `json:"dailyMicros"`
	BusyWaitMS  int                 `json:"busyWaitMs"`
}

var supplierLabel = regexp.MustCompile(`^[\p{L}\p{N}_ .()（）·-]{1,80}$`)
var statementID = regexp.MustCompile(`^[a-z0-9_-]{1,40}$`)
var factoryImageModel = regexp.MustCompile(`^gpt-image-2([.][56]-(flare|sunburst))?$`)
var ErrImageRouteInvalid = errors.New("invalid image route policy")
var ErrImageRouteConflict = errors.New("image route changed")
var ErrImageRouteAbsent = errors.New("no factory image route")
var ErrImageRouteExhausted = fmt.Errorf("eligible image suppliers exhausted: %w", ErrNoAvailableAccounts)

func decodeImageSettings(raw string, v any) error {
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > 64<<10 || d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return ErrImageRouteInvalid
	}
	return nil
}

func imageRegistry(raw string) (imageRouteRegistry, error) {
	var reg imageRouteRegistry
	if raw == "" {
		return reg, ErrImageRouteAbsent
	}
	if decodeImageSettings(raw, &reg) != nil || len(reg.Bindings) == 0 || len(reg.Bindings) > 32 || len(reg.Suppliers) == 0 || len(reg.Suppliers) > 32 ||
		reg.BusyWaitMS < 0 || reg.BusyWaitMS > 30000 || reg.DailyCalls < 0 || reg.DailyCalls > reserveLimit || reg.DailyMicros < 0 || reg.DailyMicros > reserveMicros {
		return imageRouteRegistry{}, ErrImageRouteInvalid
	}
	keys := map[int64]bool{}
	for _, b := range reg.Bindings {
		if b.Key <= 0 || keys[b.Key] || b.Group <= 0 || len(b.Models) == 0 {
			return imageRouteRegistry{}, ErrImageRouteInvalid
		}
		keys[b.Key] = true
		for _, m := range b.Models {
			if !factoryImageModel.MatchString(m) {
				return imageRouteRegistry{}, ErrImageRouteInvalid
			}
		}
	}
	ids, hosts := map[int64]bool{}, map[string]bool{}
	for _, v := range reg.Suppliers {
		if v.ID <= 0 || ids[v.ID] || hosts[v.Host] || v.Host == "" || imageHost("https://"+v.Host) != v.Host || strings.TrimSpace(v.Label) == "" || !supplierLabel.MatchString(v.Label) || (v.Statement != "" && !statementID.MatchString(v.Statement)) ||
			v.UnitMicros < 0 || v.UnitMicros > 5000000 || v.MaxMicros < 0 || v.MaxMicros > 5000000 || (v.MaxMicros > 0 && v.UnitMicros > v.MaxMicros) || len(v.Operations) == 0 {
			return imageRouteRegistry{}, ErrImageRouteInvalid
		}
		for _, m := range v.Models {
			if !factoryImageModel.MatchString(m) {
				return imageRouteRegistry{}, ErrImageRouteInvalid
			}
		}
		for _, op := range v.Operations {
			if op != "generation" && op != "edit" && op != "gif" {
				return imageRouteRegistry{}, ErrImageRouteInvalid
			}
		}
		for _, size := range v.Tiers {
			if size != "1K" && size != "2K" && size != "4K" {
				return imageRouteRegistry{}, ErrImageRouteInvalid
			}
		}
		ids[v.ID] = true
		hosts[v.Host] = true
	}
	return reg, nil
}

// Only the priority and usage mode can be delegated. No host, price, budget,
// model alias, group or credentials are accepted from the browser.
type ImageRouteChoice struct {
	ID   int64  `json:"id"`
	Mode string `json:"mode"`
}
type ImageRouteSettings struct {
	Adaptive bool               `json:"adaptive"`
	Order    []ImageRouteChoice `json:"order"`
}
type imageRouteRecord struct {
	Revision int64 `json:"revision"`
	ImageRouteSettings
}
type imageRoutePlan struct {
	imageRouteRecord
	registry         imageRouteRegistry
	suppliers        map[int64]imageSupplier
	file             string
	base             []int64
	model            string
	dir              string
	primary, reserve []int64
	busy             bool
	waited           bool
	noRescue         bool
	trace            imageDispatch
	lastStatus       int
}
type imagePlanKey struct{}

func requestPlan(ctx context.Context) *imageRoutePlan {
	p, _ := ctx.Value(imagePlanKey{}).(*imageRoutePlan)
	return p
}

func (s *OpenAIGatewayService) imagePlan(key *APIKey, model string) (*imageRoutePlan, error) {
	if key == nil || key.GroupID == nil || key.Group == nil || key.Group.ID != *key.GroupID || !factoryImageModel.MatchString(model) {
		return nil, ErrImageRouteAbsent
	}
	raw := os.Getenv("PRIVATE_IMAGE_ROUTING")
	if raw == "" {
		return nil, ErrImageRouteAbsent
	}
	reg, err := imageRegistry(raw)
	file := fmt.Sprintf("routes-%d-%d-%s", key.ID, key.Group.ID, model)
	bound := func(b imageRouteBinding) bool {
		return b.Key == key.ID && b.Group == key.Group.ID && slices.Contains(b.Models, model)
	}
	if err != nil {
		// A malformed registry must not silently re-enable a disabled
		// supplier. Isolate the known scope, leave unrelated keys alone.
		var scope struct{ Bindings []imageRouteBinding }
		_ = json.Unmarshal([]byte(raw), &scope)
		dir := s.imageHealth().dir
		if _, e := os.Stat(filepath.Join(dir, file+".json")); !os.IsNotExist(e) || slices.ContainsFunc(scope.Bindings, bound) {
			return &imageRoutePlan{file: file, model: model, dir: dir}, ErrImageRouteInvalid
		}
		return nil, err
	}
	if !slices.ContainsFunc(reg.Bindings, bound) {
		return nil, ErrImageRouteAbsent
	}
	p := &imageRoutePlan{registry: reg, file: file, model: model, dir: s.imageHealth().dir, base: key.Group.ModelRouting[model], suppliers: map[int64]imageSupplier{}}
	if !key.Group.ModelRoutingEnabled || len(p.base) == 0 || !key.Group.IsActive() || key.Group.Platform != PlatformOpenAI || !key.Group.ModelAllowlist.Allows(model) {
		return p, ErrImageRouteInvalid
	}
	for _, v := range reg.Suppliers {
		if len(v.Models) == 0 || slices.Contains(v.Models, model) {
			p.suppliers[v.ID] = v
		}
	}
	data, err := os.ReadFile(filepath.Join(p.dir, p.file+".json"))
	if err == nil {
		if decodeImageSettings(string(data), &p.imageRouteRecord) != nil || p.Revision < 1 {
			return p, ErrImageRouteInvalid
		}
	} else if !os.IsNotExist(err) {
		return p, ErrImageRouteInvalid
	}
	// New accounts are off until explicitly enrolled. Never copy a changed
	// global order over a previously saved private choice.
	seen := map[int64]bool{}
	for i, row := range p.Order {
		if row.ID <= 0 || seen[row.ID] || (row.Mode != "off" && row.Mode != "normal" && row.Mode != "reserve") {
			return p, ErrImageRouteInvalid
		}
		if v, ok := p.suppliers[row.ID]; !ok || row.Mode == "normal" && v.ReserveOnly || row.Mode == "reserve" && !p.canReserve(v) {
			p.Order[i].Mode = "off"
		}
		seen[row.ID] = true
	}
	if p.Revision == 0 {
		for _, id := range p.base {
			if v, ok := p.suppliers[id]; ok && !seen[id] && !v.ReserveOnly {
				p.Order = append(p.Order, ImageRouteChoice{id, "normal"})
				seen[id] = true
			}
		}
	}
	for _, v := range reg.Suppliers {
		if _, ok := p.suppliers[v.ID]; !ok || seen[v.ID] {
			continue
		}
		mode := "off"
		if p.Revision == 0 && v.ReserveOnly && p.canReserve(v) {
			mode = "reserve"
		}
		p.Order = append(p.Order, ImageRouteChoice{v.ID, mode})
	}
	// An incomplete migration must never make an emergency supplier
	// the implicit default. Operators can repair the order via the UI.
	if !slices.ContainsFunc(p.Order, func(row ImageRouteChoice) bool { return row.Mode == "normal" }) {
		for i := range p.Order {
			p.Order[i].Mode = "off"
		}
	}
	return p, nil
}

func (p *imageRoutePlan) canReserve(v imageSupplier) bool {
	return v.MaxMicros > 0 && p.registry.DailyCalls > 0 && p.registry.DailyMicros >= v.MaxMicros
}
func isAnimatedImage(req *OpenAIImagesRequest) bool {
	return strings.EqualFold(strings.TrimSpace(req.OutputFormat), "gif") || req.FrameCount != nil || req.FrameDurationMS != nil
}
func (req *OpenAIImagesRequest) baseImageOperation() string {
	if req.IsEdits() || req.HasImageInputs() {
		return "edit"
	}
	return "generation"
}

// Record the class, never the inputs. A generations request can contain reference images.
func (req *OpenAIImagesRequest) ImageRouteOperation() string {
	if isAnimatedImage(req) {
		return "gif"
	}
	return req.baseImageOperation()
}

func (v imageSupplier) supports(operation, tier string) bool {
	return slices.Contains(v.Operations, operation) && (len(v.Tiers) == 0 || slices.Contains(v.Tiers, tier))
}

func (v imageSupplier) accepts(req *OpenAIImagesRequest) bool {
	return v.supports(req.baseImageOperation(), req.SizeTier) && (!isAnimatedImage(req) || slices.Contains(v.Operations, "gif"))
}

func (s *OpenAIGatewayService) ImageRouteContext(ctx context.Context, key *APIKey, model string, req *OpenAIImagesRequest, job string) context.Context {
	if key == nil || req == nil {
		return ctx
	}
	ctx = WithOrderedImages(ctx, key.Group, model)
	ctx = WithImageEditOperation(ctx, req.baseImageOperation() == "edit")
	if req.Stream {
		return ctx
	}
	p, err := s.imagePlan(key, model)
	if p == nil {
		return ctx
	}
	p.trace = imageDispatch{Operation: req.ImageRouteOperation(), Tier: req.SizeTier}
	if routeJobPattern.MatchString(job) {
		p.trace.Ref = job[len(job)-10:]
	}
	if err == nil {
		for _, row := range p.Order {
			v, ok := p.suppliers[row.ID]
			if row.Mode == "off" {
				p.note(row.ID, "off")
				continue
			}
			if !ok || !v.accepts(req) {
				p.note(row.ID, "unsupported")
				continue
			}
			switch row.Mode {
			case "normal":
				if !v.ReserveOnly {
					p.primary = append(p.primary, row.ID)
				}
			case "reserve":
				if req.N == 1 && p.canReserve(v) {
					p.reserve = append(p.reserve, row.ID)
				}
			}
		}
	}
	ctx = context.WithValue(ctx, imageRouteScope{}, key.Group.ID)
	ctx = context.WithValue(ctx, imagePlanKey{}, p)
	return context.WithValue(ctx, orderedImagesKey{}, slices.Concat(p.primary, p.reserve))
}

// Let the native scheduler rank the entire allowed pool by priority and
// availability. A rejected lease is released before selecting another account.
// No customer request reaches the supplier until the gate is acquired.
func (h *imageCircuits) selectNative(ctx context.Context, ids []int64, accounts []Account, model string, excluded map[int64]struct{}, pick imagePick) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	p := requestPlan(ctx)
	group, _ := ctx.Value(imageRouteScope{}).(int64)
	edit, _ := ctx.Value(imageEditContextKey{}).(bool)
	history := withFailedImageHosts(ctx, accounts, excluded)
	skip := make(map[int64]struct{}, len(accounts))
	for id := range excluded {
		skip[id] = struct{}{}
	}
	available := make(map[int64]bool, len(ids))
	for i := range accounts {
		a := &accounts[i]
		_, used := skip[a.ID]
		if !used && slices.Contains(ids, a.ID) && history.permits(p.suppliers[a.ID]) && history.allows(a) && p.admissible(a, group, model, false) {
			available[a.ID] = true
		} else {
			skip[a.ID] = struct{}{}
		}
	}
	var d OpenAIAccountScheduleDecision
	for len(available) > 0 {
		if ctx.Err() != nil {
			return nil, d, ctx.Err()
		}
		r, decision, err := pick(skip)
		d = decision
		if err != nil || r == nil || r.Account == nil || !available[r.Account.ID] {
			if r != nil && r.ReleaseFunc != nil {
				r.ReleaseFunc()
			}
			if err != nil {
				return nil, d, err
			}
			break
		}
		id := r.Account.ID
		delete(available, id)
		skip[id] = struct{}{}
		switch {
		case !history.allows(r.Account) || !p.admissible(r.Account, group, model, false):
			p.note(id, "unavailable")
		case !r.Acquired && r.WaitPlan != nil:
			p.busy = true
			p.note(id, "busy")
		default:
			k := imageRouteKey(group, id, imageHost(r.Account.GetOpenAIBaseURL()), model)
			permit, _, isolated := h.admit(k, id, edit, time.Now(), false, history.repair != 0)
			if permit != nil {
				permit.scope, _ = ctx.Value(imageHealthKey{}).(imageHealthScope)
				r.imagePermit = permit
				return r, d, nil
			}
			if isolated {
				p.note(id, "isolated")
			} else {
				p.busy = true
				p.note(id, "limited")
			}
		}
		if r.ReleaseFunc != nil {
			r.ReleaseFunc()
		}
	}
	return nil, d, ErrNoAvailableAccounts
}

// Exhaust the compatible normal pool before considering an enrolled reserve.
// A single shared wait never holds an account slot.
func (h *imageCircuits) selectRoute(ctx context.Context, ids []int64, accounts []Account, model string, excluded map[int64]struct{}, pick imagePick) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	p := requestPlan(ctx)
	journal, _ := ctx.Value(originJournalKey{}).(imageOriginJournal)
	if p == nil || journal.previous != nil {
		return h.selectOrdered(ctx, ids, accounts, model, excluded, pick)
	}
	history, _ := ctx.Value(imageHistoryKey{}).(imageHistory)
	var d OpenAIAccountScheduleDecision
	if len(withFailedImageHosts(ctx, accounts, excluded).visits) >= MaxImageSuppliers {
		return nil, d, ErrImageRouteExhausted
	}
	if ctx.Err() != nil {
		return nil, d, ctx.Err()
	}
	wait := time.Duration(p.registry.BusyWaitMS) * time.Millisecond
	if _, scoped := ctx.Value(imageHealthKey{}).(imageHealthScope); scoped {
		wait = 30 * time.Second
	}
	if p.waited {
		wait = 0
	}
	until := time.Now().Add(wait)
	for {
		p.busy = false
		selection, decision, err := h.selectNative(ctx, p.primary, accounts, model, excluded, pick)
		if err == nil || !errors.Is(err, ErrNoAvailableAccounts) {
			return selection, decision, err
		}
		if !p.busy || !time.Now().Before(until) {
			break
		}
		p.waited = true
		select {
		case <-ctx.Done():
			return nil, decision, ctx.Err()
		case <-time.After(min(time.Second, time.Until(until))):
		}
	}
	if !p.noRescue && history.repair == 0 && len(p.reserve) > 0 && ctx.Err() == nil {
		// A site whose upper bound exceeds the remainder does not block
		// another eligible, less expensive emergency supplier.
		for _, id := range p.reserve {
			selection, decision, err := h.selectNative(ctx, []int64{id}, accounts, model, excluded, pick)
			if errors.Is(err, ErrNoAvailableAccounts) {
				continue
			}
			if err != nil {
				return nil, decision, err
			}
			if p.bookReserve(ctx, id) {
				p.note(id, "reserve")
				return selection, decision, nil
			}
			p.note(id, "budget")
			selection.ReleaseImagePermit()
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
		}
	}
	if ctx.Err() != nil {
		return nil, d, ctx.Err()
	}
	return nil, d, ErrImageRouteExhausted
}

const (
	reserveFile   = "reserve-budget.json"
	reserveLimit  = 1000
	reserveMicros = 50_000_000
)

func (p *imageRoutePlan) bookReserve(ctx context.Context, id int64) bool {
	lock, err := imageLock(p.dir, "reserve-budget", true)
	if err != nil {
		return false
	}
	defer releaseImageLock(lock)
	return ctx.Err() == nil && reserveImageSpend(filepath.Join(p.dir, reserveFile), time.Now(), p.suppliers[id].MaxMicros, p.registry.DailyCalls, p.registry.DailyMicros, reserveLimit, reserveMicros)
}

func PreventImageReserve(ctx context.Context) {
	if p := requestPlan(ctx); p != nil {
		p.noRescue = true
	}
}

// Paid delayed repairs have their own per-page permissions and ledger.
// The quote and actual dispatch share the same price, history and health filters.
func (s *OpenAIGatewayService) ImageRepairTarget(ctx context.Context, key *APIKey, group, id int64, model, op, tier string) (managed, ready bool) {
	history, hasHistory := ctx.Value(imageHistoryKey{}).(imageHistory)
	if !hasHistory {
		history.repair = id
	}
	if history.repair != id || len(history.visits) >= MaxImageSuppliers {
		return true, false
	}
	legacy := func() (bool, bool) {
		a := s.imageRepairAccount(group, id, model, op == "edit")
		return false, a != nil && history.allows(a)
	}
	if os.Getenv("PRIVATE_IMAGE_ROUTING") == "" {
		return legacy()
	}
	if s == nil || key == nil || key.GroupID == nil || *key.GroupID != group {
		return true, false
	}
	p, err := s.imagePlan(key, model)
	if errors.Is(err, ErrImageRouteAbsent) {
		return legacy()
	}
	if err != nil || (op != "generation" && op != "edit") || !slices.Contains(openAIImageSizeTierOrder, tier) ||
		!GroupAllowsImageGeneration(key.Group) || s.IsModelRestricted(ctx, group, model) || s.ResolveChannelMapping(ctx, group, model).MappedModel != model {
		return true, false
	}
	p.trace.Tier = tier
	for _, row := range p.Order {
		v, ok := p.suppliers[row.ID]
		if !ok || row.Mode != "normal" || !v.supports(op, tier) || !history.permits(v) {
			continue
		}
		a := s.imageRepairAccount(group, row.ID, model, op == "edit")
		if a != nil && history.allows(a) && p.admissible(a, group, model, false) {
			return true, true
		}
	}
	return true, false
}

func (p *imageRoutePlan) admissible(a *Account, group int64, model string, resume bool) bool {
	if !a.matchesSchedulingGroup(&group) || strings.TrimSpace(a.GetOpenAIApiKey()) == "" || p.model != model {
		return false
	}
	// A resume can only poll its original, credential-bound GET.
	return resume || (p.suppliers[a.ID].matches(a, model) && a.IsSchedulable() && a.SupportsOpenAIImageSizeTier(p.trace.Tier))
}

// Never reuse a model's prices or permissions for a channel alias.
func CheckImageRouteModel(ctx context.Context, mapped string) context.Context {
	if p := requestPlan(ctx); p != nil && mapped != "" && mapped != p.model {
		p.primary, p.reserve = nil, nil
		return context.WithValue(ctx, orderedImagesKey{}, []int64(nil))
	}
	return ctx
}
