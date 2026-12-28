//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestImageOriginRestartCannotIssueANewOrder(t *testing.T) {
	cfg := durableImageJobTestConfig(t.TempDir(), 10, 1<<20)
	store := newOpenAIImageJobStore(cfg)
	req := durableImageJobTestRequest()
	job := durableImageJobTestJob("imgjob_restart", openAIImageJobStatusPending, time.Now())
	job.RequestHash = openAIImageJobRequestHash(job.Endpoint, req.ContentType, req.Body)
	require.NoError(t, store.createWithRequest(job, req))
	require.True(t, store.markRunning(job.ID, time.Now()))
	current, ok := store.get(job.ID)
	require.True(t, ok)
	journal := store.originWriter(current)
	duplicate := store.originWriter(current)
	attempt := service.ImageOriginReceipt{AccountID: 10, Binding: "test", Started: time.Now().UTC()}
	require.NoError(t, journal(&attempt))
	require.Error(t, duplicate(&attempt), "a concurrent writer must not accept another POST")

	restarted := newOpenAIImageJobStore(cfg)
	recovered, err := restarted.listRecoverable()
	require.NoError(t, err)
	require.Len(t, recovered, 1)
	require.Equal(t, attempt, *recovered[0].Origin)
	require.True(t, restarted.markRunning(job.ID, time.Now()))
	h := &OpenAIGatewayHandler{cfg: cfg, imageJobStore: restarted}
	res := h.forwardImageJob(t.Context(), job.ID, job.Endpoint, req.Body, nil, time.Second)
	require.True(t, res.outcomeUnknown)
	require.ErrorIs(t, res.err, errImageOriginUnavailable)
}

func TestImageOriginInternalHandoffIsBoundToJobAndOwner(t *testing.T) {
	cfg := durableImageJobTestConfig(t.TempDir(), 10, 1<<20)
	store := newOpenAIImageJobStore(cfg)
	req := durableImageJobTestRequest()
	job := durableImageJobTestJob("imgjob_owner", openAIImageJobStatusRunning, time.Now())
	job.RequestHash = openAIImageJobRequestHash(job.Endpoint, req.ContentType, req.Body)
	job.Origin = &service.ImageOriginReceipt{AccountID: 12, Binding: "private-binding", TaskID: "imgtask_" + strings.Repeat("a", 32), Started: time.Now().UTC()}
	require.NoError(t, store.createWithRequest(job, req))
	h := &OpenAIGatewayHandler{cfg: cfg, imageJobStore: store}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, job.Endpoint, nil)
	c.Request.Header.Set("Content-Type", req.ContentType)
	c.Request.Header.Set("X-Sub2API-Image-Job-ID", job.ID)
	ordered := service.WithOrderedImages(context.Background(), &service.Group{ModelRoutingEnabled: true, ModelRouting: map[string][]int64{"gpt-image-2": {9, 12}}}, "gpt-image-2")
	check := func(user, key int64, body []byte, ctx context.Context) error {
		c.Request.Header.Set(imageOriginHeader, store.newOriginTicket(job.ID))
		_, err := h.imageOriginContext(ctx, c, user, key, body)
		return err
	}
	require.Error(t, check(11, 22, req.Body, t.Context()))
	require.Error(t, check(10, 22, req.Body, ordered))
	require.Error(t, check(11, 23, req.Body, ordered))
	require.Error(t, check(11, 22, []byte("wrong"), ordered))
	for _, wrong := range []any{nil, 42, []byte(job.ID), "another-job"} {
		store.originTickets.Store("malformed", wrong)
		c.Request.Header.Set(imageOriginHeader, "malformed")
		_, err := h.imageOriginContext(ordered, c, 11, 22, req.Body)
		require.ErrorIs(t, err, errImageOriginUnavailable)
		_, exists := store.originTickets.Load("malformed")
		require.False(t, exists)
	}
	token := store.newOriginTicket(job.ID)
	c.Request.Header.Set(imageOriginHeader, token)
	pinned, err := h.imageOriginContext(ordered, c, 11, 22, req.Body)
	require.NoError(t, err)
	require.Zero(t, service.OrderedImageSwitchLimit(pinned, 20))
	c.Request.Header.Set(imageOriginHeader, token)
	_, err = h.imageOriginContext(ordered, c, 11, 22, req.Body)
	require.Error(t, err)
	public, err := json.Marshal(h.imageJobPayload(c, job))
	require.NoError(t, err)
	require.NotContains(t, string(public), job.Origin.TaskID)
	require.NotContains(t, string(public), job.Origin.Binding)
}

func TestImageOriginRestartCannotPromoteUnavailableLookupToFailedOrder(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		status                           int
		message                          string
		expired, missingRequest, pending bool
	}{
		{name: "credentials gone", status: 401, message: "api key is no longer available"},
		{name: "gateway unavailable", status: 503, message: "image gateway is unavailable"},
		{name: "cache busy before lookup", status: 503, message: "no available compatible accounts", pending: true},
		{name: "deadline before lookup", status: 503, message: "no available compatible accounts", expired: true},
		{name: "no request file", missingRequest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, q, d, cleanup := newOpenAIImageJobDispatcherTest(t, 1)
			defer cleanup()
			job := enqueueFakeOpenAIImageJob(t, store, q, "imgjob_unverified")
			when := time.Now().UTC()
			if tc.expired {
				when = when.Add(-time.Hour)
			}
			require.NoError(t, store.update(job.ID, func(j *openAIImageJob) {
				j.Origin = &service.ImageOriginReceipt{AccountID: 10, Binding: "stored", TaskID: "imgtask_" + strings.Repeat("c", 32), Started: when}
			}))
			if tc.missingRequest {
				store.deleteRequest(job.ID)
			}
			d.execute = func(_ context.Context, j *openAIImageJob, _ *openAIImageJobRequest) openAIImageJobResult {
				require.False(t, tc.expired || tc.missingRequest)
				require.NotNil(t, j.Origin)
				return openAIImageJobResult{statusCode: tc.status, body: []byte(tc.message)}
			}
			require.NoError(t, d.RunOnce(t.Context()))
			current, ok := store.get(job.ID)
			require.True(t, ok)
			require.NotNil(t, current.Origin)
			if tc.pending {
				require.Equal(t, openAIImageJobStatusPending, current.Status)
				require.Zero(t, current.Attempts)
				return
			}
			require.Equal(t, openAIImageJobStatusFailed, current.Status)
			require.Equal(t, openAIImageJobErrorDelivery, current.ErrorType)
			require.NotNil(t, current.Retryable)
			require.False(t, *current.Retryable)
			requireOpenAIImageJobQueueEmpty(t, q)
		})
	}
}
