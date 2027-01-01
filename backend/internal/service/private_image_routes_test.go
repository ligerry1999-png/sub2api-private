//go:build unit

package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testImageRoutes = `{"bindings":[{"key":52,"group":22,"models":["gpt-image-2.6-flare"]}],
 "suppliers":[
 {"id":154,"label":"示例乙","host":"a.example","unitMicros":18000,"operations":["generation","edit","gif"]},
 {"id":177,"label":"示例丙","host":"b.example","unitMicros":9000,"operations":["generation","edit"]},
 {"id":173,"label":"备用站","host":"c.example","unitMicros":120000,"maxMicros":200000,"operations":["generation","edit"],"tiers":["1K","2K"],"reserveOnly":true}],
 "dailyCalls":10,"dailyMicros":2000000,"busyWaitMs":5}`

const flare = "gpt-image-2.6-flare"

func routeFixture(t *testing.T) (*OpenAIGatewayService, *APIKey, []Account) {
	t.Helper()
	t.Setenv("PRIVATE_IMAGE_ROUTING", testImageRoutes)
	g := &Group{ID: 22, Platform: PlatformOpenAI, Status: StatusActive, AllowImageGeneration: true, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{flare: {154, 177}}}
	accounts := []Account{}
	for i, id := range []int64{154, 177, 173} {
		accounts = append(accounts, Account{ID: id, GroupIDs: []int64{22}, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Concurrency: 10,
			Credentials: map[string]any{"api_key": "test-key", "base_url": fmt.Sprintf("https://%c.example/v1", 'a'+i), "model_mapping": map[string]any{flare: flare}}})
	}
	s := &OpenAIGatewayService{orderedHealth: testImagePool(t.TempDir())}
	s.imageHealthOnce.Do(func() {})
	return s, &APIKey{ID: 52, GroupID: &g.ID, Group: g}, accounts
}

func pickRouteTest(t *testing.T, s *OpenAIGatewayService, ctx context.Context, acc []Account, busy map[int64]bool, failed ...int64) (*AccountSelectionResult, error) {
	t.Helper()
	excluded := map[int64]struct{}{}
	for _, id := range failed {
		excluded[id] = struct{}{}
	}
	ids, _ := ctx.Value(orderedImagesKey{}).([]int64)
	model := flare
	if p := requestPlan(ctx); p != nil {
		model = p.model
	}
	res, _, err := s.imageHealth().selectRoute(ctx, ids, acc, model, excluded, func(skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		for i := range acc {
			id := acc[i].ID
			if _, no := skip[id]; no {
				continue
			}
			r := &AccountSelectionResult{Account: &acc[i], Acquired: !busy[id]}
			if busy[id] {
				r.WaitPlan = &AccountWaitPlan{}
			}
			return r, OpenAIAccountScheduleDecision{}, nil
		}
		return nil, OpenAIAccountScheduleDecision{}, ErrNoAvailableAccounts
	})
	return res, err
}

func TestFactoryReserveNeverReceivesColdOverflow(t *testing.T) {
	s, key, accounts := routeFixture(t)
	var inflight []*AccountSelectionResult
	counts := map[int64]int{}
	for i := 0; i < 6; i++ {
		ctx := s.ImageRouteContext(t.Context(), key, flare, &OpenAIImagesRequest{N: 1, SizeTier: "2K"}, "")
		got, err := pickRouteTest(t, s, ctx, accounts, nil)
		require.NoError(t, err)
		inflight = append(inflight, got)
		counts[got.Account.ID]++
	}
	require.Equal(t, map[int64]int{154: 6}, counts)
	for _, got := range inflight {
		got.ReportOrderedImage(&OpenAIForwardResult{ImageCount: 1}, nil)
	}
	gate, _, _ := s.imageHealth().admit(imageRouteKey(22, 154, "a.example", flare), 154, false, time.Now(), false, false)
	gate.finish(time.Now(), imageUnavailable)
	ctx := s.ImageRouteContext(t.Context(), key, flare, &OpenAIImagesRequest{N: 1, SizeTier: "2K"}, "")
	before := time.Now()
	got, err := pickRouteTest(t, s, ctx, accounts, map[int64]bool{177: true})
	require.NoError(t, err)
	require.Equal(t, int64(173), got.Account.ID)
	require.GreaterOrEqual(t, time.Since(before), 4*time.Millisecond)
	got.ReleaseImagePermit()
}
func TestFactoryReserveBudgetAndCompatibility(t *testing.T) {
	s, k, a := routeFixture(t)
	for _, req := range []OpenAIImagesRequest{
		{N: 1, SizeTier: "4K"}, {N: 1, SizeTier: "1K", OutputFormat: "gif"}, {N: 2, SizeTier: "1K"},
	} {
		ctx := s.ImageRouteContext(t.Context(), k, flare, &req, "")
		_, err := pickRouteTest(t, s, ctx, a, nil, 154, 177)
		require.ErrorIs(t, err, ErrImageRouteExhausted)
	}
	// The last admitted place is shared by concurrent callers, not per model.
	req := &OpenAIImagesRequest{N: 1, SizeTier: "1K", Endpoint: openAIImagesEditsEndpoint}
	ctx := s.ImageRouteContext(t.Context(), k, flare, req, "")
	PreventImageReserve(ctx)
	_, err := pickRouteTest(t, s, ctx, a, nil, 154, 177)
	require.ErrorIs(t, err, ErrImageRouteExhausted)
	count := 0
	results := make(chan bool, 20)
	for i := 0; i < 20; i++ {
		ctx := s.ImageRouteContext(t.Context(), k, flare, req, "")
		go func() {
			got, err := pickRouteTest(t, s, ctx, a, nil, 154, 177)
			if err == nil {
				got.ReleaseImagePermit()
			}
			results <- err == nil && got.Account.ID == 173
		}()
	}
	for i := 0; i < 20; i++ {
		if <-results {
			count++
		}
	}
	require.Equal(t, 10, count)
	// Primary still works when reserve budget is gone.
	ctx = s.ImageRouteContext(t.Context(), k, flare, req, "")
	got, err := pickRouteTest(t, s, ctx, a, nil)
	require.NoError(t, err)
	require.Equal(t, int64(154), got.Account.ID)
	got.ReleaseImagePermit()
}

func TestFactoryNativeChoiceIndependentOfDiagnostics(t *testing.T) {
	s, key, _ := routeFixture(t)
	sample := func(op string, id int64, ms int64) {
		req := &OpenAIImagesRequest{N: 1, SizeTier: "2K", Endpoint: op}
		ctx := s.ImageRouteContext(t.Context(), key, flare, req, "an-untrusted-value")
		RecordImageAttempt(ctx, id, &OpenAIForwardResult{ImageCount: 1}, nil, ms)
		s.FinishImageRoute(ctx)
	}
	for i := 0; i < 5; i++ {
		sample("", 154, 25000)
		sample("", 177, 26000)
		sample(openAIImagesEditsEndpoint, 177, 50000)
	}
	ctx := s.ImageRouteContext(t.Context(), key, flare, &OpenAIImagesRequest{N: 1, SizeTier: "2K"}, "")
	p := requestPlan(ctx)
	require.Equal(t, []int64{154, 177}, p.primary)
	require.Equal(t, []int64{173}, p.reserve)
	_, _, accounts := routeFixture(t)
	result, _, err := s.imageHealth().selectRoute(ctx, nil, accounts, flare, nil, func(skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		require.NotContains(t, skip, int64(154))
		require.NotContains(t, skip, int64(177))
		require.Contains(t, skip, int64(173))
		return &AccountSelectionResult{Account: &accounts[1], Acquired: true}, OpenAIAccountScheduleDecision{}, nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 177, result.Account.ID)
	result.ReleaseImagePermit()
	logs := s.imageHealth().routeHistory(p.file, time.Now())
	require.Len(t, logs, 15)
	require.Empty(t, logs[0].Ref)
	require.Empty(t, s.imageHealth().routeHistory(p.file, time.Now().Add(31*time.Minute)))
}

// The public example is also a contract: ordinary 2 and 2.6 intentionally
// have different coverage. Never fill the missing roles with an unlisted ID.
func TestFactoryExampleAndDispatchMatrix(t *testing.T) {
	raw, err := os.ReadFile("../../../deploy/tanzhongyu/image-routing.example.json")
	require.NoError(t, err)
	t.Setenv("PRIVATE_IMAGE_ROUTING", string(raw))
	reg, err := imageRegistry(string(raw))
	require.NoError(t, err)
	const model = "gpt-image-2.5-flare"
	root := t.TempDir()
	h := testImagePool(root)
	s := &OpenAIGatewayService{orderedHealth: h}
	s.imageHealthOnce.Do(func() {})
	base := []int64{10156, 10154, 10177}
	group := &Group{ID: 10022, Platform: PlatformOpenAI, Status: StatusActive, AllowImageGeneration: true, ModelRoutingEnabled: true,
		ModelRouting: map[string][]int64{"gpt-image-2": base, model: base, flare: base[1:]}}
	key := &APIKey{ID: 10084, GroupID: &group.ID, Group: group}
	var accounts []Account
	for _, v := range reg.Suppliers {
		accounts = append(accounts, Account{ID: v.ID, GroupIDs: []int64{10022}, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 10,
			Credentials: map[string]any{"base_url": "https://" + v.Host, "api_key": "synthetic", "model_mapping": map[string]any{model: model}}})
	}
	req := &OpenAIImagesRequest{N: 1, SizeTier: "2K", Endpoint: openAIImagesEditsEndpoint}
	plan := func(m string) *imageRoutePlan { return requestPlan(s.ImageRouteContext(t.Context(), key, m, req, "")) }
	require.Equal(t, base[1:], plan(flare).primary)
	require.Equal(t, []int64{10173}, plan(flare).reserve)
	req.OutputFormat = "gif"
	require.Equal(t, base[1:], plan(flare).primary, "preserve both existing 2.6 animation routes")
	require.Empty(t, plan(flare).reserve, "the static-only rescue must never receive animation traffic")
	req.OutputFormat = ""
	key.ID, group.ID = 10052, 10011
	require.Equal(t, base, plan("gpt-image-2").primary)
	require.Empty(t, plan("gpt-image-2").reserve)
	key.ID, group.ID = 10084, 10022
	const (
		healthy = iota
		busy
		isolated
		rejected
		uncertain
		states
	)
	for scenario := 0; scenario < states*states*states*states; scenario++ {
		h.dir = root
		ctx := s.ImageRouteContext(t.Context(), key, model, req, "")
		p := requestPlan(ctx)
		require.Equal(t, base, p.primary)
		require.Equal(t, []int64{10173}, p.reserve)
		p.registry.BusyWaitMS = 0 // The real bounded wait is tested separately.
		p.dir = filepath.Join(root, fmt.Sprint(scenario))
		h.dir = "" // deterministic in-memory gates, real on-disk budget
		h.state = map[imagePoolKey]imageCircuit{}
		full := map[int64]bool{}
		status := map[int64]int{}
		n := scenario
		var want, attempted []int64
		stopped := false
		for _, v := range reg.Suppliers {
			state := n % states
			n /= states
			status[v.ID] = state
			if state == busy {
				full[v.ID] = true
				continue
			}
			if state == isolated {
				tripTestRoute(t, h, imageProbeTarget{Group: group.ID, Account: v.ID, Host: v.Host, Model: model})
				continue
			}
			if !stopped && len(want) < MaxImageSuppliers {
				want = append(want, v.ID)
				stopped = state != rejected
			}
		}
		for range 5 {
			pick, e := pickRouteTest(t, s, ctx, accounts, full, attempted...)
			if e != nil {
				require.ErrorIs(t, e, ErrImageRouteExhausted)
				break
			}
			id := pick.Account.ID
			require.NotContains(t, attempted, id)
			attempted = append(attempted, id)
			if status[id] == rejected {
				pick.ReportOrderedImage(nil, &UpstreamFailoverError{StatusCode: 429})
				continue
			}
			if status[id] == uncertain {
				pick.ReportOrderedImage(nil, errImageOriginUncertain)
			} else {
				pick.ReportOrderedImage(&OpenAIForwardResult{ImageCount: 1}, nil)
			}
			break
		}
		require.Equalf(t, want, attempted, "scenario %d: %v", scenario, status)
		used, valid := readImageSpend(filepath.Join(p.dir, reserveFile), time.Now(), reserveLimit, reserveMicros)
		require.True(t, valid)
		require.Equal(t, slices.Contains(want, int64(10173)), used.Calls == 1)
		require.LessOrEqual(t, used.Calls, 1)
		for _, gate := range h.state {
			require.Zero(t, gate.pending)
		}
	}
}

func TestFactoryDiagnosticsNeverOverrideNativeRankingAndTrustedJobRef(t *testing.T) {
	s, key, _ := routeFixture(t)
	const job = "imgjob_0123456789abcdef0123456789abcdef"
	request := func() context.Context {
		return s.ImageRouteContext(t.Context(), key, flare, &OpenAIImagesRequest{N: 1, SizeTier: "1K"}, job)
	}
	for _, tc := range []struct {
		n, good int
		ms      int64
		first   int64
	}{
		{4, 0, 0, 154}, {5, 3, 30000, 177}, {5, 4, 30000, 154}, {5, 5, 89999, 154}, {5, 5, 90000, 177},
	} {
		h := s.imageHealth()
		h.routes = nil
		for i := range tc.n {
			ctx := request()
			if i == 0 {
				var err error
				ctx, err = WithImageOriginJournal(ctx, nil, func(*ImageOriginReceipt) error { return nil })
				require.NoError(t, err)
			}
			if i < tc.good {
				RecordImageAttempt(ctx, 154, &OpenAIForwardResult{ImageCount: 1}, nil, tc.ms)
			} else {
				RecordImageAttempt(ctx, 154, nil, errImageOriginUncertain, 123)
			}
			s.FinishImageRoute(ctx)
		}
		p := requestPlan(request())
		require.EqualValues(t, 154, p.primary[0], tc)
		require.Equal(t, []int64{173}, p.reserve)
		history := h.routeHistory(p.file, time.Now())
		require.Empty(t, history[0].Ref)
		require.Equal(t, job[len(job)-10:], history[tc.n-1].Ref)
	}
}

func TestFactoryShortBusyBurstYieldsToNormalAndHonorsCancellation(t *testing.T) {
	s, key, accounts := routeFixture(t)
	for _, cancelEarly := range []bool{false, true} {
		ctx, cancel := context.WithCancel(s.ImageRouteContext(t.Context(), key, flare, &OpenAIImagesRequest{N: 1, SizeTier: "1K"}, ""))
		calls := 0
		r, _, err := s.imageHealth().selectRoute(ctx, nil, accounts, flare, nil, func(skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
			calls++
			for i := range accounts {
				a := &accounts[i]
				if _, skipIt := skip[a.ID]; skipIt {
					continue
				}
				require.NotEqualValues(t, 173, a.ID)
				if calls <= 2 {
					if cancelEarly && calls == 2 {
						cancel()
					}
					return &AccountSelectionResult{Account: a, WaitPlan: &AccountWaitPlan{}}, OpenAIAccountScheduleDecision{}, nil
				}
				return &AccountSelectionResult{Account: a, Acquired: true}, OpenAIAccountScheduleDecision{}, nil
			}
			return nil, OpenAIAccountScheduleDecision{}, ErrNoAvailableAccounts
		})
		cancel()
		if cancelEarly {
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, r)
		} else {
			require.NoError(t, err)
			require.EqualValues(t, 154, r.Account.ID)
			r.ReleaseImagePermit()
		}
		require.NoFileExists(t, filepath.Join(s.imageHealth().dir, reserveFile))
	}
}
