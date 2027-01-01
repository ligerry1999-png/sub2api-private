//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

const originID = "imgtask_1624ed8d75344099b13c28a6fdb31a3e"
const originFields = `"object":"image.generation.task","id":"` + originID + `","task_id":"` + originID + `"`
const originProcessing = `{` + originFields + `,"status":"processing","poll_url":"https://wrong.example/steal"}`
const originDone = `{` + originFields + `,"status":"completed","http_status":200,"result":{"data":[{"b64_json":"aGVsbG8="}],"usage":{"input_tokens":1}}}`

type originScenario struct {
	HTTPUpstream
	t           *testing.T
	responses   []string
	paths       []string
	postStatus  int
	postLatency time.Duration
	readyAt     time.Time
	getStatus   int
	readCtx     context.Context
}

// A network response is still being read when Do returns its headers.
type liveOriginBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b liveOriginBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	return b.ReadCloser.Read(p)
}

func (o *originScenario) Do(r *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	o.t.Helper()
	require.Equal(o.t, int64(31), accountID)
	require.Equal(o.t, "relay.example", r.URL.Host)
	require.Equal(o.t, "Bearer sk-test", r.Header.Get("Authorization"))
	require.True(o.t, HTTPUpstreamRedirectsDisabled(r.Context()))
	require.Empty(o.t, r.URL.RawQuery)
	o.paths = append(o.paths, r.Method+" "+r.URL.Path)
	if r.Method == http.MethodPost && o.postLatency != 0 {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(o.postLatency):
		}
	}
	if r.Method == http.MethodGet && !o.readyAt.IsZero() {
		if time.Now().Before(o.readyAt) {
			o.responses = []string{originProcessing}
		} else {
			o.responses = []string{originDone}
		}
	}
	require.NotEmpty(o.t, o.responses)
	raw := o.responses[0]
	o.responses = o.responses[1:]
	if raw == "network" {
		return nil, context.DeadlineExceeded
	}
	code, requestID := http.StatusOK, "poll-identifier"
	if r.Method == http.MethodPost {
		code, requestID = o.postStatus, "submit-identifier"
		require.NotNil(o.t, r.Body)
	} else {
		require.Equal(o.t, "GET", r.Method)
		if o.getStatus != 0 {
			code = o.getStatus
		}
		require.Nil(o.t, r.Body)
		require.Empty(o.t, r.Header.Get("Content-Type"))
	}
	if r.Method == http.MethodPost {
		o.readCtx = r.Context()
	}
	header := http.Header{"X-Request-Id": {requestID}, "Content-Type": {"application/json"}}
	if code == http.StatusAccepted {
		header.Set("Location", "https://wrong.example/steal")
	}
	return &http.Response{StatusCode: code, Header: header, Body: liveOriginBody{io.NopCloser(strings.NewReader(raw)), r.Context()}}, nil
}

func testOrigin(t *testing.T, o HTTPUpstream, configure func(*Account), ctx context.Context, endpoint string) (*OpenAIForwardResult, error, string) {
	t.Helper()
	body := []byte(`{"model":"gpt-image-2","prompt":"an island"}`)
	c, rec := newOpenAIImagesTestContext(t, body)
	c.Request.URL.Path = endpoint
	acct := newOpenAIImagesAPIKeyAccount()
	acct.Credentials["base_url"] = "https://relay.example/provider/v1"
	acct.Extra = map[string]any{"private_image_task_mode": "sub2api"}
	if configure != nil {
		configure(acct)
	}
	svc := newOpenAIImagesTestService(o)
	parsed, err := svc.ParseOpenAIImagesRequest(c, body)
	require.NoError(t, err)
	result, err := svc.ForwardImages(ctx, c, acct, body, parsed, "")
	return result, err, rec.Header().Get(OpenAIImagesOutcomeUnknownHeader)
}

func originContext(t *testing.T) context.Context {
	ctx := WithOrderedImages(t.Context(), &Group{ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": {31, 32}}}, "gpt-image-2")
	return ctx
}

func TestOrderedImagePollsOriginalWithoutResubmitting(t *testing.T) {
	for _, test := range []struct {
		mode       string
		status     int
		postSuffix string
	}{
		{"sub2api", 202, "/async"}, {"", 202, ""}, {"sub2api", 524, "/async"},
	} {
		synctest.Test(t, func(t *testing.T) {
			o := &originScenario{t: t, postStatus: test.status, responses: []string{originProcessing, "network", originProcessing, originDone}}
			result, err, unknown := testOrigin(t, o, func(a *Account) { a.Extra["private_image_task_mode"] = test.mode }, originContext(t), "/v1/images/generations")
			require.NoError(t, err)
			require.Empty(t, unknown)
			require.Equal(t, 1, result.ImageCount)
			require.Equal(t, "submit-identifier", result.RequestID)
			require.ErrorIs(t, o.readCtx.Err(), context.Canceled, "release the header budget after the body has closed")
			get := "GET /provider/v1/images/tasks/" + originID
			require.Equal(t, []string{"POST /provider/v1/images/generations" + test.postSuffix, get, get, get}, o.paths)
		})
	}
}

func TestOrderedImageTaskFailureCannotMasqueradeAsSafeFallback(t *testing.T) {
	for _, test := range []struct {
		name, answer string
		safe         bool
	}{
		{"wrong id", strings.ReplaceAll(originDone, originID, originID+"a"), false},
		{"invalid result", `{` + originFields + `,"status":"completed","http_status":200,"result":{"data":[]}}`, false},
		{"timeout", `{` + originFields + `,"status":"failed","http_status":504,"error":{"type":"timeout_error"}}`, false},
		{"storage failure", `{` + originFields + `,"status":"failed","http_status":502,"error":{"message":"failed to store generated image"}}`, false},
		{"rate limited", `{` + originFields + `,"status":"failed","http_status":429,"error":{"type":"rate_limit_error"}}`, true},
		{"capacity", `{` + originFields + `,"status":"failed","http_status":503,"error":{"code":"no_available_accounts"}}`, true},
		{"billed capacity", `{` + originFields + `,"status":"failed","http_status":503,"error":{"code":"no_available_accounts"},"billing":{"status":"settled"}}`, false},
		{"nested charge", `{` + originFields + `,"status":"failed","http_status":429,"error":{"type":"rate_limit_error","charged":true}}`, false},
		{"contradictory", `{` + originFields + `,"status":"failed","http_status":502,"error":{"code":"no_available_account","message":"read timeout"}}`, false},
		{"error plus result", `{` + originFields + `,"status":"failed","http_status":429,"error":{"type":"rate_limit_error"},"result":{"data":[{}]}}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			o := &originScenario{t: t, postStatus: 202, responses: []string{originProcessing, test.answer}}
			result, err, unknown := testOrigin(t, o, nil, originContext(t), "/v1/images/generations")
			require.Nil(t, result)
			require.Error(t, err)
			var fail *UpstreamFailoverError
			require.Equal(t, test.safe, errors.As(err, &fail))
			require.Equal(t, !test.safe, unknown == "true")
			require.Len(t, o.paths, 2)
		})
	}
}

// Synthetic response timing only. An invoice timestamp is not evidence that
// a real image was downloadable or that a particular request was charged.
func TestOrderedImageNineDelayedOrigins(t *testing.T) {
	for _, sample := range []struct{ ms, delay, status int }{
		{146523, 26777, 200}, {143781, 23918, 200}, {144459, 24703, 200}, {142678, 22808, 200},
		{173601, 48639, 524}, {136093, 11127, 524}, {180341, 55372, 524}, {127833, 2874, 524},
		{1411108, -12, 499},
	} {
		synctest.Test(t, func(t *testing.T) {
			elapsed := time.Duration(sample.ms) * time.Millisecond
			o := &originScenario{t: t, postStatus: sample.status, postLatency: elapsed, responses: []string{`{"data":[{"b64_json":"aGVsbG8="}]}`}}
			if sample.status == 524 {
				o.responses = []string{"Cloudflare 524"}
				o.postLatency -= time.Duration(sample.delay) * time.Millisecond
			}
			result, err, unknown := testOrigin(t, o, func(a *Account) { a.Extra = nil }, originContext(t), "/v1/images/generations")
			require.Equal(t, []string{"POST /provider/v1/images/generations"}, o.paths)
			if sample.status == 200 {
				require.NoError(t, err)
				require.Equal(t, 1, result.ImageCount)
				require.Empty(t, unknown)
			} else {
				require.ErrorIs(t, err, errImageOriginUncertain)
				require.Equal(t, "true", unknown)
			}
		})
		// The queue's default execution deadline is shorter than the
		// task protocol limit. Simulate both without changing either.
		for _, budget := range []time.Duration{20 * time.Minute, 30 * time.Minute} {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithTimeout(originContext(t), budget)
				defer cancel()
				o := &originScenario{t: t, postStatus: 202, responses: []string{originProcessing}, readyAt: start.Add(time.Duration(sample.ms) * time.Millisecond)}
				result, err, unknown := testOrigin(t, o, nil, ctx, "/v1/images/generations")
				if budget == 20*time.Minute && sample.ms == 1411108 {
					require.ErrorIs(t, err, errImageOriginUncertain)
					require.Equal(t, "true", unknown)
					require.Equal(t, budget, time.Since(start))
				} else {
					require.NoError(t, err)
					require.Equal(t, 1, result.ImageCount)
					require.Empty(t, unknown)
				}
				require.Equal(t, "POST /provider/v1/images/generations/async", o.paths[0])
				require.Greater(t, len(o.paths), 1)
				for _, path := range o.paths[1:] {
					require.Equal(t, "GET /provider/v1/images/tasks/"+originID, path)
				}
			})
		}
	}
}

func TestOrderedImageTaskRestartOnlyReadsOriginal(t *testing.T) {
	var saved []*ImageOriginReceipt
	save := func(r *ImageOriginReceipt) error { saved = append(saved, r); return nil }
	ctx, err := WithImageOriginJournal(originContext(t), nil, save)
	require.NoError(t, err)
	o := &originScenario{t: t, postStatus: 202, responses: []string{originProcessing, "{}"}}
	result, err, unknown := testOrigin(t, o, nil, ctx, "/v1/images/generations")
	require.Nil(t, result)
	require.True(t, errors.Is(err, errImageOriginUncertain))
	require.Equal(t, "true", unknown)
	require.Len(t, saved, 2)
	require.Empty(t, saved[0].TaskID)
	require.Equal(t, originID, saved[1].TaskID)
	require.NotContains(t, saved[1].Binding, "sk-test")
	_, err = WithImageOriginJournal(originContext(t), saved[0], save)
	require.Error(t, err)
	resumed, err := WithImageOriginJournal(originContext(t), saved[1], save)
	require.NoError(t, err)
	require.Zero(t, OrderedImageSwitchLimit(resumed, 20))
	for _, bad := range []func(*Account){
		func(a *Account) { a.ID = 32 },
		func(a *Account) { a.Credentials["api_key"] = "different" },
		func(a *Account) { a.Credentials["base_url"] = "https://other.example/v1" },
	} {
		other := &originScenario{t: t}
		_, err, unknown := testOrigin(t, other, bad, resumed, "/v1/images/generations")
		require.ErrorIs(t, err, errImageOriginUncertain)
		require.Equal(t, "true", unknown)
		require.Empty(t, other.paths)
	}
	after := &originScenario{t: t, responses: []string{originDone}}
	result, err, unknown = testOrigin(t, after, func(a *Account) { a.Extra = nil }, resumed, "/v1/images/generations")
	require.NoError(t, err)
	require.Empty(t, unknown)
	require.Equal(t, "submit-identifier", result.RequestID)
	require.Equal(t, []string{"GET /provider/v1/images/tasks/" + originID}, after.paths)
	require.Len(t, saved, 3)
	require.True(t, saved[2].Finalizing)
	_, err = WithImageOriginJournal(originContext(t), saved[2], save)
	require.ErrorIs(t, err, errImageOriginUncertain)
}

func TestOrderedImageLookupBoundaries(t *testing.T) {
	for _, tc := range []struct {
		status int
		reads  int
	}{{401, 1}, {403, 1}, {404, 1}, {410, 1}, {307, 1}, {429, 4}, {503, 4}} {
		synctest.Test(t, func(t *testing.T) {
			o := &originScenario{t: t, postStatus: 202, getStatus: tc.status, responses: []string{originProcessing, "{}", "{}", "{}", "{}"}}
			_, err, unknown := testOrigin(t, o, nil, originContext(t), "/v1/images/generations")
			require.ErrorIs(t, err, errImageOriginUncertain)
			require.Equal(t, "true", unknown)
			require.Len(t, o.paths, 1+tc.reads)
			for _, path := range o.paths[1:] {
				require.Equal(t, "GET /provider/v1/images/tasks/"+originID, path)
			}
		})
	}
	for _, mutate := range []string{"../injection", originID + "?a=secret", originID + "0", "", strings.Repeat("a", 1024)} {
		o := &originScenario{t: t, postStatus: 202, responses: []string{strings.ReplaceAll(originProcessing, originID, mutate)}}
		_, err, unknown := testOrigin(t, o, nil, originContext(t), "/v1/images/generations")
		require.ErrorIs(t, err, errImageOriginUncertain)
		require.Equal(t, "true", unknown)
		require.Len(t, o.paths, 1)
	}
	for _, window := range []time.Duration{8 * time.Second, originPollWindow + time.Minute} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			ctx, cancel := context.WithTimeout(originContext(t), window)
			defer cancel()
			o := &originScenario{t: t, postStatus: 202, responses: []string{originProcessing}, readyAt: start.Add(time.Hour)}
			_, err, unknown := testOrigin(t, o, nil, ctx, "/v1/images/generations")
			require.ErrorIs(t, err, errImageOriginUncertain)
			require.Equal(t, "true", unknown)
			require.LessOrEqual(t, time.Since(start), window)
			require.LessOrEqual(t, time.Since(start), originPollWindow)
			require.LessOrEqual(t, len(o.paths), 122)
		})
	}
}

func TestOrderedImageNoOrderWithoutDurableCheckpoint(t *testing.T) {
	for _, failAt := range []int{1, 2, 3} {
		writes := 0
		ctx, err := WithImageOriginJournal(originContext(t), nil, func(*ImageOriginReceipt) error {
			writes++
			if writes == failAt {
				return errors.New("disk unavailable")
			}
			return nil
		})
		require.NoError(t, err)
		o := &originScenario{t: t, postStatus: 202, responses: []string{originProcessing, originDone}}
		result, err, unknown := testOrigin(t, o, nil, ctx, "/v1/images/generations")
		require.Nil(t, result)
		require.ErrorIs(t, err, errImageOriginUncertain)
		require.Equal(t, "true", unknown)
		require.Len(t, o.paths, failAt-1)
	}
}

type loopbackOrigin struct {
	HTTPUpstream
	server   *httptest.Server
	requests []string
}

func (l *loopbackOrigin) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	l.requests = append(l.requests, r.Method+" "+r.URL.Path)
	req := r.Clone(r.Context())
	req.URL.Host = l.server.Listener.Addr().String()
	return l.server.Client().Do(req)
}

func TestOrderedImageRealTLSInterruptedResponse(t *testing.T) {
	const post = "POST /provider/v1/images/generations/async"
	const path = "/provider/v1/images/tasks/" + originID
	for _, tc := range []struct {
		name, location, raw string
		code                int
		accepted            bool
	}{
		{"relative receipt", path, `{"object":"ima`, 202, true},
		{"same origin", "https://relay.example" + path, "", 202, true},
		{"conflicting receipt", strings.ReplaceAll(path, originID, "imgtask_"+strings.Repeat("d", 32)), originProcessing, 202, false},
		{"wrong host", "https://elsewhere.invalid" + path, "", 202, false},
		{"query", path + "?next=other", "", 202, false},
		{"wrong prefix", "/v1/images/tasks/" + originID, "", 202, false},
		{"no receipt", "", "", 202, false},
		{"ambiguous response", path, "gateway timeout", 524, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					_, _ = io.WriteString(w, originDone)
					return
				}
				w.Header().Set("Location", tc.location)
				if tc.raw != originProcessing {
					w.Header().Set("Content-Length", "512")
				} // interrupted body
				w.WriteHeader(tc.code)
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, tc.raw)
			}))
			defer server.Close()
			client := &loopbackOrigin{server: server}
			result, err, unknown := testOrigin(t, client, nil, originContext(t), "/v1/images/generations")
			if !tc.accepted {
				require.ErrorIs(t, err, errImageOriginUncertain)
				require.Equal(t, "true", unknown)
				require.Equal(t, []string{post}, client.requests)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, result.ImageCount)
			require.Empty(t, unknown)
			require.Equal(t, []string{post, "GET " + path}, client.requests)
		})
	}
}

// Reproduce a paid POST whose HTTP 200 headers arrive long before the image.
type slowOriginDelivery struct{ *originScenario }

func (o slowOriginDelivery) Do(r *http.Request, proxy string, id int64, limit int) (*http.Response, error) {
	resp, err := o.originScenario.Do(r, proxy, id, limit)
	if err != nil {
		return nil, err
	}
	reader, writer := io.Pipe()
	body := resp.Body
	resp.Body = reader
	go func() {
		defer body.Close()
		defer writer.Close()
		time.Sleep(orderedImageDeliveryBudget + time.Second)
		_, _ = io.Copy(writer, body)
	}()
	return resp, nil
}

func TestOrderedImageJournalHoldsLateDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checkpoints []*ImageOriginReceipt
		ctx, err := WithImageOriginJournal(originContext(t), nil, func(item *ImageOriginReceipt) error {
			checkpoints = append(checkpoints, item)
			return nil
		})
		require.NoError(t, err)
		upstream := slowOriginDelivery{&originScenario{t: t, postStatus: 200, responses: []string{`{"data":[{"b64_json":"aGVsbG8="}]}`}}}
		result, err, unknown := testOrigin(t, upstream, func(a *Account) { a.Extra = nil }, ctx, "/v1/images/generations")
		require.Nil(t, result)
		require.ErrorIs(t, err, errImageOriginUncertain)
		require.Equal(t, "true", unknown)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Len(t, checkpoints, 1, "a possible charge must not clear the no-replay checkpoint")
		require.NotNil(t, checkpoints[0])
		require.False(t, checkpoints[0].CanResume())
		require.Len(t, upstream.paths, 1)
		require.ErrorIs(t, upstream.readCtx.Err(), context.Canceled)
	})
}

func TestPrivateImageRejectionOrUncertain(t *testing.T) {
	for _, test := range []struct {
		name, body string
		switchable bool
	}{
		{"capacity", `{"error":{"code":"no_available_accounts","message":"No channels"}}`, true},
		{"unclassified", `Bad Gateway`, false},
		{"timeout", `{"error":{"code":"no_available_account","message":"read timeout"}}`, false},
		{"charged", `{"billing":{"status":"settled"},"error":{"code":"no_available_account"}}`, false},
		{"accepted", `{"accepted":true,"error":{"code":"no_available_account"}}`, false},
		{"policy", `{"error":{"code":"content_policy_violation"}}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			o := &originScenario{t: t, postStatus: 502, responses: []string{test.body}}
			_, err, _ := testOrigin(t, o, func(a *Account) { a.Extra = nil }, originContext(t), "/v1/images/generations")
			require.Error(t, err)
			var switchErr *UpstreamFailoverError
			require.Equal(t, test.switchable, errors.As(err, &switchErr))
			require.Len(t, o.paths, 1)
		})
	}
}

func TestOrderedImageCapacitySwitchEvidence(t *testing.T) {
	for _, tt := range []struct {
		status     int
		body       string
		switchable bool
	}{
		{400, `{"error":{"code":"api_error","message":"当前系统过载，如果高密集排队，请稍后重试"}}`, true},
		{400, `{"error":{"code":"no_available_accounts"}}`, true},
		{503, `{"error":{"type":"overloaded_error","message":"Server is overloaded"}}`, true},
		{400, `{"error":{"code":"invalid_request","message":"invalid prompt"}}`, false},
		{400, `{"error":{"code":"no_available_accounts","message":"违反内容政策"}}`, false},
		{503, `{"usage":{"total_tokens":4},"error":{"code":"no_available_accounts"}}`, false},
		{503, `{"job_id":"x","error":{"code":"no_available_accounts"}}`, false},
		{503, `{"error":{"code":"no_available_accounts","message":"timeout"}}`, false},
		{524, `{"error":{"code":"no_available_accounts"}}`, false},
	} {
		o := &originScenario{t: t, postStatus: tt.status, responses: []string{tt.body}}
		_, err, _ := testOrigin(t, o, func(a *Account) { a.Extra = nil }, originContext(t), "/v1/images/generations")
		var fail *UpstreamFailoverError
		require.Equal(t, tt.switchable, errors.As(err, &fail), tt.body)
		require.Len(t, o.paths, 1)
	}
}

func TestImageRepairRouting(t *testing.T) {
	h := imageCircuits{state: map[imagePoolKey]imageCircuit{}}
	model := "gpt-image-2"
	history := []ImageVisit{{Account: 1, Host: "old.example"}}
	accounts := []Account{}
	for i, host := range []string{"old.example", "old.example", "new.example", "unknown.example"} {
		accounts = append(accounts, Account{ID: int64(i + 1), Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://" + host}})
	}
	ids := []int64{1, 2, 3, 4}
	pick := func(skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		for i := range accounts {
			if _, ok := skip[accounts[i].ID]; !ok {
				require.Equal(t, int64(3), accounts[i].ID)
				return &AccountSelectionResult{Account: &accounts[i], Acquired: true}, OpenAIAccountScheduleDecision{}, nil
			}
		}
		t.Fatal("no candidate")
		return nil, OpenAIAccountScheduleDecision{}, ErrNoAvailableAccounts
	}
	ctx := WithImageHistory(t.Context(), history, 3)
	_, _, err := h.selectOrdered(ctx, ids, accounts, model, nil, pick)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	k := imagePoolKey{3, model}
	h.state[k] = imageCircuit{goodAccount: 3, lastGood: time.Now()}
	selected, _, err := h.selectOrdered(ctx, ids, accounts, model, nil, pick)
	require.NoError(t, err)
	require.Equal(t, int64(3), selected.Account.ID)
	selected.ReleaseImagePermit()
	h.state[k] = imageCircuit{goodAccount: 3, lastGood: time.Now(), imageGate: imageGate{Until: time.Now().Add(-time.Minute)}}
	_, _, err = h.selectOrdered(ctx, ids, accounts, model, nil, pick)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	h.state[k] = imageCircuit{}
	selected, _, err = h.selectOrdered(WithImageHistory(t.Context(), history, 0), ids, accounts, model, nil, pick)
	require.NoError(t, err)
	selected.ReleaseImagePermit()
}

type edgeTimeoutUpstream struct {
	HTTPUpstream
	headers http.Header
	body    string
	calls   int
}

func (o *edgeTimeoutUpstream) Do(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	o.calls++
	return &http.Response{StatusCode: 524, Header: o.headers, Body: io.NopCloser(strings.NewReader(o.body))}, nil
}
func TestOrderedEdge524(t *testing.T) {
	for _, tc := range []struct {
		name, body, header string
		want               bool
	}{
		{"edge text", "error code: 524\n", "", true},
		{"edge label", "Cloudflare 524", "", true},
		{"old response", "timeout", "", true},
		{"html", "<!DOCTYPE html><title>524: A timeout occurred</title>", "", true},
		{"no ray", "error code: 524", "no-ray", false},
		{"ambiguous html", "<html>524: A timeout occurred. content_policy_violation</html>", "", false},
		{"receipt in HTML", "<html>524: A timeout occurred. imgtask_abc</html>", "", false},
		{"nested edge", `{"error":{"message":"error code: 524"}}`, "", true},
		{"nested billed", `{"error":{"message":"error code: 524","id":"other"}}`, "", false},
		{"receipt", "timeout", "X-Request-Id", false},
		{"ledger", "error code: 524", "X-OneAPI-Request-ID", false},
		{"task header", "timeout", "X-Task-ID", false},
		{"location", "timeout", "Location", false},
		{"charged", `{"error":{"message":"error code: 524"},"charged":true}`, "", false},
		{"policy", `{"error":{"code":"content_policy_violation"}}`, "", false},
		{"plain JSON", `{"error":"error code: 524"}`, "", true},
		{"wrong JSON", `{"error":"error code: 524","billing":1}`, "", false},
		{"ambiguous", "no_available_accounts", "", false},
		{"foreign id", `{"task_id":"unknown","message":"timeout"}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.header != "no-ray" {
				h.Set("CF-Ray", "1234567890abcdef-SJC")
			}
			if tc.header != "" && tc.header != "no-ray" {
				h.Set(tc.header, "11111111-1111-1111-1111-111111111111")
			}
			o := &edgeTimeoutUpstream{headers: h, body: tc.body}
			var saved *ImageOriginReceipt
			ctx, err := WithImageOriginJournal(originContext(t), nil, func(r *ImageOriginReceipt) error { saved = r; return nil })
			require.NoError(t, err)
			_, err, unknown := testOrigin(t, o, func(a *Account) { a.Extra = nil }, ctx, "/v1/images/generations")
			require.Error(t, err)
			if tc.name == "policy" {
				require.Empty(t, unknown)
			} else {
				require.Equal(t, "true", unknown)
			}
			require.Equal(t, 1, o.calls)
			require.Equal(t, tc.want, saved != nil && saved.ReviewOnly)
			require.False(t, saved != nil && saved.NoReceiptTimeout)
		})
	}
}

func TestImage524RejectsAmbiguousTrace(t *testing.T) {
	for _, trace := range [][]string{
		{"imgjob_abc"}, {"trace", "imgtask_abc"}, {"trace, 11111111-1111-1111-1111-111111111111"},
	} {
		require.False(t, reviewableImage524(http.Header{"X-Request-Id": trace}, []byte("timeout")))
	}
}

func TestImageTransportFailure(t *testing.T) {
	imageTransportFailure := func(code int, h http.Header, raw []byte) bool {
		auto, _ := imageTransportDisposition(code, h, raw)
		return auto
	}
	h := http.Header{}
	h.Set("X-Request-ID", "11111111-1111-1111-1111-111111111111")
	auto, review := imageTransportDisposition(434, h, nil)
	require.False(t, auto)
	require.True(t, review)
	_, review = imageTransportDisposition(434, nil, nil)
	require.False(t, review)
	require.False(t, imageTransportFailure(434, h, []byte(`{"error":{"message":"Upstream request failed","type":"upstream_error","code":"server_error"}}`)))
	for _, msg := range []string{`{"error":{"message":"bad gateway","type":"content_policy_violation"}}`, `{"error":{"message":"bad gateway","type":"server_error","type":"server_error"}}`, `{"message":"bad gateway","error":"bad gateway"}`, `{"message":"bad gateway"}{}`} {
		auto, review := imageTransportDisposition(434, h, []byte(msg))
		require.False(t, auto || review)
	}
	for _, code := range []int{434, 408, 502, 504, 599} {
		require.False(t, imageTransportFailure(code, h, []byte("Upstream request failed")))
		require.True(t, imageTransportFailure(code, h, []byte("Connection reset by peer")))
		require.True(t, imageTransportFailure(code, nil, []byte(`{"error":{"message":"Gateway Timeout"}}`)))
	}
	for _, code := range []int{200, 202, 302, 400, 401, 403, 404, 409, 422, 429, 524, 600} {
		require.False(t, imageTransportFailure(code, h, []byte("bad gateway")))
	}
	for _, body := range []string{"", "unknown", "bad gateway, policy violation", "no available accounts",
		`{"error":"bad gateway","charged":true}`, `{"error":"bad gateway","usage":1}`,
		`{"error":"bad gateway","task_id":"imgtask_123"}`, `{"error":"bad gateway","data":[{}]}`,
		`{"error":"content_policy_violation","error":"bad gateway"}`, `{"error":{"message":"bad gateway","code":"blocked"}}`} {
		require.False(t, imageTransportFailure(434, h, []byte(body)), body)
	}
	for _, header := range []string{"X-Job-Id", "X-Task-ID", "Location", "X-Billing-ID", "X-Request-ID", "X-OneAPI-Request-ID", "X-Usage"} {
		conflict := h.Clone()
		conflict.Add(header, "other")
		require.False(t, imageTransportFailure(502, conflict, []byte("bad gateway")), header)
	}
}

func TestGatewayRecoveryEvidence(t *testing.T) {
	for _, s := range []int{502, 503, 520} {
		a, review := imageTransportDisposition(s, nil, []byte(`{"error":{"type":"upstream_error","message":"Service unavailable","code":"service_unavailable"}}`))
		require.False(t, a || review)
	}
	for _, s := range []int{502, 503, 504, 520} {
		for _, body := range []string{"", "Upstream service temporarily unavailable", "Bad gateway", "upstream request failed"} {
			a, review := imageTransportDisposition(s, nil, []byte(body))
			require.False(t, a)
			require.True(t, review)
		}
		for _, body := range []string{"not allowed", "access forbidden", "content_policy_violation", `{"error":"bad gateway","charged":true}`, "unknown", "<html>Gateway Timeout: charged</html>"} {
			a, _ := imageTransportDisposition(s, nil, []byte(body))
			require.False(t, a)
		}
		for _, k := range []string{"X-Usage", "X-Billing-ID", "X-Job-ID", "X-Task-Id", "Location", "X-Charged", "X-Image-URL", "X-Request-Cost"} {
			h := http.Header{}
			h.Set(k, "value")
			a, _ := imageTransportDisposition(s, h, nil)
			require.False(t, a)
		}
	}
}

func TestEdge524ManualReviewNeverTreatsAtypicalResponseAsFree(t *testing.T) {
	const unknown = `{"type":"https://developers.cloudflare.com/support/troubleshooting/http-status-codes/cloudflare-5xx-errors/error-524/","title":"A timeout occurred","status":524,"detail":"The origin web server timed out responding to this request."}`
	for _, tc := range []struct {
		name, body, header string
		review             bool
	}{
		{"problem json padded", unknown + strings.Repeat(" ", 919-len(unknown)), "", true},
		{"unfamiliar gateway", `{"error":{"message":"gateway timeout","type":"gateway_error"}}`, "", true},
		{"no ray", unknown, "no-ray", false},
		{"header charge", "timeout", "X-Charged", false},
		{"header cost", "timeout", "X-Request-Cost", false},
		{"operation", unknown, "Operation-Location", false},
		{"unknown body", strings.Repeat("x", 919), "", false},
		{"policy", `{"title":"A timeout occurred","status":524,"detail":"content policy"}`, "", false},
		{"billed", `{"title":"A timeout occurred","status":524,"charged":true}`, "", false},
		{"duplicate", `{"title":"receipt","title":"A timeout occurred","status":524}`, "", false},
		{"job", `{"title":"A timeout occurred","status":524,"id":"imgtask_known"}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.header != "no-ray" {
				h.Set("CF-Ray", "1234567890abcdef-SJC")
			}
			if tc.header != "" && tc.header != "no-ray" {
				h.Set(tc.header, "1")
			}
			up := &edgeTimeoutUpstream{headers: h, body: tc.body}
			var saved *ImageOriginReceipt
			ctx, err := WithImageOriginJournal(originContext(t), nil, func(r *ImageOriginReceipt) error { saved = r; return nil })
			require.NoError(t, err)
			_, err, _ = testOrigin(t, up, func(a *Account) { a.Extra = nil }, ctx, "/v1/images/generations")
			require.Error(t, err)
			require.Equal(t, 1, up.calls)
			require.Equal(t, tc.review, saved != nil && saved.ReviewOnly)
			require.False(t, saved != nil && (saved.NoReceiptTimeout || saved.TransportFailure))
		})
	}
}
