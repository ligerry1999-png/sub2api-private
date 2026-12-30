//go:build unit

package handler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type openAIImagesFailoverAccountRepo struct {
	service.AccountRepository
	accounts []service.Account
}

func (r openAIImagesFailoverAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	for i := range r.accounts {
		if r.accounts[i].ID == id {
			account := r.accounts[i]
			return &account, nil
		}
	}
	return nil, service.ErrNoAvailableAccounts
}

func (r openAIImagesFailoverAccountRepo) ListSchedulableByGroupIDAndPlatform(_ context.Context, _ int64, platform string) ([]service.Account, error) {
	return r.accountsForPlatform(platform), nil
}

func (r openAIImagesFailoverAccountRepo) ListSchedulableByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	return r.accountsForPlatform(platform), nil
}

func (r openAIImagesFailoverAccountRepo) ListSchedulableUngroupedByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	return r.accountsForPlatform(platform), nil
}

func (r openAIImagesFailoverAccountRepo) accountsForPlatform(platform string) []service.Account {
	out := make([]service.Account, 0, len(r.accounts))
	for _, account := range r.accounts {
		if account.Platform == platform {
			out = append(out, account)
		}
	}
	return out
}

type openAIImagesFailoverHTTPUpstream struct {
	service.HTTPUpstream
	mu         sync.Mutex
	accountIDs []int64
	jsonBody   string
	respond    func(int64) (*http.Response, error)
}

func (u *openAIImagesFailoverHTTPUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	jsonBody := u.jsonBody
	u.mu.Unlock()
	if u.respond != nil {
		return u.respond(accountID)
	}
	if jsonBody != "" {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(jsonBody)),
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
			"X-Request-Id": []string{"req_img_failover"},
		},
		Body: io.NopCloser(bytes.NewBufferString(
			"data: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"code\":\"server_error\",\"message\":\"image backend unavailable\"}}\n\n",
		)),
	}, nil
}

func TestOpenAIGatewayHandlerImages_EmptyResultSwitchesOnlyOnce(t *testing.T) {
	checkImageSwitch(t, nil, []int64{1, 2})
}
func TestOpenAIGatewayHandlerImages_PrivateOrdered(t *testing.T) {
	checkImageSwitch(t, map[string][]int64{"gpt-image-1": {3, 1}}, []int64{3, 1})
}
func checkImageSwitch(t *testing.T, routes map[string][]int64, want []int64) {
	upstream := &openAIImagesFailoverHTTPUpstream{jsonBody: `{"created":123,"data":[]}`}
	rec, usage := runImageChain(t, routes, []int64{1, 2, 3}, 10, upstream)
	require.Empty(t, usage)
	require.Equal(t, want, upstream.calls())
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Equal(t, "upstream_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
	require.Equal(t, "true", rec.Header().Get(service.OpenAIImagesDeliveryFailureHeader))
}

func runImageChain(t *testing.T, routes map[string][]int64, ids []int64, limit int, upstream *openAIImagesFailoverHTTPUpstream) (*httptest.ResponseRecorder, chan *service.UsageLog) {
	t.Helper()
	return newImageChain(t, routes, ids, limit, upstream)()
}

func newImageChain(t *testing.T, routes map[string][]int64, ids []int64, limit int, upstream *openAIImagesFailoverHTTPUpstream) func() (*httptest.ResponseRecorder, chan *service.UsageLog) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	groupID := int64(3131)
	accounts := make([]service.Account, len(ids))
	for i := range accounts {
		accounts[i] = service.Account{
			ID: ids[i], Name: "image-account", Platform: service.PlatformOpenAI,
			Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
			// These are different stations. Two aliases of the same host
			// now intentionally share an outage within an ordered route.
			Priority: i, Credentials: map[string]any{"api_key": "test-key", "base_url": fmt.Sprintf("https://image-%d.example/v1", ids[i])},
		}
	}
	handler, usage := imageChainTestHandler(t, accounts, limit, upstream, nil)
	requestCtx := logger.IntoContext(context.Background(), zap.NewNop())
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations",
		bytes.NewBufferString(`{"model":"gpt-image-1","prompt":"draw a cat"}`)).WithContext(requestCtx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Image-Result-Delivery", "file_url")
	req.Header.Set("X-Sub2API-Image-Job-ID", "imgjob_empty_result")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID: 99, GroupID: &groupID,
		Group: &service.Group{ID: groupID, AllowImageGeneration: true, ModelRoutingEnabled: routes != nil, ModelRouting: routes},
		User:  &service.User{ID: 100},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100})

	return func() (*httptest.ResponseRecorder, chan *service.UsageLog) {
		handler.Images(c)
		return rec, usage
	}
}

func imageChainTestHandler(t *testing.T, accounts []service.Account, limit int, upstream service.HTTPUpstream, slots *service.ConcurrencyService) (*OpenAIGatewayHandler, chan *service.UsageLog) {
	t.Helper()
	usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 8)}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Pricing.DataDir = t.TempDir()
	gatewayService := service.NewOpenAIGatewayService(
		openAIImagesFailoverAccountRepo{accounts: accounts},
		usage, nil, nil, nil, nil, nil, cfg,
		nil, slots, service.NewBillingService(cfg, nil), nil, nil, upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
	)
	billingService := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingService.Stop)
	if slots == nil {
		slots = service.NewConcurrencyService(nil)
	}
	handler := NewOpenAIGatewayHandler(
		gatewayService, slots, billingService,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil, nil, nil, nil, cfg,
	)
	handler.maxAccountSwitches = limit

	return handler, usage.created
}

func TestOpenAIGatewayHandlerImages_OrderedChain(t *testing.T) {
	for _, tt := range []struct {
		name             string
		ids, route, want []int64
		limit            int
		success, policy  int64
	}{
		{"fourth delivers", []int64{401, 402, 403, 404}, []int64{404, 403, 402, 401}, []int64{404, 403, 402, 401}, 10, 401, 0},
		{"third stops", []int64{411, 412, 413, 414}, []int64{413, 413, 412, 411, 414}, []int64{413, 412, 411}, 10, 411, 0},
		{"unavailable and exhausted", []int64{421, 422, 423, 424}, []int64{422, 499, 423, 422, 0, 424}, []int64{422, 423, 424}, 10, 0, 0},
		{"global budget", []int64{431, 432, 433, 434}, []int64{433, 434, 432, 431}, []int64{433, 434, 432}, 2, 0, 0},
		{"safety stops", []int64{441, 442, 443}, []int64{443, 442, 441}, []int64{443, 442}, 10, 441, 442},
		{"one only", []int64{451, 452}, []int64{451}, []int64{451}, 10, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &openAIImagesFailoverHTTPUpstream{respond: func(id int64) (*http.Response, error) {
				status := http.StatusOK
				body := `{"created":123,"data":[]}`
				switch id {
				case tt.success:
					body = `{"created":123,"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2XkAAAAASUVORK5CYII="}]}`
				case tt.policy:
					status = 502
					body = `{"error":{"code":"content_policy_violation","message":"content policy violation"}}`
				case 413:
					status = http.StatusTooManyRequests
					body = `{"error":{"message":"rate limit exceeded"}}`
				case 412:
					status = http.StatusBadGateway
					body = `{"error":{"message":"upstream unavailable"}}`
				case 403:
					// Only an unsuccessful dial proves that no image POST reached the origin.
					return nil, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
				case 402:
					body = `{"error":{"code":"service_unavailable"}}`
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewBufferString(body))}, nil
			}}
			rec, usage := runImageChain(t, map[string][]int64{"gpt-image-1": tt.route}, tt.ids, tt.limit, upstream)
			require.Equal(t, tt.want, upstream.calls())
			if tt.policy > 0 {
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Empty(t, usage)
			} else if tt.success > 0 {
				require.Equal(t, http.StatusOK, rec.Code)
				require.NotEmpty(t, gjson.GetBytes(rec.Body.Bytes(), "data.0.url").String())
				require.Len(t, usage, 1)
				require.Equal(t, tt.success, (<-usage).AccountID)
			} else {
				require.Equal(t, http.StatusBadGateway, rec.Code)
				require.Equal(t, "true", rec.Header().Get(service.OpenAIImagesOutcomeUnknownHeader))
				require.Empty(t, usage)
				return
			}
			require.Empty(t, rec.Header().Get(service.OpenAIImagesDeliveryFailureHeader))
			require.Empty(t, rec.Header().Get(service.OpenAIImagesOutcomeUnknownHeader))
		})
	}
}

func (u *openAIImagesFailoverHTTPUpstream) calls() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...)
}

func TestOpenAIGatewayHandlerImages_ServerErrorFailsOverAndReturnsClearErrorWhenExhausted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(3130)
	accounts := []service.Account{
		{
			ID:          1,
			Name:        "image-account-1",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 0,
			Priority:    0,
			Credentials: map[string]any{"access_token": "token-1"},
		},
		{
			ID:          2,
			Name:        "image-account-2",
			Platform:    service.PlatformOpenAI,
			Type:        service.AccountTypeOAuth,
			Status:      service.StatusActive,
			Schedulable: true,
			Concurrency: 0,
			Priority:    1,
			Credentials: map[string]any{"access_token": "token-2"},
		},
	}
	accountRepo := openAIImagesFailoverAccountRepo{accounts: accounts}
	upstream := &openAIImagesFailoverHTTPUpstream{}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	gatewayService := service.NewOpenAIGatewayService(
		accountRepo,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		cfg,
		nil,
		nil,
		nil,
		nil,
		nil,
		upstream,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
	)
	billingService := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingService.Stop)
	concurrencyService := service.NewConcurrencyService(nil)
	handler := NewOpenAIGatewayHandler(
		gatewayService,
		concurrencyService,
		billingService,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg),
		nil,
		nil,
		nil,
		nil,
		cfg,
	)
	handler.maxAccountSwitches = 10

	body := []byte(`{"model":"gpt-image-1","prompt":"draw a cat","quality":"high","size":"1536x1024"}`)
	core, observedLogs := observer.New(zap.DebugLevel)
	requestCtx := logger.IntoContext(context.Background(), zap.New(core))
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(body)).WithContext(requestCtx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		ID:      99,
		GroupID: &groupID,
		Group: &service.Group{
			ID:                   groupID,
			AllowImageGeneration: true,
		},
		User: &service.User{ID: 100},
	})
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100, Concurrency: 0})

	handler.Images(c)

	accountSelectingLogs := observedLogs.FilterMessage("openai.images.account_selecting").All()
	require.NotEmpty(t, accountSelectingLogs)
	loggedFields := make(map[string]string)
	for _, field := range accountSelectingLogs[0].Context {
		loggedFields[field.Key] = field.String
	}
	require.Equal(t, "high", loggedFields["img_quality"])
	require.Equal(t, "1536x1024", loggedFields["img_size"])
	require.NotContains(t, loggedFields, "prompt")

	require.Equal(t, []int64{1, 2}, upstream.calls())
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Equal(t, "upstream_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
	require.Equal(t, "Upstream service temporarily unavailable", gjson.GetBytes(rec.Body.Bytes(), "error.message").String())

	rawEvents, ok := c.Get(service.OpsUpstreamErrorsKey)
	require.True(t, ok)
	events, ok := rawEvents.([]*service.OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 2)
	require.Equal(t, "failover", events[0].Kind)
	require.Equal(t, "failover", events[1].Kind)
}
