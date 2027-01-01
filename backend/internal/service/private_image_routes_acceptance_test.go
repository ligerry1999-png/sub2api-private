//go:build unit

package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFactoryAcceptanceNoBudgetForInvalidAccounts(t *testing.T) {
	for _, fault := range []string{"missing credential", "moved to different group"} {
		t.Run(fault, func(t *testing.T) {
			s, key, a := routeFixture(t)
			if fault == "missing credential" {
				delete(a[2].Credentials, "api_key")
			} else {
				a[2].GroupIDs = []int64{33}
			}
			ctx := s.ImageRouteContext(t.Context(), key, flare, &OpenAIImagesRequest{N: 1, SizeTier: "1K"}, "")
			got, err := pickRouteTest(t, s, ctx, a, nil, 154, 177)
			if got != nil {
				got.ReleaseImagePermit()
			}
			require.ErrorIs(t, err, ErrImageRouteExhausted)
			require.NoFileExists(t, filepath.Join(s.imageHealth().dir, reserveFile))
		})
	}
}

func TestFactoryAcceptanceColdSkipThenDecline(t *testing.T) {
	s, key, a := routeFixture(t)
	req := &OpenAIImagesRequest{N: 1, SizeTier: "1K"}
	first, err := pickRouteTest(t, s, s.ImageRouteContext(t.Context(), key, flare, req, ""), a, nil)
	require.NoError(t, err)
	require.EqualValues(t, 154, first.Account.ID)
	ctx := s.ImageRouteContext(t.Context(), key, flare, req, "")
	spread, err := pickRouteTest(t, s, ctx, a, map[int64]bool{154: true})
	require.NoError(t, err)
	require.EqualValues(t, 177, spread.Account.ID)
	first.ReportOrderedImage(&OpenAIForwardResult{ImageCount: 1}, nil)
	spread.ReportOrderedImage(nil, &UpstreamFailoverError{StatusCode: 429})
	next, err := pickRouteTest(t, s, ctx, a, nil, 177)
	require.NoError(t, err)
	defer next.ReleaseImagePermit()
	require.EqualValues(t, 154, next.Account.ID, "the untried normal supplier has just delivered; emergency spend is avoidable")
	require.NoFileExists(t, filepath.Join(s.imageHealth().dir, reserveFile))
}

func TestFactoryAcceptanceBudgetAcrossProcesses(t *testing.T) {
	const marker = "FACTORY_TEST_RESERVE_ROOT"
	if dir := os.Getenv(marker); dir != "" {
		model := os.Getenv("FACTORY_TEST_RESERVE_MODEL")
		p := imageRoutePlan{model: model, dir: dir, registry: imageRouteRegistry{DailyCalls: 3, DailyMicros: 450000}, suppliers: map[int64]imageSupplier{173: {ID: 173, MaxMicros: 200000}}}
		if p.bookReserve(context.Background(), 173) {
			fmt.Println("admitted-once")
		}
		return
	}
	dir := t.TempDir()
	type outcome struct {
		output string
		err    error
	}
	done := make(chan outcome, 4)
	for _, m := range []string{flare, "gpt-image-2", flare, "gpt-image-2"} {
		go func() {
			cmd := exec.Command(os.Args[0], "-test.run=^TestFactoryAcceptanceBudgetAcrossProcesses$")
			cmd.Env = append(os.Environ(), marker+"="+dir, "FACTORY_TEST_RESERVE_MODEL="+m)
			raw, err := cmd.CombinedOutput()
			done <- outcome{string(raw), err}
		}()
	}
	count := 0
	for range 4 {
		v := <-done
		require.NoError(t, v.err, v.output)
		count += strings.Count(v.output, "admitted-once")
	}
	require.Equal(t, 2, count)
	spend, ok := readImageSpend(filepath.Join(dir, reserveFile), time.Now(), reserveLimit, reserveMicros)
	require.True(t, ok)
	require.Equal(t, 2, spend.Calls)
	require.EqualValues(t, 400000, spend.Micros)
}

func TestFactoryAcceptanceRemainingBudget(t *testing.T) {
	s, key, a := routeFixture(t)
	raw := strings.Replace(testImageRoutes, `"dailyMicros":2000000`, `"dailyMicros":300000`, 1)
	raw = strings.Replace(raw, `"reserveOnly":true}]`, `"reserveOnly":true},{"id":179,"label":"Other","host":"d.example","unitMicros":90000,"maxMicros":100000,"reserveOnly":true,"operations":["generation"]}]`, 1)
	t.Setenv("PRIVATE_IMAGE_ROUTING", raw)
	a = append(a, Account{ID: 179, GroupIDs: []int64{22}, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"api_key": "test", "base_url": "https://d.example/v1", "model_mapping": map[string]any{flare: flare}}})
	for _, want := range []int64{173, 179} {
		ctx := s.ImageRouteContext(t.Context(), key, flare, &OpenAIImagesRequest{N: 1, SizeTier: "1K"}, "")
		choice, err := pickRouteTest(t, s, ctx, a, nil, 154, 177)
		require.NoError(t, err)
		require.Equal(t, want, choice.Account.ID)
		choice.ReportOrderedImage(&OpenAIForwardResult{ImageCount: 1}, nil)
	}
	spend, ok := readImageSpend(filepath.Join(s.imageHealth().dir, reserveFile), time.Now(), reserveLimit, reserveMicros)
	require.True(t, ok)
	require.EqualValues(t, 300000, spend.Micros)
}

func TestFactoryAcceptanceReserveReopensOnlyAfterProbe(t *testing.T) {
	s, key, a := routeFixture(t)
	target := imageProbeTarget{Group: 22, Account: 173, Host: "c.example", Model: flare, Cost: 200000}
	tripTestRoute(t, s.imageHealth(), target)
	s.orderedHealth = testImagePool(s.imageHealth().dir)
	h := s.imageHealth()
	req := &OpenAIImagesRequest{N: 1, Endpoint: openAIImagesEditsEndpoint, SizeTier: "1K"}
	route := func() (*AccountSelectionResult, error) {
		ctx := s.ImageRouteContext(t.Context(), key, flare, req, "")
		return pickRouteTest(t, s, ctx, a, nil, 154, 177)
	}
	_, err := route()
	require.ErrorIs(t, err, ErrImageRouteExhausted)
	require.NoFileExists(t, filepath.Join(h.dir, reserveFile))
	gate, due := h.due(target, time.Now())
	require.True(t, due)
	require.True(t, s.probeAuthorized(target, key.Group, &a[2], true))
	policy := imageProbePolicy{Enabled: true, Limit: 1, Budget: 200000, Targets: []imageProbeTarget{target}}
	require.False(t, h.verify(target, gate, policy, time.Now(), func() bool { t.Fatal("expensive probe"); return true }))
	target.Cost = 25000
	policy.Targets = []imageProbeTarget{target}
	require.True(t, h.verify(target, gate, policy, time.Now(), func() bool { return true }))
	first, err := route()
	require.NoError(t, err)
	defer first.ReleaseImagePermit()
	second, err := route()
	require.NoError(t, err)
	defer second.ReleaseImagePermit()
	_, err = route()
	require.ErrorIs(t, err, ErrImageRouteExhausted)
	spent, ok := readImageSpend(filepath.Join(h.dir, reserveFile), time.Now(), reserveLimit, reserveMicros)
	require.True(t, ok)
	require.Equal(t, 2, spent.Calls)
}

func TestFactoryAcceptanceSeparateKeyAndModel(t *testing.T) {
	s, key, a := routeFixture(t)
	const base = "gpt-image-2"
	key.Group.ModelRouting[base] = []int64{154, 177}
	raw := strings.Replace(testImageRoutes, `"models":["gpt-image-2.6-flare"]`, `"models":["gpt-image-2.6-flare","gpt-image-2"]`, 1)
	t.Setenv("PRIVATE_IMAGE_ROUTING", raw)
	s.accountRepo = imageRouteAccounts{accounts: a}
	view, err := s.ManageImageRoutes(t.Context(), key, flare, nil)
	require.NoError(t, err)
	_, err = s.ManageImageRoutes(t.Context(), key, flare, &ImageRouteUpdate{Version: view.Version, ImageRouteSettings: ImageRouteSettings{Order: []ImageRouteChoice{{177, "normal"}, {154, "off"}, {173, "off"}}}})
	require.NoError(t, err)
	ids := func(k *APIKey, m string) []int64 {
		ctx := s.ImageRouteContext(t.Context(), k, m, &OpenAIImagesRequest{N: 1, SizeTier: "1K"}, "")
		return ctx.Value(orderedImagesKey{}).([]int64)
	}
	other := *key
	other.ID++
	require.Equal(t, []int64{177}, ids(key, flare))
	require.Equal(t, []int64{154, 177, 173}, ids(key, base))
	require.Equal(t, []int64{154, 177}, ids(&other, flare))
	require.Equal(t, []int64{154, 177}, ids(&other, base))
}

func TestFactoryAcceptanceSettingsChangeBeforeResume(t *testing.T) {
	s, key, a := routeFixture(t)
	s.accountRepo = imageRouteAccounts{accounts: a}
	req := &OpenAIImagesRequest{N: 1, SizeTier: "1K"}
	fresh := func() context.Context { return s.ImageRouteContext(t.Context(), key, flare, req, "") }
	chosen, err := pickRouteTest(t, s, fresh(), a, nil, 154, 177)
	require.NoError(t, err)
	chosen.ReleaseImagePermit()
	prior := &ImageOriginReceipt{AccountID: 173, Host: "c.example", TaskID: originID, Binding: "fixture", Started: time.Now()}
	view, err := s.ManageImageRoutes(t.Context(), key, flare, nil)
	require.NoError(t, err)
	require.Equal(t, 1, view.UsedCalls)
	update := ImageRouteUpdate{Version: view.Version, ImageRouteSettings: ImageRouteSettings{Order: []ImageRouteChoice{{154, "normal"}, {177, "off"}, {173, "off"}}}}
	_, err = s.ManageImageRoutes(t.Context(), key, flare, &update)
	require.NoError(t, err)
	_, err = pickRouteTest(t, s, fresh(), a, nil, 154)
	require.ErrorIs(t, err, ErrImageRouteExhausted)
	resume, err := WithImageOriginJournal(fresh(), prior, nil)
	require.NoError(t, err)
	poll, err := pickRouteTest(t, s, resume, a, nil)
	require.NoError(t, err)
	require.Equal(t, prior.AccountID, poll.Account.ID)
	require.Nil(t, poll.imagePermit)
	latest, err := s.ManageImageRoutes(t.Context(), key, flare, nil)
	require.NoError(t, err)
	require.Equal(t, 1, latest.UsedCalls)
	_, err = pickRouteTest(t, s, CheckImageRouteModel(fresh(), "gpt-image-2"), a, nil)
	require.ErrorIs(t, err, ErrImageRouteExhausted)
	// Broken registry on restart cannot silently reactivate an opted-out route.
	t.Setenv("PRIVATE_IMAGE_ROUTING", "{")
	_, err = pickRouteTest(t, s, fresh(), a, nil)
	require.ErrorIs(t, err, ErrImageRouteExhausted)
	other := *key
	other.ID++
	legacy := s.ImageRouteContext(t.Context(), &other, flare, req, "")
	require.Nil(t, requestPlan(legacy))
	require.Equal(t, key.Group.ModelRouting[flare], legacy.Value(orderedImagesKey{}))
}
