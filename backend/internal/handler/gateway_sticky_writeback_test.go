//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type stickyWritebackContextKey struct{}

type stickyWritebackCall struct {
	err      error
	groupID  int64
	account  int64
	session  string
	ttl      time.Duration
	value    any
	deadline time.Time
}

type stickyWritebackCache struct {
	service.GatewayCache
	accountID        int64
	primaryGroupID   int64
	primaryAccountID int64
	// readErr is returned by the first lookup only, then cleared: the binding
	// lookup at request start fails while later reads see the key again.
	readErr  error
	finished bool
	calls    []stickyWritebackCall
	lookups  []int64
	revision string
	reserved int
}

func (s *stickyWritebackCache) GetSessionAccountID(_ context.Context, groupID int64, _ string) (int64, error) {
	if s.primaryGroupID > 0 && groupID == s.primaryGroupID {
		return s.primaryAccountID, nil
	}
	s.lookups = append(s.lookups, s.accountID)
	if s.readErr != nil {
		err := s.readErr
		s.readErr = nil
		return 0, err
	}
	return s.accountID, nil
}

func (s *stickyWritebackCache) record(ctx context.Context, groupID int64, session string, account int64, ttl time.Duration) {
	deadline, _ := ctx.Deadline()
	s.calls = append(s.calls, stickyWritebackCall{
		err: ctx.Err(), groupID: groupID, account: account, session: session, ttl: ttl,
		value: ctx.Value(stickyWritebackContextKey{}), deadline: deadline,
	})
}

func (s *stickyWritebackCache) SetSessionAccountID(ctx context.Context, groupID int64, session string, account int64, ttl time.Duration) error {
	if s.finished {
		s.record(ctx, groupID, session, account, ttl)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.primaryGroupID > 0 && groupID == s.primaryGroupID {
		s.primaryAccountID = account
		return nil
	}
	s.accountID = account
	s.revision = ""
	return nil
}

func (s *stickyWritebackCache) ReserveSessionAccountID(ctx context.Context, _ int64, _ string, accountID int64, _ time.Duration, createIfMissing bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.accountID != 0 || !createIfMissing {
		return "", nil
	}
	s.accountID = accountID
	s.reserved++
	s.revision = fmt.Sprintf("attempt-%d", s.reserved)
	return s.revision, nil
}

func (s *stickyWritebackCache) CompareAndDeleteSessionAccountID(ctx context.Context, _ int64, _ string, accountID int64, revision string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.accountID != accountID || s.revision != revision {
		return false, nil
	}
	s.accountID, s.revision = 0, ""
	return true, nil
}

// CompareAndBindSessionAccountID mirrors the production Redis comparison.
func (s *stickyWritebackCache) CompareAndBindSessionAccountID(ctx context.Context, groupID int64, session string, account int64, ttl time.Duration, replaceable ...int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.accountID != 0 && s.accountID != account && !slices.Contains(replaceable, s.accountID) {
		return false, nil
	}
	return true, s.SetSessionAccountID(ctx, groupID, session, account, ttl)
}

func (s *stickyWritebackCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}

func (s *stickyWritebackCache) DeleteSessionAccountID(context.Context, int64, string) error {
	s.accountID = 0
	return nil
}

type stickyWritebackBody struct {
	io.Reader
	start  func()
	finish func()
}

func (b *stickyWritebackBody) Read(p []byte) (int, error) {
	if b.start != nil {
		b.start()
		b.start = nil
	}
	return b.Reader.Read(p)
}

func (b *stickyWritebackBody) Close() error {
	b.finish()
	return nil
}

// stickyWritebackUpstream answers per account with a freshly built response, so
// a failover row can fail on the first account and serve on the second.
type stickyWritebackUpstream struct {
	service.HTTPUpstream
	responses map[int64]func() *http.Response
	seen      []int64
}

func (u *stickyWritebackUpstream) Do(req *http.Request, proxyURL string, accountID int64, concurrency int) (*http.Response, error) {
	return u.DoWithTLS(req, proxyURL, accountID, concurrency, nil)
}

func (u *stickyWritebackUpstream) DoWithTLS(_ *http.Request, _ string, accountID int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	u.seen = append(u.seen, accountID)
	build, ok := u.responses[accountID]
	if !ok {
		return nil, fmt.Errorf("no upstream response for account %d", accountID)
	}
	return build(), nil
}

type stickyFallbackSchedulerCache struct {
	fakeSchedulerCache
}

func (s *stickyFallbackSchedulerCache) GetSnapshot(_ context.Context, bucket service.SchedulerBucket) ([]*service.Account, bool, error) {
	var accounts []*service.Account
	for _, account := range s.accounts {
		if account.Platform == bucket.Platform {
			accounts = append(accounts, account)
		}
	}
	return accounts, true, nil
}

func TestGatewayMessagesStickyWritebackInFallbackGroup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fallback := &service.Group{
		ID: 9430, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive,
		RateMultiplier: 1, SubscriptionType: service.SubscriptionTypeStandard,
		ProfitControlEnabled: true, ProfitMinMargin: 0.5,
	}
	primary := &service.Group{
		ID: 9400, Hydrated: true, Platform: service.PlatformAntigravity, Status: service.StatusActive,
		RateMultiplier: 1, SubscriptionType: service.SubscriptionTypeStandard, FallbackGroupIDOnInvalidRequest: &fallback.ID,
	}
	rate := 0.1
	first := &service.Account{
		ID: 9401, Platform: service.PlatformAntigravity, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1, RateMultiplier: &rate,
		Credentials:   map[string]any{"access_token": "test-token", "project_id": "test-project"},
		AccountGroups: []service.AccountGroup{{AccountID: 9401, GroupID: primary.ID}},
	}
	second := &service.Account{
		ID: 9431, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1, RateMultiplier: &rate,
		Credentials:   map[string]any{"api_key": "test-key"},
		Extra:         map[string]any{"anthropic_passthrough": true},
		AccountGroups: []service.AccountGroup{{AccountID: 9431, GroupID: fallback.ID}},
	}
	cache := &stickyWritebackCache{primaryGroupID: primary.ID, primaryAccountID: first.ID}
	upstream := &stickyWritebackUpstream{responses: map[int64]func() *http.Response{
		first.ID: func() *http.Response {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Prompt is too long"}}`)),
			}
		},
		second.ID: func() *http.Response {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: &stickyWritebackBody{
					Reader: strings.NewReader(`{"id":"msg_fallback","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`),
					finish: func() { cache.finished = true },
				},
			}
		},
	}}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	groups := &fakeGroupRepo{group: fallback}
	schedulerCache := &stickyFallbackSchedulerCache{fakeSchedulerCache{accounts: []*service.Account{first, second}}}
	snapshot := service.NewSchedulerSnapshotService(schedulerCache, nil, nil, groups, nil)
	gateway := service.NewGatewayService(
		nil, groups, nil, nil, nil, nil, nil, cache, cfg,
		snapshot, nil, service.NewBillingService(cfg, nil), nil, nil, nil, upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)
	h := &GatewayHandler{
		gatewayService: gateway, billingCacheService: billingCache, cfg: cfg, maxAccountSwitches: 1,
		antigravityGatewayService: service.NewAntigravityGatewayService(nil, cache, snapshot, &service.AntigravityTokenProvider{}, nil, upstream, nil, nil),
		concurrencyHelper:         NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0),
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx := context.WithValue(context.Background(), ctxkey.Group, primary)
	body := `{"model":"claude-opus-4-6","max_tokens":16,"messages":[{"role":"user","content":"sticky fallback"}]}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(ctx)
	c.Request.Header.Set("Content-Type", "application/json")
	key := &service.APIKey{ID: 9402, UserID: 9403, GroupID: &primary.ID, Group: primary, User: &service.User{ID: 9403, Balance: 100}}
	c.Set(string(middleware.ContextKeyAPIKey), key)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9403})

	h.Messages(c)

	require.Equal(t, []int64{first.ID, second.ID}, upstream.seen)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, first.ID, cache.primaryAccountID)
	require.Equal(t, second.ID, cache.accountID)
	require.Len(t, cache.calls, 1)
	require.Equal(t, fallback.ID, cache.calls[0].groupID)
}

func TestGatewayAntigravityBufferedSuccessCancelsEmptyStreamCleanup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		path  string
		body  string
		serve func(*GatewayHandler, *gin.Context)
	}{
		{"/v1/responses", `{"model":"claude-opus-4-6","input":"same session","stream":false}`, (*GatewayHandler).Responses},
		{"/v1/chat/completions", `{"model":"claude-opus-4-6","messages":[{"role":"user","content":"same session"}],"stream":false}`, (*GatewayHandler).ChatCompletions},
	} {
		t.Run(tc.path, func(t *testing.T) {
			ctx := t.Context()
			group := &service.Group{ID: 9400, Hydrated: true, Platform: service.PlatformAntigravity,
				Status: service.StatusActive, RateMultiplier: 1, SubscriptionType: service.SubscriptionTypeStandard}
			account := &service.Account{ID: 9401, Platform: service.PlatformAntigravity, Type: service.AccountTypeOAuth,
				Status: service.StatusActive, Schedulable: true, Concurrency: 2,
				Credentials:   map[string]any{"access_token": "test-token", "project_id": "test-project"},
				AccountGroups: []service.AccountGroup{{AccountID: 9401, GroupID: group.ID}}}
			redisTest := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: redisTest.Addr()})
			t.Cleanup(func() { _ = client.Close() })
			cache := repository.NewGatewayCache(client)
			failForward := false
			upstream := &stickyWritebackUpstream{responses: map[int64]func() *http.Response{
				account.ID: func() *http.Response {
					if failForward {
						return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}},
							Body: io.NopCloser(strings.NewReader(`{"error":{"message":"request rejected"}}`))}
					}
					payload := `data: {"response":{"responseId":"resp_buffered","candidates":[{"content":{"parts":[{"text":"served"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":3}}}`
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body: io.NopCloser(strings.NewReader(payload + "\n\n"))}
				},
			}}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			groups := &fakeGroupRepo{group: group}
			snapshot := service.NewSchedulerSnapshotService(&stickyFallbackSchedulerCache{fakeSchedulerCache{accounts: []*service.Account{account}}}, nil, nil, groups, nil)
			gateway := service.NewGatewayService(nil, groups, nil, nil, nil, nil, nil, cache, cfg,
				snapshot, nil, service.NewBillingService(cfg, nil), nil, nil, nil, upstream,
				&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billingCache.Stop)
			handler := &GatewayHandler{
				gatewayService: gateway, billingCacheService: billingCache, cfg: cfg, maxAccountSwitches: 1,
				antigravityGatewayService: service.NewAntigravityGatewayService(nil, cache, snapshot, &service.AntigravityTokenProvider{}, nil, upstream, service.NewSettingService(&ingressRejectSettingRepo{}, cfg), nil),
				concurrencyHelper:         NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0),
			}
			send := func() *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)).
					WithContext(context.WithValue(ctx, ctxkey.Group, group))
				c.Request.Header.Set("Content-Type", "application/json")
				key := &service.APIKey{ID: 9402, UserID: 9403, GroupID: &group.ID, Group: group, User: &service.User{ID: 9403, Balance: 100}}
				c.Set(string(middleware.ContextKeyAPIKey), key)
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9403})
				tc.serve(handler, c)
				return rec
			}
			rec := send()
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "served")
			const prefix = "sticky_session:9400:"
			keys := redisTest.Keys()
			require.Len(t, keys, 1)
			session, ok := strings.CutPrefix(keys[0], prefix)
			require.True(t, ok, "expected session binding, got %v", keys)
			pending := gateway.MarkAntigravityCompatStickyBinding(ctx, &group.ID, session, account.ID)
			require.NotEmpty(t, pending)

			rec = send()
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "served")
			markers, ok := cache.(interface {
				FinishSessionBindingAttempt(context.Context, int64, string, int64, string, bool) (bool, error)
			})
			require.True(t, ok, "test cache must support sticky attempt tracking")
			deleted, err := markers.FinishSessionBindingAttempt(ctx, group.ID, session, account.ID, pending, true)
			require.NoError(t, err)
			require.False(t, deleted)
			bound, err := cache.GetSessionAccountID(ctx, group.ID, session)
			require.NoError(t, err)
			require.Equal(t, account.ID, bound)

			group.ProfitControlEnabled = true
			group.ProfitMinMargin = 0.5
			accountRate := 0.1
			account.RateMultiplier = &accountRate
			require.NoError(t, cache.DeleteSessionAccountID(ctx, group.ID, session))
			messagesAttempt, err := gateway.ReserveStickySessionForForward(ctx, &group.ID, session, account.ID, true)
			require.NoError(t, err)
			require.NotEmpty(t, messagesAttempt)
			failForward = true
			rec = send()
			require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest, rec.Body.String())
			require.Equal(t, account.ID, upstream.seen[len(upstream.seen)-1])
			require.NoError(t, gateway.ReleaseStickySessionReservation(ctx, &group.ID, session, account.ID, messagesAttempt))
			_, err = cache.GetSessionAccountID(ctx, group.ID, session)
			require.ErrorIs(t, err, service.ErrStickySessionNotFound, "two failed forwards must not confirm a provisional binding")
		})
	}
}

func TestGatewayMessagesStickyWritebackAfterForward(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{false, true} {
		name := "buffered"
		if stream {
			name = "streaming"
		}
		for _, tt := range []struct {
			name    string
			bound   int64
			cancel  bool
			fail    bool
			partial bool
			// failover makes account 9401 fail with a 500 and account 9499 serve,
			// mirroring a request that switches accounts mid-flight.
			failover bool
			// Profit-controlled requests publish a provisional binding.
			profitGate         bool
			bufferedAdmission  bool
			boundBeforeRead    int64
			earlyStreamFailure bool
			// readErr fails the binding lookup at request start.
			readErr bool
			during  func(*stickyWritebackCache)
			// rebindOnServe runs during on the serving forward instead of the
			// failing one.
			rebindOnServe bool
			wantSeen      []int64
			// wantWrites counts the terminal writes; reads and admission-time
			// writes made before the forward are not counted.
			wantWrites       int
			wantFinal        int64
			checkFinal       bool
			wantSecondLookup int64
		}{
			{name: "new binding", wantWrites: 1},
			{name: "new binding after disconnect", cancel: true, wantWrites: 1},
			{name: "refresh binding", bound: 9401, wantWrites: 1},
			{name: "refresh after disconnect", bound: 9401, cancel: true, wantWrites: 1},
			{name: "different binding", bound: 9499, cancel: true},
			{name: "forward failed", cancel: true, fail: true},
			{
				name: "profit gate metered partial stream", partial: true, profitGate: true,
				boundBeforeRead: 9401, wantWrites: 1, checkFinal: true, wantFinal: 9401,
			},
			{
				name: "rebound during forward", bound: 9401, checkFinal: true, wantFinal: 9499, wantSecondLookup: 9499,
				during: func(c *stickyWritebackCache) { c.accountID = 9499 },
			},
			{
				name: "bound by another request during forward", checkFinal: true, wantFinal: 9499, wantSecondLookup: 9499,
				during: func(c *stickyWritebackCache) { c.accountID = 9499 },
			},
			{
				name: "deleted during forward", bound: 9401, wantWrites: 1, checkFinal: true, wantFinal: 9401,
				during: func(c *stickyWritebackCache) { c.accountID = 0 },
			},
			{
				name: "rebound away and back during forward", bound: 9401, wantWrites: 1, checkFinal: true, wantFinal: 9401,
				during: func(c *stickyWritebackCache) { c.accountID = 9499; c.accountID = 9401 },
			},
			{
				// Account A fails while the key is missing. The successful
				// forward to account B establishes the binding.
				name: "profit gate missing binding failover", failover: true, profitGate: true,
				wantSeen: []int64{9401, 9499}, wantWrites: 1, checkFinal: true, wantFinal: 9499, wantSecondLookup: 9499,
			},
			{
				name: "buffered admission publishes affinity before response", profitGate: true, bufferedAdmission: true,
				boundBeforeRead: 9401, wantWrites: 1, checkFinal: true, wantFinal: 9401,
			},
			{
				name: "buffered failure drops only its reservation", profitGate: true, bufferedAdmission: true, fail: true,
				boundBeforeRead: 9401, checkFinal: true,
			},
			{
				name: "accepted stream fails before usable content", failover: true, profitGate: true,
				earlyStreamFailure: true, boundBeforeRead: 9401,
				wantSeen: []int64{9401, 9499}, wantWrites: 1, checkFinal: true, wantFinal: 9499, wantSecondLookup: 9499,
			},
			{
				name: "failed stream preserves another request's confirmed affinity", failover: true, profitGate: true,
				earlyStreamFailure: true, boundBeforeRead: 9401,
				wantSeen: []int64{9401, 9499}, checkFinal: true, wantFinal: 9401,
				during: func(c *stickyWritebackCache) { c.revision = "" },
			},
			{
				name: "profit gate failed start lookup failover", failover: true, profitGate: true, readErr: true,
				wantSeen: []int64{9401, 9499}, wantWrites: 1, checkFinal: true, wantFinal: 9499, wantSecondLookup: 9499,
			},
			{
				name: "profit gate bound to the failed account", bound: 9401, failover: true, profitGate: true,
				wantSeen: []int64{9401, 9499}, wantWrites: 0, checkFinal: true, wantFinal: 9401, wantSecondLookup: 9401,
			},
			{
				name: "profit gate old binding expires during failover", bound: 9401, failover: true, profitGate: true, rebindOnServe: true,
				wantSeen: []int64{9401, 9499}, wantWrites: 1, checkFinal: true, wantFinal: 9499,
				during: func(c *stickyWritebackCache) { c.accountID = 0 },
			},
			{
				// Another request rebinds to a third account while the failover
				// already serves B. The terminal write leaves that binding alone.
				name: "profit gate rebound by another request during failover", failover: true, profitGate: true, rebindOnServe: true,
				wantSeen: []int64{9401, 9499}, checkFinal: true, wantFinal: 9455,
				during: func(c *stickyWritebackCache) { c.accountID = 9455 },
			},
			{
				// Without a profit gate the scheduler binds before every forward,
				// so a failed account found in the key was bound by another request
				// and is kept.
				name: "rebound to the failed account during failover", failover: true, rebindOnServe: true,
				wantSeen: []int64{9401, 9499}, checkFinal: true, wantFinal: 9401,
				during: func(c *stickyWritebackCache) { c.accountID = 9401 },
			},
			{
				name: "profit gate rebound to the failed account during failover", failover: true, profitGate: true, rebindOnServe: true,
				wantSeen: []int64{9401, 9499}, checkFinal: true, wantFinal: 9401,
				during: func(c *stickyWritebackCache) { c.accountID = 9401 },
			},
		} {
			if (tt.partial || tt.earlyStreamFailure) && !stream {
				continue
			}
			if tt.bufferedAdmission && stream {
				continue
			}
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				groupID := int64(9400)
				group := &service.Group{
					ID: groupID, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive,
					RateMultiplier: 1, SubscriptionType: service.SubscriptionTypeStandard,
					ProfitControlEnabled: tt.profitGate, ProfitMinMargin: 0.5,
				}
				newAccount := func(id int64, priority int, schedulable bool) *service.Account {
					rate := 0.1
					return &service.Account{
						ID: id, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
						Status: service.StatusActive, Schedulable: schedulable, Concurrency: 1, Priority: priority,
						RateMultiplier: &rate,
						Credentials:    map[string]any{"api_key": "test-key"},
						Extra:          map[string]any{"anthropic_passthrough": true},
						AccountGroups:  []service.AccountGroup{{AccountID: id, GroupID: groupID}},
					}
				}
				account := newAccount(9401, 0, true)
				if tt.earlyStreamFailure {
					delete(account.Extra, "anthropic_passthrough")
				}
				other := newAccount(9499, 1, tt.failover)
				// third is only bound by the other request; it only has to resolve
				// as a known account.
				third := newAccount(9455, 2, true)
				servedID := account.ID
				if tt.failover {
					servedID = other.ID
				}
				wantCalls := 1
				if tt.failover {
					wantCalls = 2
				}
				cache := &stickyWritebackCache{accountID: tt.bound}
				if tt.readErr {
					cache.readErr = fmt.Errorf("sticky cache read failed")
				}
				ctx := context.WithValue(context.Background(), stickyWritebackContextKey{}, "request-scoped value")
				ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
				t.Cleanup(cancel)
				responseBody := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4.5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
				contentType := "application/json"
				if stream {
					responseBody = compatStreamUsagePartialStream
					if !tt.partial {
						responseBody += compatStreamUsageCompletion
					}
					contentType = "text/event-stream"
				}
				status := http.StatusOK
				if tt.fail {
					status = http.StatusBadRequest
					responseBody = `{"type":"error","error":{"type":"invalid_request_error","message":"invalid input"}}`
				}
				duringRan := false
				runDuring := func() {
					if duringRan || tt.during == nil {
						return
					}
					duringRan = true
					tt.during(cache)
				}
				finish := func() {
					// Forward closes its upstream body on return. Bound the concurrent
					// rebind and cancel precisely after that work, before the handler's
					// terminal sticky write.
					cache.finished = true
					runDuring()
					if tt.cancel {
						cancel()
					}
				}
				firstReadBinding := make(chan int64, 1)
				respond := func(status int, contentType, body string, bodyFinish func()) func() *http.Response {
					return func() *http.Response {
						return &http.Response{
							StatusCode: status,
							Header:     http.Header{"Content-Type": []string{contentType}},
							Body: &stickyWritebackBody{
								Reader: strings.NewReader(body), finish: bodyFinish,
								start: func() {
									if tt.boundBeforeRead != 0 {
										select {
										case firstReadBinding <- cache.accountID:
										default:
										}
									}
								},
							},
						}
					}
				}
				responses := map[int64]func() *http.Response{}
				if tt.failover {
					// By default the failing attempt's body closes before the next
					// account is selected, so a rebind there sits inside the
					// failover; rebindOnServe moves it into the serving forward.
					failingFinish := runDuring
					if tt.rebindOnServe {
						failingFinish = func() {}
					}
					responses[account.ID] = respond(http.StatusInternalServerError, "application/json", `{"type":"error","error":{"type":"api_error","message":"upstream boom"}}`, failingFinish)
					if tt.earlyStreamFailure {
						const failureEvent = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"upstream stream failed\"}}\n\n"
						responses[account.ID] = respond(http.StatusOK, "text/event-stream", failureEvent, failingFinish)
					}
					responses[other.ID] = respond(status, contentType, responseBody, finish)
				} else {
					responses[account.ID] = respond(status, contentType, responseBody, finish)
				}
				upstream := &stickyWritebackUpstream{responses: responses}
				cfg := &config.Config{RunMode: config.RunModeSimple}
				snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account, other, third}}, nil, nil, nil, nil)
				gw := service.NewGatewayService(
					nil, &fakeGroupRepo{group: group}, nil, nil, nil, nil, nil, cache, cfg,
					snapshot, nil, service.NewBillingService(cfg, nil), nil, nil, nil, upstream,
					&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
				)
				billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
				t.Cleanup(billingCache.Stop)
				h := &GatewayHandler{
					gatewayService: gw, billingCacheService: billingCache, cfg: cfg, maxAccountSwitches: 1,
					concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0),
				}
				requestBody := `{"model":"claude-sonnet-4.5","max_tokens":16,"stream":false,"messages":[{"role":"user","content":"sticky writeback test"}]}`
				if stream {
					requestBody = strings.Replace(requestBody, `"stream":false`, `"stream":true`, 1)
				}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(requestBody)).WithContext(ctx)
				c.Request.Header.Set("Content-Type", "application/json")
				key := &service.APIKey{ID: 9402, UserID: 9403, GroupID: &groupID, Group: group, User: &service.User{ID: 9403, Balance: 100}}
				c.Set(string(middleware.ContextKeyAPIKey), key)
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9403})

				h.Messages(c)

				if tt.boundBeforeRead != 0 {
					require.Len(t, firstReadBinding, 1)
					require.Equal(t, tt.boundBeforeRead, <-firstReadBinding)
				}
				require.Equal(t, wantCalls, len(upstream.seen))
				if tt.wantSeen != nil {
					require.Equal(t, tt.wantSeen, upstream.seen)
				} else {
					require.Equal(t, servedID, upstream.seen[len(upstream.seen)-1])
				}
				require.True(t, cache.finished)
				require.Equal(t, status, rec.Code)
				if tt.cancel {
					require.ErrorIs(t, ctx.Err(), context.Canceled)
				}
				require.Len(t, cache.calls, tt.wantWrites)
				for _, call := range cache.calls {
					require.NoError(t, call.err, "a completed upstream request must retain its terminal sticky write")
					require.Equal(t, groupID, call.groupID)
					require.Equal(t, servedID, call.account)
					require.NotEmpty(t, call.session)
					require.Positive(t, call.ttl)
					require.Equal(t, "request-scoped value", call.value)
					require.False(t, call.deadline.IsZero(), "the detached cache write must have a deadline")
					require.WithinDuration(t, time.Now(), call.deadline, 5*time.Second)
				}
				if tt.checkFinal {
					require.Equal(t, tt.wantFinal, cache.accountID, "the terminal write must preserve a concurrent binding to a different account")
				}
				if tt.wantSecondLookup != 0 {
					nextLookup := len(cache.lookups)
					rec2 := httptest.NewRecorder()
					c2, _ := gin.CreateTestContext(rec2)
					c2.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(requestBody)).WithContext(context.WithValue(context.Background(), stickyWritebackContextKey{}, "request-scoped value"))
					c2.Request.Header.Set("Content-Type", "application/json")
					c2.Set(string(middleware.ContextKeyAPIKey), key)
					c2.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9403})

					h.Messages(c2)

					require.Equal(t, status, rec2.Code)
					require.Equal(t, tt.wantSecondLookup, cache.lookups[nextLookup], "a later request must observe the terminal binding")
				}
			})
		}
	}
}

type geminiConversationBindings struct {
	service.GatewayCache
	accounts map[string]int64
}

func (b *geminiConversationBindings) GetSessionAccountID(_ context.Context, _ int64, key string) (int64, error) {
	if id := b.accounts[key]; id > 0 {
		return id, nil
	}
	return 0, service.ErrStickySessionNotFound
}

func (b *geminiConversationBindings) SetSessionAccountID(_ context.Context, _ int64, key string, id int64, _ time.Duration) error {
	b.accounts[key] = id
	return nil
}

func (*geminiConversationBindings) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}

func (b *geminiConversationBindings) DeleteSessionAccountID(_ context.Context, _ int64, key string) error {
	delete(b.accounts, key)
	return nil
}

func TestGeminiNativeToolContinuationUsesTheAccountThatAnsweredBeforeRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	group := &service.Group{
		ID: 42, Hydrated: true, Platform: service.PlatformGemini, Status: service.StatusActive,
		RateMultiplier: 1, SubscriptionType: service.SubscriptionTypeStandard,
		ProfitControlEnabled: true, ProfitMinMargin: 0.5,
	}
	firstRate, secondRate := 0.1, 0.1
	account := func(id int64, priority int, rate *float64) *service.Account {
		return &service.Account{
			ID: id, Platform: service.PlatformGemini, Type: service.AccountTypeAPIKey,
			Status: service.StatusActive, Schedulable: true, Concurrency: 1, Priority: priority, RateMultiplier: rate,
			Credentials:   map[string]any{"api_key": "test-key"},
			AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: group.ID}},
		}
	}
	first, second := account(43, 1, &firstRate), account(44, 2, &secondRate)
	groups := &fakeGroupRepo{group: group}
	const signature = "c2Vjb25kLWFjY291bnQ="
	response := func(part string) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[` +
				part + `]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}`)),
		}
	}
	upstream := &stickyWritebackUpstream{responses: map[int64]func() *http.Response{
		first.ID: func() *http.Response { return response(`{"text":"Which city?"}`) },
		second.ID: func() *http.Response {
			return response(`{"functionCall":{"name":"weather","args":{"city":"Paris"}},"thoughtSignature":"` + signature + `"}`)
		},
	}}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	accounts := &cachedBillingAccountRepo{accounts: map[int64]*service.Account{first.ID: first, second.ID: second}}
	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{first, second}}, nil, nil, groups, nil)
	cache := &geminiConversationBindings{accounts: make(map[string]int64)}
	digests := service.NewDigestSessionStore()
	t.Cleanup(digests.Close)
	gateway := service.NewGatewayService(
		accounts, groups, &cachedBillingUsageRepo{}, nil, nil, nil, nil, cache, cfg,
		snapshot, nil, service.NewBillingService(cfg, nil), nil, nil, nil, upstream,
		&service.DeferredService{}, nil, nil, nil, digests, nil, nil, nil, nil, nil, nil, nil,
	)
	billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)
	env := &cachedBillingEnv{
		h: &GatewayHandler{
			cfg: cfg, gatewayService: gateway, billingCacheService: billingCache, maxAccountSwitchesGemini: 1,
			concurrencyHelper:   NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatNone, 0),
			geminiCompatService: service.NewGeminiMessagesCompatService(accounts, nil, nil, nil, nil, nil, upstream, nil, cfg),
		},
		group: group,
		apiKey: &service.APIKey{
			ID: 7, UserID: 3, GroupID: &group.ID, Group: group, Status: service.StatusActive,
			User: &service.User{ID: 3, Concurrency: 10, Balance: 100},
		},
	}
	generate := func(contents string) string {
		t.Helper()
		const action = "/gemini-2.5-pro:generateContent"
		body := `{"contents":[` + contents + `],"tools":[{"functionDeclarations":[{"name":"weather","parameters":{"type":"object"}}]}]}`
		rec := env.serve(http.MethodPost, "/v1beta/models"+action, body,
			gin.Params{{Key: "modelAction", Value: action}}, env.h.GeminiV1BetaModels)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec.Body.String()
	}

	const initial = `{"role":"user","parts":[{"text":"What's the weather?"}]}`
	const followup = initial + `,{"role":"model","parts":[{"text":"Which city?"}]},{"role":"user","parts":[{"text":"Paris"}]}`
	generate(initial)
	firstRate = 1
	require.Contains(t, generate(followup), signature)
	firstRate = 0.1
	generate(followup + `,{"role":"model","parts":[{"functionCall":{"name":"weather","args":{"city":"Paris"}},"thoughtSignature":"` +
		signature + `"}]},{"role":"user","parts":[{"functionResponse":{"name":"weather","response":{"temperature":15}}},{"text":"Continue"}]}`)

	require.Equal(t, []int64{first.ID, second.ID, second.ID}, upstream.seen)
}
