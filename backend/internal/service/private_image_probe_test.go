package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

const testImageProbeConfig = `{"enabled":true,"daily_limit":4,"daily_max_cny_micros":1000000,"targets":[{"group_id":11,"account_id":31,"host":"relay.example","model":"gpt-image-2","unit_max_cny_micros":25000}]}`

func probeFixture(t *testing.T) (*imageCircuits, imageProbePolicy, imageProbeTarget) {
	t.Helper()
	p, ok := imageProbeConfig(testImageProbeConfig)
	require.True(t, ok)
	return testImagePool(t.TempDir()), p, p.Targets[0]
}
func testImagePool(dir string) *imageCircuits {
	return &imageCircuits{dir: dir, state: map[imagePoolKey]imageCircuit{}}
}
func tripTestRoute(t *testing.T, h *imageCircuits, target imageProbeTarget) {
	t.Helper()
	now := time.Now().Add(-4 * time.Minute)
	permit, _, _ := h.admit(target.key(), target.Account, true, now, false, false)
	require.NotNil(t, permit)
	permit.finish(now, imageUnavailable)
}

func TestPrivateImageQuarantineSurvivesRestart(t *testing.T) {
	h, p, target := probeFixture(t)
	key := target.key()
	stale, _, _ := h.admit(key, target.Account, true, time.Now(), false, false)
	tripTestRoute(t, h, target)
	reboot := testImagePool(h.dir)
	gate, due := reboot.due(target, time.Now())
	require.True(t, due)
	require.True(t, gate.Edit)
	alias := target
	alias.Account++
	require.Equal(t, key, alias.key())
	_, due = reboot.due(alias, time.Now())
	require.False(t, due)
	for _, repair := range []bool{true, false} {
		permit, overflow, _ := reboot.admit(key, target.Account, true, time.Now().Add(30*24*time.Hour), true, repair)
		require.Nil(t, permit)
		require.False(t, overflow)
	}
	other := target
	other.Group++
	permit, _, _ := reboot.admit(other.key(), target.Account, false, time.Now(), false, false)
	require.NotNil(t, permit)
	permit.finish(time.Now(), imageHealthy)
	require.True(t, reboot.verify(target, gate, p, time.Now(), func() bool { return true }))
	stale.finish(time.Now(), imageUnavailable)
	// Two leases are shared across processes even immediately after a probe.
	a, _, _ := h.admit(key, target.Account, true, time.Now(), false, false)
	b, _, _ := reboot.admit(key, target.Account, true, time.Now(), false, false)
	c, _, _ := reboot.admit(key, target.Account, true, time.Now(), false, false)
	require.NotNil(t, a)
	require.NotNil(t, b)
	require.Nil(t, c)
	a.finish(time.Now(), imageUnavailable)
	b.finish(time.Now(), imageHealthy)
	gate, due = reboot.due(target, time.Now())
	require.False(t, due)
	require.Equal(t, 3*time.Minute, gate.Cooldown)
	require.Zero(t, gate.Ramp)
}

func TestPrivateImageProbeRampFinishesAndBackoffResets(t *testing.T) {
	h, p, target := probeFixture(t)
	tripTestRoute(t, h, target)
	g, _ := h.due(target, time.Now())
	require.True(t, h.verify(target, g, p, time.Now(), func() bool { return true }))
	for range 2 {
		a, _, _ := h.admit(target.key(), target.Account, true, time.Now(), false, false)
		require.NotNil(t, a)
		a.finish(time.Now(), imageHealthy)
	}
	g, _ = h.due(target, time.Now())
	require.Zero(t, g.Ramp)
	require.Zero(t, g.Cooldown)
	tripTestRoute(t, h, target)
	g, _ = h.due(target, time.Now())
	require.Equal(t, 3*time.Minute, g.Cooldown)
}

func TestPrivateImageProbeRaceAndStaleTicket(t *testing.T) {
	// Keep this set of attempts in one Shanghai billing day regardless of
	// the host clock. The budget test below covers the midnight rollover.
	synctest.Test(t, func(t *testing.T) {
		h, p, target := probeFixture(t)
		tripTestRoute(t, h, target)
		g, _ := h.due(target, time.Now())
		var calls atomic.Int64
		var wg sync.WaitGroup
		for range 32 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				testImagePool(h.dir).verify(target, g, p, time.Now(), func() bool { calls.Add(1); return false })
			}()
		}
		wg.Wait()
		require.Equal(t, int64(1), calls.Load())
		for _, m := range []int{3, 3, 3, 3} {
			gate, due := h.due(target, time.Now())
			require.False(t, due)
			require.Equal(t, time.Duration(m)*time.Minute, gate.Cooldown)
			time.Sleep(time.Until(gate.Until))
			require.False(t, h.verify(target, g, p, time.Now(), func() bool { t.Fatal("stale probe replay"); return true }))
			if calls.Load() == 4 {
				require.False(t, h.verify(target, gate, p, time.Now(), func() bool { t.Fatal("daily limit exceeded"); return true }))
				break
			}
			require.False(t, h.verify(target, gate, p, time.Now(), func() bool { calls.Add(1); return false }))
		}
		require.Equal(t, int64(4), calls.Load())
	})
}

func TestPrivateImageProbeConfigAndBudget(t *testing.T) {
	h, p, target := probeFixture(t)
	for _, raw := range []string{"", "null", "{}", testImageProbeConfig + " {}", strings.Replace(testImageProbeConfig, "true", "false", 1), strings.Replace(testImageProbeConfig, "4", "5", 1), strings.Replace(testImageProbeConfig, "1000000", "1000001", 1), strings.Replace(testImageProbeConfig, "relay.example", "relay.example:443", 1), strings.Replace(testImageProbeConfig, "gpt-image-2", "other", 1)} {
		_, ok := imageProbeConfig(raw)
		require.False(t, ok)
	}
	p.Budget = target.Cost
	before := time.Date(2026, 12, 30, 15, 59, 0, 0, time.UTC)
	require.True(t, p.charge(h.dir, target, before))
	require.False(t, p.charge(h.dir, target, before))
	require.True(t, p.charge(h.dir, target, before.Add(time.Minute)))
	require.False(t, p.charge(h.dir, target, before))
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, "probe-budget.json"), []byte("{"), 0600))
	require.False(t, p.charge(h.dir, target, before))
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, target.key().fileID()+".json"), []byte("{}"), 0600))
	a, _, _ := h.admit(target.key(), target.Account, false, time.Now(), false, false)
	require.Nil(t, a)
}

func TestPrivateImageProbeAccountMustMatch(t *testing.T) {
	_, _, target := probeFixture(t)
	g := &Group{ID: 11, Status: StatusActive, AllowImageGeneration: true, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": {31, 32}}}
	a := newOpenAIImagesAPIKeyAccount()
	a.Credentials["base_url"] = "https://relay.example/v1"
	a.GroupIDs = []int64{11, 12}
	a.Status = StatusActive
	a.Schedulable = true
	require.True(t, target.matches(g, a))
	g.ID = 12
	require.False(t, target.matches(g, a))
	g.ID = 11
	a.GroupIDs = []int64{12}
	require.False(t, target.matches(g, a))
	a.GroupIDs = []int64{11}
	a.ID = 32
	require.False(t, target.matches(g, a))
	a.ID = 31
	a.Credentials["base_url"] = "https://another.example/v1"
	require.False(t, target.matches(g, a))
}

type localProbeUpstream struct {
	HTTPUpstream
	t     *testing.T
	calls int
	edit  bool
	out   string
}

func (u *localProbeUpstream) Do(r *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	u.calls++
	require.Equal(u.t, int64(31), id)
	require.Equal(u.t, "relay.example", r.URL.Host)
	require.Equal(u.t, "POST", r.Method)
	require.True(u.t, HTTPUpstreamRedirectsDisabled(r.Context()))
	require.Empty(u.t, r.Header.Get("Cookie"))
	require.Empty(u.t, r.Header.Get("X-Sub2API-Image-Job-ID"))
	body, err := io.ReadAll(r.Body)
	require.NoError(u.t, err)
	require.Contains(u.t, string(body), "solid blue circle")
	require.Contains(u.t, string(body), "gpt-image-2")
	require.Equal(u.t, u.edit, strings.HasSuffix(r.URL.Path, "/edits"))
	require.Equal(u.t, u.edit, bytes.Contains(body, []byte("probe.png")))
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(u.out))}, nil
}
func TestPrivateImageProbeRequiresActualImage(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, png.Encode(&out, image.NewGray(image.Rect(0, 0, 1024, 1024))))
	valid := `{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(out.Bytes()) + `"}]}`
	for _, edit := range []bool{false, true} {
		for _, result := range []string{valid, `{"data":[{"b64_json":"aW1hZ2U="}]}`, `{"data":[]}`, `{"error":{"message":"bad gateway"}}`} {
			require.True(t, json.Valid([]byte(result)))
			u := &localProbeUpstream{t: t, edit: edit, out: result}
			s := newOpenAIImagesTestService(u)
			a := newOpenAIImagesAPIKeyAccount()
			a.Credentials["base_url"] = "https://relay.example/v1"
			g := &Group{ID: 11, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": {31, 32}}}
			require.Equal(t, result == valid, s.sendImageProbe(t.Context(), g, a, "gpt-image-2", edit))
			require.Equal(t, 1, u.calls)
		}
	}
}

type probeAccountRepo struct {
	AccountRepository
	account *Account
}

func (r *probeAccountRepo) GetByID(context.Context, int64) (*Account, error) { return r.account, nil }

type probeGroupRepo struct {
	GroupRepository
	group *Group
}

func (r *probeGroupRepo) GetByID(context.Context, int64) (*Group, error) { return r.group, nil }

type probeSlot struct {
	ConcurrencyCache
	busy               bool
	acquired, released int
}

func (s *probeSlot) AcquireAccountSlot(context.Context, int64, int, string) (bool, error) {
	if s.busy {
		return false, nil
	}
	s.acquired++
	return true, nil
}
func (s *probeSlot) ReleaseAccountSlot(context.Context, int64, string) error {
	s.released++
	return nil
}

func TestPrivateImageProbeWorkerUsesIsolatedSlot(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, png.Encode(&out, image.NewGray(image.Rect(0, 0, 1024, 1024))))
	u := &localProbeUpstream{t: t, edit: true, out: `{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(out.Bytes()) + `"}]}`}
	s := newOpenAIImagesTestService(u)
	a := newOpenAIImagesAPIKeyAccount()
	a.Credentials["base_url"] = "https://relay.example/v1"
	a.GroupIDs = []int64{11}
	a.Status = StatusActive
	a.Schedulable = true
	a.Concurrency = 3
	g := &Group{ID: 11, Status: StatusActive, AllowImageGeneration: true, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": {31, 32}}}
	slots := &probeSlot{busy: true}
	s.cfg.Pricing.DataDir = t.TempDir()
	s.schedulerSnapshot = &SchedulerSnapshotService{groupRepo: &probeGroupRepo{group: g}}
	s.accountRepo = &probeAccountRepo{account: a}
	s.concurrencyService = NewConcurrencyService(slots)
	_, p, target := probeFixture(t)
	h := s.imageHealth()
	tripTestRoute(t, h, target)
	s.probeImageRoute(t.Context(), p, target)
	require.Zero(t, u.calls)
	slots.busy = false
	g.AllowImageGeneration = false
	s.probeImageRoute(t.Context(), p, target)
	require.Zero(t, u.calls)
	g.AllowImageGeneration = true
	s.probeImageRoute(t.Context(), p, target)
	require.Equal(t, 1, u.calls)
	require.Equal(t, 1, slots.acquired)
	require.Equal(t, 1, slots.released)
	gate, _ := h.due(target, time.Now())
	require.Equal(t, 1, gate.Ramp)
	s.probeImageRoute(t.Context(), p, target)
	require.Equal(t, 1, u.calls)
	require.False(t, validProbeImage([]byte(u.out), out.Bytes(), nil), "an unchanged edit input is not a successful probe")
}
func TestPrivateImageInvalidOrderedGroupDoesNotFallBack(t *testing.T) {
	group := int64(11)
	s := newOpenAIImagesTestService(nil)
	for _, g := range []*Group{
		{ID: 11, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": {0, -1}}},
		{ID: 12, ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": {31}}},
	} {
		ctx := WithOrderedImages(t.Context(), g, "gpt-image-2")
		_, _, err := s.SelectAccountWithSchedulerForImages(ctx, &group, "", "gpt-image-2", nil, OpenAIImagesCapabilityAPIKey)
		require.ErrorIs(t, err, ErrNoAvailableAccounts)
	}
}

func TestPrivateImageFirstInstallCanCarryLegacyOutage(t *testing.T) {
	raw := strings.Replace(testImageProbeConfig, `"account_id":31`, `"account_id":31,"initial_failure":"edit"`, 1)
	t.Setenv("PRIVATE_IMAGE_PROBES", raw)
	p, ok := imageProbeConfig(raw)
	require.True(t, ok)
	target := p.Targets[0]
	dir := t.TempDir()
	open := func() *imageCircuits {
		svc := newOpenAIImagesTestService(nil)
		svc.cfg.Pricing.DataDir = dir
		return svc.imageHealth()
	}
	h := open()
	g, ready := h.due(target, time.Now())
	require.False(t, ready)
	require.True(t, g.Edit)
	permit, _, _ := h.admit(target.key(), target.Account, true, g.Until, false, false)
	require.Nil(t, permit)
	require.True(t, h.verify(target, g, p, g.Until, func() bool { return true }))
	after, _ := open().due(target, time.Now())
	require.Equal(t, 1, after.Ramp)
	require.True(t, after.Until.IsZero())
}

func TestPrivateImageRepairReadinessChecksExactAccount(t *testing.T) {
	_, p, target := probeFixture(t)
	var nilService *OpenAIGatewayService
	require.False(t, nilService.ImageRepairReady(11, 31, target.Model))
	svc := newOpenAIImagesTestService(nil)
	svc.cfg.Pricing.DataDir = t.TempDir()
	a := newOpenAIImagesAPIKeyAccount()
	a.Credentials["base_url"] = "https://relay.example/v1"
	a.GroupIDs = []int64{11, 12}
	a.Status = StatusActive
	a.Schedulable = true
	svc.accountRepo = &probeAccountRepo{account: a}
	h := svc.imageHealth()
	ready := func() bool { return svc.ImageRepairReady(11, a.ID, target.Model) }
	require.False(t, ready())
	deliver := func(when time.Time) {
		permit, _, _ := h.admit(target.key(), 31, false, when, false, false)
		require.NotNil(t, permit)
		permit.finish(when, imageHealthy)
	}
	deliver(time.Now().Add(-31 * time.Minute))
	require.False(t, ready())
	deliver(time.Now())
	require.True(t, ready())
	require.False(t, svc.ImageRepairReady(12, 31, target.Model))
	require.False(t, svc.ImageRepairReady(11, 31, "gpt-image-1"))
	a.ID = 32
	require.False(t, ready())
	a.ID = 31
	a.Schedulable = false
	require.False(t, ready())
	a.Schedulable = true
	// A failure on edits does not take pure text generations offline.
	tripTestRoute(t, h, target)
	require.True(t, ready())
	fault, _, _ := h.admit(target.key(), 31, false, time.Now().Add(-4*time.Minute), false, false)
	require.NotNil(t, fault)
	fault.finish(time.Now().Add(-4*time.Minute-time.Second), imageUnavailable)
	require.False(t, ready())
	g, _ := h.due(target, time.Now())
	require.True(t, h.verify(target, g, p, time.Now(), func() bool { return true }))
	for range 2 {
		require.False(t, ready())
		deliver(time.Now())
	}
	require.True(t, ready())
	require.Zero(t, h.state[target.key().line(31, false)].pending)
}

func TestPrivateImageSharedBudgetAndFirstChecks(t *testing.T) {
	h, p, a := probeFixture(t)
	b, c := a, a
	b.Account, b.Host = a.Account+1, "b.example"
	c.Account, c.Host = a.Account+2, "c.example"
	p.Targets = []imageProbeTarget{a, b, c}
	now := time.Now()
	tripTestRoute(t, h, a)
	g, due := h.due(a, now)
	require.True(t, due)
	require.False(t, h.verify(a, g, p, now, func() bool { return false }))
	tripTestRoute(t, h, b)
	tripTestRoute(t, h, c)
	h = testImagePool(h.dir)
	require.Equal(t, []imageProbeTarget{b, c, a}, h.pendingChecks(p.Targets, now.Add(4*time.Minute)))
	for range 3 {
		require.True(t, p.charge(h.dir, a, now), "no fixed allocation")
	}
	require.False(t, p.charge(h.dir, b, now))
	spent, ok := readImageSpend(filepath.Join(h.dir, "probe-budget.json"), now, 4, 1000000)
	require.True(t, ok)
	require.Equal(t, 4, spent.Calls)
	require.EqualValues(t, 100000, spent.Micros)
	require.True(t, p.charge(h.dir, c, now.Add(24*time.Hour)))
}

func TestPrivateImageProbeHonorsPriorSpendAndUnitCost(t *testing.T) {
	h, p, a := probeFixture(t)
	now := time.Now()
	path := filepath.Join(h.dir, "probe-budget.json")
	require.True(t, reserveImageSpend(path, now, 75000, 4, 1000000, 4, 1000000))
	require.True(t, p.charge(h.dir, a, now))
	require.False(t, p.charge(h.dir, a, now))
	a.Cost++
	p.Targets = []imageProbeTarget{a}
	require.False(t, p.charge(h.dir, a, now.Add(24*time.Hour)))
}

func TestPrivateImageNewOutageGetsFirstCheckBeforeRetry(t *testing.T) {
	h, p, a := probeFixture(t)
	b := a
	b.Account, b.Host = 32, "b.example"
	p.Targets = []imageProbeTarget{a, b}
	for _, target := range p.Targets {
		tripTestRoute(t, h, target)
		g, due := h.due(target, time.Now())
		require.True(t, due)
		require.Equal(t, target == b, h.verify(target, g, p, time.Now(), func() bool { return target == b }))
	}
	// b recovered, then encountered a distinct incident. a is waiting for a retry.
	tripTestRoute(t, h, b)
	h = testImagePool(h.dir)
	require.Equal(t, []imageProbeTarget{b, a}, h.pendingChecks(p.Targets, time.Now().Add(5*time.Minute)))
}
