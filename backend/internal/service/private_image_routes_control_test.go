//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type imageRouteAccounts struct {
	AccountRepository
	accounts []Account
}

func (repo imageRouteAccounts) GetByID(ctx context.Context, id int64) (*Account, error) {
	for i := range repo.accounts {
		if repo.accounts[i].ID == id {
			return &repo.accounts[i], nil
		}
	}
	return nil, ErrNoAvailableAccounts
}

func (repo imageRouteAccounts) GetByIDs(ctx context.Context, ids []int64) ([]*Account, error) {
	var found []*Account
	for i := range repo.accounts {
		if slices.Contains(ids, repo.accounts[i].ID) {
			found = append(found, &repo.accounts[i])
		}
	}
	return found, nil
}

func TestFactoryRouteControlOwnsOnlyOneKeyAndModel(t *testing.T) {
	s, key, a := routeFixture(t)
	s.accountRepo = imageRouteAccounts{accounts: a}
	ctx := t.Context()
	before, err := s.ManageImageRoutes(ctx, key, flare, nil)
	require.NoError(t, err)
	require.Len(t, before.Rows, 3)
	require.Equal(t, "reserve", before.Rows[2].Mode)
	data, _ := json.Marshal(before)
	for _, secret := range []string{"test-key", "a.example", "https://", "model_mapping", "api_key"} {
		require.NotContains(t, string(data), secret)
	}
	other := *key
	other.ID++
	_, err = s.ManageImageRoutes(ctx, &other, flare, nil)
	require.ErrorIs(t, err, ErrImageRouteAbsent)
	require.Nil(t, requestPlan(s.ImageRouteContext(ctx, &other, flare, &OpenAIImagesRequest{N: 1}, "")))
	_, err = s.ManageImageRoutes(ctx, key, "gpt-image-2", nil)
	require.ErrorIs(t, err, ErrImageRouteAbsent)
	for _, order := range [][]ImageRouteChoice{
		{{154, "off"}, {177, "off"}, {173, "reserve"}}, {{154, "normal"}, {177, "normal"}, {173, "normal"}},
		{{154, "normal"}, {177, "normal"}, {173, "rush"}}, {{154, "normal"}, {177, "normal"}, {188, "reserve"}},
		{{154, "normal"}, {154, "off"}, {173, "reserve"}}, {{154, "normal"}, {177, "normal"}},
	} {
		_, err = s.ManageImageRoutes(ctx, key, flare, &ImageRouteUpdate{Version: before.Version, ImageRouteSettings: ImageRouteSettings{Order: order}})
		require.ErrorIs(t, err, ErrImageRouteInvalid)
	}
	update := &ImageRouteUpdate{Version: before.Version, ImageRouteSettings: ImageRouteSettings{Adaptive: true, Order: []ImageRouteChoice{{177, "normal"}, {154, "off"}, {173, "reserve"}}}}
	after, err := s.ManageImageRoutes(ctx, key, flare, update)
	require.NoError(t, err)
	require.True(t, after.NativeScheduler)
	require.False(t, after.Adaptive)
	require.NotEqual(t, before.Version, after.Version)
	require.Equal(t, []int64{154, 177}, key.Group.ModelRouting[flare])
	_, err = s.ManageImageRoutes(ctx, key, flare, update)
	require.ErrorIs(t, err, ErrImageRouteConflict)
	req := &OpenAIImagesRequest{N: 1, SizeTier: "1K"}
	p := requestPlan(s.ImageRouteContext(ctx, key, flare, req, ""))
	require.Equal(t, []int64{177}, p.primary)
	require.Equal(t, []int64{173}, p.reserve)
	// A restart reads the same override. Adding another operator-approved
	// supplier does not send traffic until explicitly enabled.
	s.orderedHealth = testImagePool(p.dir)
	t.Setenv("PRIVATE_IMAGE_ROUTING", strings.Replace(testImageRoutes, `"suppliers":[`, `"suppliers":[{"id":179,"label":"New","host":"n.example","unitMicros":7000,"operations":["generation"]},`, 1))
	a = append(a, Account{ID: 179, GroupIDs: []int64{22}, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Credentials: map[string]any{"base_url": "https://n.example", "api_key": "test"}})
	s.accountRepo = imageRouteAccounts{accounts: a}
	newer, err := s.ManageImageRoutes(ctx, key, flare, nil)
	require.NoError(t, err)
	require.Len(t, newer.Rows, 4)
	require.Equal(t, "off", newer.Rows[3].Mode)
	require.NotEqual(t, newer.Version, after.Version)
	require.Equal(t, int64(177), newer.Rows[0].ID)
	require.NoError(t, os.WriteFile(filepath.Join(p.dir, p.file+".json"), []byte("{"), 0600))
	_, err = s.ManageImageRoutes(ctx, key, flare, nil)
	require.ErrorIs(t, err, ErrImageRouteInvalid)
	_, err = pickRouteTest(t, s, s.ImageRouteContext(ctx, key, flare, req, ""), a, nil)
	require.ErrorIs(t, err, ErrImageRouteExhausted)
}

func TestFactoryEmergencyProbeAndRepairRespectControl(t *testing.T) {
	s, key, a := routeFixture(t)
	s.accountRepo = imageRouteAccounts{accounts: a}
	p, ok := imageProbeConfig(`{"enabled":true,"daily_limit":2,"daily_max_cny_micros":400000,"targets":[{"group_id":22,"account_id":173,"host":"c.example","model":"gpt-image-2.6-flare","unit_max_cny_micros":200000}]}`)
	require.True(t, ok)
	target := p.Targets[0]
	require.True(t, s.probeAuthorized(target, key.Group, &a[2], false))
	ready := func(id int64, operation, tier string) bool {
		managed, ok := s.ImageRepairTarget(t.Context(), key, 22, id, flare, operation, tier)
		require.True(t, managed)
		return ok
	}
	require.False(t, ready(177, "edit", "1K"), "cold target")
	pick, err := pickRouteTest(t, s, s.ImageRouteContext(t.Context(), key, flare, &OpenAIImagesRequest{N: 1, SizeTier: "1K", Endpoint: openAIImagesEditsEndpoint}, ""), a, nil, 154)
	require.NoError(t, err)
	pick.ReportOrderedImage(&OpenAIForwardResult{ImageCount: 1}, nil)
	require.True(t, ready(177, "edit", "1K"))
	require.False(t, ready(177, "generation", "1K"))
	require.False(t, ready(177, "gif", "1K"))
	require.False(t, ready(177, "", "1K"))
	require.False(t, ready(177, "edit", ""))
	a[1].Extra = map[string]any{AccountExtraOpenAIImageSizeTiers: []string{"2K"}}
	require.False(t, ready(177, "edit", "1K"))
	require.True(t, ready(177, "edit", "2K"))
	a[1].Extra = nil
	require.False(t, ready(173, "edit", "1K"))
	view, err := s.ManageImageRoutes(t.Context(), key, flare, nil)
	require.NoError(t, err)
	_, err = s.ManageImageRoutes(t.Context(), key, flare, &ImageRouteUpdate{Version: view.Version, ImageRouteSettings: ImageRouteSettings{Order: []ImageRouteChoice{{154, "normal"}, {177, "off"}, {173, "off"}}}})
	require.NoError(t, err)
	require.False(t, ready(177, "edit", "1K"))
	require.False(t, s.probeAuthorized(target, key.Group, &a[2], false))
	ctx := s.ImageRouteContext(t.Context(), key, flare, &OpenAIImagesRequest{N: 1, SizeTier: "1K"}, "")
	prior := &ImageOriginReceipt{AccountID: 173, Host: "c.example", TaskID: originID, Binding: "previous", Started: time.Now()}
	resumed, err := WithImageOriginJournal(ctx, prior, nil)
	require.NoError(t, err)
	got, err := pickRouteTest(t, s, resumed, a, nil)
	require.NoError(t, err)
	require.Equal(t, int64(173), got.Account.ID)
	got.ReleaseImagePermit()
	prior.Host = "other.example"
	_, err = WithImageOriginJournal(ctx, prior, nil)
	require.Error(t, err)
}

func TestFactoryConcurrentOperatorsAndDateBoundary(t *testing.T) {
	s, key, a := routeFixture(t)
	s.accountRepo = imageRouteAccounts{accounts: a}
	initial, err := s.ManageImageRoutes(t.Context(), key, flare, nil)
	require.NoError(t, err)
	start := make(chan struct{})
	done := make(chan error, 2)
	for _, ids := range [][2]int64{{154, 177}, {177, 154}} {
		go func() {
			<-start
			_, e := s.ManageImageRoutes(t.Context(), key, flare, &ImageRouteUpdate{Version: initial.Version,
				ImageRouteSettings: ImageRouteSettings{Order: []ImageRouteChoice{{ids[0], "normal"}, {ids[1], "off"}, {173, "reserve"}}}})
			done <- e
		}()
	}
	close(start)
	e, other := <-done, <-done
	if e != nil {
		e, other = other, e
	}
	require.NoError(t, e)
	require.ErrorIs(t, other, ErrImageRouteConflict)
	after, err := s.ManageImageRoutes(t.Context(), key, flare, nil)
	require.NoError(t, err)
	require.NotEqual(t, initial.Version, after.Version)
	require.Equal(t, "normal", after.Rows[0].Mode)
	require.Equal(t, "off", after.Rows[1].Mode)
	require.Equal(t, "reserve", after.Rows[2].Mode)

	path := filepath.Join(s.imageHealth().dir, reserveFile)
	before := time.Date(2026, 12, 31, 15, 59, 59, 0, time.UTC)
	reserve := func(now time.Time) bool {
		return reserveImageSpend(path, now, 100000, 1, 100000, reserveLimit, reserveMicros)
	}
	require.True(t, reserve(before))
	require.False(t, reserve(before))
	require.True(t, reserve(before.Add(time.Second)))
	require.False(t, reserve(before), "backward clock must not reset the budget")
	require.NoError(t, os.WriteFile(path, []byte("{"), 0600))
	require.False(t, reserve(before.Add(time.Second)))
	view, err := s.ManageImageRoutes(t.Context(), key, flare, nil)
	require.NoError(t, err)
	require.False(t, view.LedgerOK)
	req := &OpenAIImagesRequest{N: 1, SizeTier: "1K"}
	pick, err := pickRouteTest(t, s, s.ImageRouteContext(t.Context(), key, flare, req, ""), a, nil)
	require.NoError(t, err)
	require.Equal(t, after.Rows[0].ID, pick.Account.ID)
	pick.ReleaseImagePermit()
}

func TestFactoryRegistryCannotPromoteReserveOrOverstateTiers(t *testing.T) {
	s, key, a := routeFixture(t)
	a[2].Extra = map[string]any{AccountExtraOpenAIImageSizeTiers: []string{"1K"}}
	s.accountRepo = imageRouteAccounts{accounts: a}
	view, err := s.ManageImageRoutes(t.Context(), key, flare, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"1K"}, view.Rows[2].Tiers)
	// A partial registry or group migration must not turn emergency into the default.
	key.Group.ModelRouting[flare] = []int64{999, 173}
	req := &OpenAIImagesRequest{N: 1, SizeTier: "1K"}
	ctx := s.ImageRouteContext(t.Context(), key, flare, req, "")
	_, err = pickRouteTest(t, s, ctx, a, nil)
	require.ErrorIs(t, err, ErrImageRouteExhausted)
	require.NoFileExists(t, filepath.Join(s.imageHealth().dir, reserveFile))
}

func TestFactoryBudgetedRepairUsesAnotherApprovedUnvisitedNormalAccount(t *testing.T) {
	s, key, a := routeFixture(t)
	s.accountRepo = imageRouteAccounts{accounts: a}
	req := &OpenAIImagesRequest{N: 1, SizeTier: "1K"}
	warm, err := pickRouteTest(t, s, s.ImageRouteContext(t.Context(), key, flare, req, ""), a, nil, 154)
	require.NoError(t, err)
	warm.ReportOrderedImage(&OpenAIForwardResult{ImageCount: 1}, nil)
	for _, test := range []struct {
		label, cap, seen string
		want             bool
	}{
		{"unpriced", "0", "a.example", false},
		{"over approved price", "500001", "a.example", false},
		{"only visited aliases", "13000", "b.example", false},
		{"under shared reservation", "13000", "a.example", true},
	} {
		t.Run(test.label, func(t *testing.T) {
			t.Setenv("PRIVATE_IMAGE_ROUTING", strings.Replace(testImageRoutes, `"unitMicros":9000`, `"unitMicros":9000,"maxMicros":`+test.cap, 1))
			ctx := WithBudgetedImageHistory(t.Context(), []ImageVisit{{154, test.seen}}, 154, 450000)
			managed, ok := s.ImageRepairTarget(ctx, key, 22, 154, flare, "generation", "1K")
			require.True(t, managed)
			require.Equal(t, test.want, ok)
			got, err := pickRouteTest(t, s, s.ImageRouteContext(ctx, key, flare, req, ""), a, nil)
			if !test.want {
				require.ErrorIs(t, err, ErrImageRouteExhausted)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, int64(177), got.Account.ID)
			got.ReleaseImagePermit()
		})
	}
}

func TestFactoryControlShowsOperationsAndAcceptsOnlyCurrentProof(t *testing.T) {
	s, key, a := routeFixture(t)
	s.accountRepo = imageRouteAccounts{accounts: a}
	t.Setenv("PRIVATE_IMAGE_PROBES", `{"enabled":true,"daily_limit":4,"daily_max_cny_micros":100000,"targets":[{"group_id":22,"account_id":154,"host":"a.example","model":"gpt-image-2.6-flare","unit_max_cny_micros":25000}]}`)
	h := s.imageHealth()
	now := time.Now().Add(-4 * time.Minute)
	for i := 0; i < 3; i++ {
		q, _, _ := h.admit(imageRouteKey(22, 154, "a.example", flare), 154, true, now, false, false)
		q.scope = imageHealthScope{task: fmt.Sprint(i), page: fmt.Sprint(i)}
		q.finish(now, imageTransient)
	}
	view, err := s.ManageImageRoutes(t.Context(), key, flare, nil)
	require.NoError(t, err)
	require.True(t, view.NativeScheduler)
	require.Equal(t, 30000, view.BusyWaitMS)
	require.Equal(t, 4, view.Verification.CallsLeft)
	require.Equal(t, int64(100000), view.Verification.MicrosLeft)
	require.Len(t, view.Rows[0].Lines, 2)
	gen, line := view.Rows[0].Lines[0], view.Rows[0].Lines[1]
	require.Equal(t, "ready", gen.Health)
	require.Equal(t, "technical", line.Reason)
	require.Equal(t, 3, line.Failures)
	require.True(t, line.CanVerify)
	option := fmt.Sprintf(`{"version":"%s","verify":{"id":154,"operation":"edit","epoch":%d}}`, view.Version, line.Epoch)
	for _, raw := range []string{strings.Replace(option, "edit", "all", 1), strings.Replace(option, "154", "154,\"id\":151", 1), strings.Replace(option, `"verify":`, `"order":[],"verify":`, 1)} {
		_, err = DecodeImageRouteUpdate([]byte(raw))
		require.Error(t, err)
	}
	update, err := DecodeImageRouteUpdate([]byte(option))
	require.NoError(t, err)
	next, err := s.ManageImageRoutes(t.Context(), key, flare, update)
	require.NoError(t, err)
	require.True(t, next.Rows[0].Lines[1].Requested)
	require.Equal(t, view.Version, next.Version)
	require.Equal(t, 4, next.Verification.CallsLeft, "button never performs a paid POST")
	_, err = s.ManageImageRoutes(t.Context(), key, flare, update)
	require.ErrorIs(t, err, ErrImageRouteConflict)
}
