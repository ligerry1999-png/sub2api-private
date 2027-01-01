package service

import (
	"context"
	"net/url"
	"strings"
	"time"
)

// The fourth and final provider is the independent factory fallback.
const MaxImageSuppliers = 3

// Private history is read from the store, never supplied as a list by a client.
type ImageVisit struct {
	Account int64  `json:"account"`
	Host    string `json:"host,omitempty"`
}
type imageHistoryKey struct{}
type imageHistory struct {
	visits []ImageVisit
	repair int64
	budget int64
}

func WithImageHistory(ctx context.Context, visits []ImageVisit, repair int64) context.Context {
	return WithBudgetedImageHistory(ctx, visits, repair, 0)
}

// One repair ticket may move between eligible accounts only after an
// unambiguous rejection. Legacy routes remain restricted to the named account.
func WithBudgetedImageHistory(ctx context.Context, visits []ImageVisit, repair, cost int64) context.Context {
	return context.WithValue(ctx, imageHistoryKey{}, imageHistory{visits: visits, repair: repair, budget: cost})
}
func (history imageHistory) permits(v imageSupplier) bool {
	if history.repair == 0 {
		return true
	}
	if v.ReserveOnly {
		return false
	}
	if history.budget == 0 {
		return history.repair == v.ID
	}
	// The legacy named account has an explicit price approval. An
	// indicative unit price alone cannot authorize a new account.
	if v.MaxMicros == 0 {
		return history.repair == v.ID && v.UnitMicros <= history.budget
	}
	return v.MaxMicros <= history.budget
}
func imageHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}
func (history imageHistory) allows(a *Account) bool {
	if history.repair == 0 && len(history.visits) == 0 {
		return true
	}
	host := imageHost(a.GetOpenAIBaseURL())
	if history.repair != 0 && ((history.repair != a.ID && history.budget == 0) || a.Type != AccountTypeAPIKey || host == "") {
		return false
	}
	for _, visit := range history.visits {
		if visit.Account == a.ID || (visit.Host != "" && visit.Host == host) || (history.repair != 0 && visit.Host == "") {
			return false
		}
	}
	return true
}

// A single submission may also have several account aliases for the same host.
// Keep unscoped, non-factory clients on the existing scheduling policy.
func withFailedImageHosts(ctx context.Context, accounts []Account, excluded map[int64]struct{}) imageHistory {
	history, scoped := ctx.Value(imageHistoryKey{}).(imageHistory)
	if (!scoped && requestPlan(ctx) == nil) || len(excluded) == 0 {
		return history
	}
	history.visits = append([]ImageVisit(nil), history.visits...)
	for i := range accounts {
		a := &accounts[i]
		if _, used := excluded[a.ID]; used {
			history.visits = append(history.visits, ImageVisit{a.ID, imageHost(a.GetOpenAIBaseURL())})
		}
	}
	return history
}

func (st imageCircuit) repairReady(account int64, now time.Time) bool {
	return !now.Before(st.AvoidUntil) && st.Until.IsZero() && st.Ramp == 0 && st.goodAccount == account && !st.lastGood.IsZero() &&
		!now.Before(st.lastGood) && now.Sub(st.lastGood) <= 30*time.Minute
}

// ImageRepairReady is an advisory preflight only. It neither takes a slot nor
// changes health. Recheck under the same gate at actual dispatch.
func (s *OpenAIGatewayService) ImageRepairReady(group, account int64, model string) bool {
	return s.imageRepairAccount(group, account, model, false) != nil
}

func (s *OpenAIGatewayService) imageRepairAccount(group, account int64, model string, edit bool) *Account {
	if s == nil || group <= 0 || account <= 0 || model == "" || s.accountRepo == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var a *Account
	var err error
	if s.schedulerSnapshot != nil {
		a, err = s.schedulerSnapshot.GetAccount(ctx, account)
	} else {
		a, err = s.accountRepo.GetByID(ctx, account)
	}
	if err != nil || a == nil || a.ID != account || !a.IsOpenAIApiKey() || !a.IsSchedulable() || !a.matchesSchedulingGroup(&group) || !a.IsModelSupported(model) {
		return nil
	}
	host := imageHost(a.GetOpenAIBaseURL())
	if host == "" {
		return nil
	}
	if g, ok := s.imageHealth().accountFault(account); !ok || g.AccountFault {
		return nil
	}
	var ready bool
	ok := s.imageHealth().change(imageRouteKey(group, account, host, model).line(account, edit), func(st *imageCircuit) {
		ready = st.repairReady(account, time.Now())
	})
	if !ok || !ready {
		return nil
	}
	return a
}
