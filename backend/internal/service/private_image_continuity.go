package service

import (
	"context"
	"net/url"
	"strings"
	"time"
)

// Private history is read from the store, never supplied as a list by a client.
type ImageVisit struct {
	Account int64  `json:"account"`
	Host    string `json:"host,omitempty"`
}
type imageHistoryKey struct{}
type imageHistory struct {
	visits []ImageVisit
	repair int64
}

func WithImageHistory(ctx context.Context, visits []ImageVisit, repair int64) context.Context {
	return context.WithValue(ctx, imageHistoryKey{}, imageHistory{visits, repair})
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
	if history.repair != 0 && (history.repair != a.ID || a.Type != AccountTypeAPIKey || host == "") {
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
	if !scoped || len(excluded) == 0 {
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
	return st.Until.IsZero() && st.Ramp == 0 && st.goodAccount == account && !st.lastGood.IsZero() &&
		!now.Before(st.lastGood) && now.Sub(st.lastGood) <= 30*time.Minute
}

// ImageRepairReady is an advisory preflight only. It neither takes a slot nor
// changes health. Recheck under the same gate at actual dispatch.
func (s *OpenAIGatewayService) ImageRepairReady(group, account int64, model string) bool {
	return s.imageRepairAccount(group, account, model) != nil
}

func (s *OpenAIGatewayService) imageRepairAccount(group, account int64, model string) *Account {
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
	var ready bool
	ok := s.imageHealth().change(imageRouteKey(group, account, host, model), func(st *imageCircuit) {
		ready = st.repairReady(account, time.Now())
	})
	if !ok || !ready {
		return nil
	}
	return a
}
