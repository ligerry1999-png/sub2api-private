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

// A recovery is never a probe. Reserve under the same mutex as normal traffic.
func (h *imageCircuits) reserveRepair(k imagePoolKey, now time.Time) *imagePermit {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.state[k]
	if !st.until.IsZero() || st.probing || st.lastGood.IsZero() || now.Sub(st.lastGood) > 30*time.Minute {
		return nil
	}
	st.pending++
	h.state[k] = st
	return &imagePermit{owner: h, key: k, epoch: st.epoch}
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
