//go:build unit

package handler

import (
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestImageRepairAdmission(t *testing.T) {
	t.Setenv("PRIVATE_IMAGE_REPAIR", `{"key_id":22,"group_id":11,"account_id":3,"model":"gpt-image-2","max_cny_micros":450000}`)
	s, _, d, closeTest := newOpenAIImageJobDispatcherTest(t, 1)
	defer closeTest()
	h := &OpenAIGatewayHandler{imageJobStore: s, imageJobDispatcher: d}
	gid := int64(11)
	j := durableImageJobTestJob("imgjob_parent", openAIImageJobStatusRunning, time.Now().Add(-10*time.Minute))
	req := durableImageJobTestRequest()
	j.PageScope = strings.Repeat("a", 32)
	j.SingleImage = true
	j.GroupID = &gid
	j.RequestHash = openAIImageJobRequestHash(j.Endpoint, req.ContentType, req.Body)
	require.NoError(t, s.createWithRequest(j, req))
	writer := s.originWriter(j)
	require.NoError(t, writer(&service.ImageOriginReceipt{AccountID: 1, Host: "one"}))
	require.NoError(t, writer(nil))
	require.NoError(t, writer(&service.ImageOriginReceipt{AccountID: 2, Host: "two", NoReceiptTimeout: true}))
	require.True(t, s.markFailed(j.ID, time.Now().Add(-4*time.Minute), 502, "lost", openAIImageJobErrorDelivery, false))
	parent, _ := s.get(j.ID)
	require.Len(t, parent.Visits, 2)
	require.Equal(t, true, h.imageJobPayload(nil, parent)["repair_direct_allowed"])
	cold := &OpenAIGatewayHandler{imageJobStore: s, gatewayService: &service.OpenAIGatewayService{}}
	unavailable := cold.imageJobPayload(nil, parent)
	require.Equal(t, true, unavailable["repair_direct_allowed"])
	require.NotContains(t, unavailable, "repair_max_cny_micros")
	visited := cloneOpenAIImageJob(parent)
	visited.Visits[0].Account = 3
	require.Equal(t, true, h.imageJobPayload(nil, visited)["repair_direct_allowed"])
	known := cloneOpenAIImageJob(parent)
	known.Origin.TaskID = "imgtask_abc"
	require.NotContains(t, cold.imageJobPayload(nil, known), "repair_direct_allowed")
	review := cloneOpenAIImageJob(parent)
	review.Origin.ReviewOnly = true
	review.Origin.NoReceiptTimeout = false
	status := h.imageJobPayload(nil, review)
	require.Equal(t, "manual_review", status["repair_disposition"])
	require.NotContains(t, status, "repair_max_cny_micros")
	require.NotContains(t, status, "repair_direct_allowed")
	direct := cloneOpenAIImageJob(parent)
	direct.Origin.NoReceiptTimeout = false
	direct.ErrorType = openAIImageJobErrorInvalidRequest
	direct.HTTPStatus = 400
	direct.Error = "Bad Request"
	require.Equal(t, "unclassified_input", h.imageJobPayload(nil, direct)["repair_review_reason"])
	require.NotContains(t, h.imageJobPayload(nil, direct), "repair_direct_allowed")
	direct.Origin.ChargeEvidence = true
	require.Equal(t, "lookup_only", h.imageJobPayload(nil, direct)["repair_disposition"])
	direct.Origin.ChargeEvidence = false
	direct.Error = "invalid prompt"
	require.NotContains(t, h.imageJobPayload(nil, direct), "repair_review_reason")
	review.Origin.ReviewStatus = 400
	require.Equal(t, "unclassified_input", h.imageJobPayload(nil, review)["repair_review_reason"])
	_, offered := repairOffer(review, time.Now())
	require.False(t, offered)
	for _, change := range []func(*openAIImageJob){
		func(j *openAIImageJob) { j.Origin.TaskID = "imgtask_123" },
		func(j *openAIImageJob) { j.Origin.NoReceiptTimeout = false },
		func(j *openAIImageJob) { j.Origin.NoReceiptTimeout = false; j.Origin.TransportFailure = true },
		func(j *openAIImageJob) { j.RepairOf = "other" },
		func(j *openAIImageJob) { j.Visits[0].Account = 3 },
		func(j *openAIImageJob) { j.SingleImage = false },
		func(j *openAIImageJob) { j.ErrorType = "content_policy_violation" },
		func(j *openAIImageJob) { j.Status = openAIImageJobStatusRunning },
		func(j *openAIImageJob) { j.APIKeyID++ },
	} {
		copy := cloneOpenAIImageJob(parent)
		change(copy)
		_, ok := repairOffer(copy, time.Now())
		require.False(t, ok)
	}
	submit := func(user int64, cost string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("POST", "/v1/image-jobs/"+j.ID+"/repair", strings.NewReader(`{"max_cny_micros":`+cost+`}`))
		c.Params = gin.Params{{Key: "job_id", Value: j.ID}}
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 22, UserID: user, GroupID: &gid, Group: &service.Group{ID: gid, AllowImageGeneration: true}})
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: user})
		h.RepairImageJob(c)
		c.Writer.WriteHeaderNow()
		return rec
	}
	require.Equal(t, 403, submit(12, "450000").Code)
	require.Equal(t, 409, submit(11, "440000").Code)
	childID := repairID(j)
	// Competing scanners may see a conflict while the original body is being
	// removed. Every acknowledged request must point at one durable child.
	responses := make(chan *httptest.ResponseRecorder, 32)
	start := make(chan struct{})
	for i := 0; i < cap(responses); i++ {
		go func() { <-start; responses <- submit(11, "450000") }()
	}
	close(start)
	accepted := 0
	for i := 0; i < cap(responses); i++ {
		rec := <-responses
		if rec.Code == 409 {
			continue
		}
		require.Equal(t, 202, rec.Code)
		require.Contains(t, rec.Body.String(), childID)
		require.NotContains(t, rec.Body.String(), "account")
		require.NotContains(t, rec.Body.String(), "visits")
		accepted++
	}
	require.Positive(t, accepted)
	child, ok := s.get(childID)
	require.True(t, ok)
	require.Equal(t, parent.Visits, child.Visits)
	saved, err := s.readRequest(childID)
	require.NoError(t, err)
	require.Equal(t, req.Body, saved.Body)
	_, err = s.readRequest(j.ID)
	require.Error(t, err)
	require.Equal(t, childID, h.imageJobPayload(nil, parent)["repair_job_id"])
	require.Equal(t, 202, submit(11, "450000").Code)
	pending, err := s.listPending()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NotContains(t, h.imageJobPayload(nil, parent), "repair_declined_id")
	require.True(t, s.markFailed(childID, time.Now(), 503, orderedImageRejectedBody, openAIImageJobErrorUnavailable, false))
	require.Equal(t, childID, h.imageJobPayload(nil, parent)["repair_declined_id"])
	// A later receipt blocks a new purchase, never a GET of our own child.
	for _, signal := range []func(*openAIImageJob){
		func(j *openAIImageJob) { j.Origin.ChargeEvidence = true },
		func(j *openAIImageJob) { j.Origin.TaskID = "accepted" },
		func(j *openAIImageJob) { j.Origin.Finalizing = true },
		func(j *openAIImageJob) { j.ResultBytes = 100 },
	} {
		prior := cloneOpenAIImageJob(parent)
		signal(prior)
		payload := h.imageJobPayload(nil, prior)
		require.Equal(t, childID, payload["repair_job_id"])
		require.Equal(t, true, payload["has_delivery_evidence"])
		require.Equal(t, "lookup_only", payload["repair_disposition"])
		require.Equal(t, strings.Repeat("a", 32), payload["repair_page_scope"])
		for _, k := range []string{"repair_direct_allowed", "repair_declined_id", "repair_max_cny_micros", "origin"} {
			require.NotContains(t, payload, k)
		}
	}
	for _, change := range []func(*openAIImageJob){
		func(c *openAIImageJob) { c.UserID++ },
		func(c *openAIImageJob) { c.APIKeyID++ },
		func(c *openAIImageJob) { c.RepairOf = "other" },
		func(c *openAIImageJob) { c.RequestHash = "other" },
		func(c *openAIImageJob) { c.PageScope = "other" },
		func(c *openAIImageJob) { c.Model = "other" },
		func(c *openAIImageJob) { c.Endpoint = "other" },
	} {
		require.NoError(t, s.update(childID, change))
		blocked := h.imageJobPayload(nil, parent)
		require.NotContains(t, blocked, "repair_job_id")
		require.NotContains(t, blocked, "repair_direct_allowed")
		require.NotContains(t, blocked, "repair_max_cny_micros")
		require.Equal(t, 409, submit(11, "450000").Code)
		require.NoError(t, s.update(childID, func(c *openAIImageJob) {
			c.UserID, c.APIKeyID, c.RepairOf = parent.UserID, parent.APIKeyID, parent.ID
			c.RequestHash, c.PageScope, c.Model, c.Endpoint = parent.RequestHash, parent.PageScope, parent.Model, parent.Endpoint
		}))
	}
	for _, change := range []func(*openAIImageJob){
		func(c *openAIImageJob) { c.Origin = &service.ImageOriginReceipt{AccountID: 3, Host: "three"} },
		func(c *openAIImageJob) { c.RequestHash = "other" },
		func(c *openAIImageJob) { c.Error = "503" },
		func(c *openAIImageJob) { c.ErrorType = openAIImageJobErrorDelivery },
		func(c *openAIImageJob) { c.Retryable = openAIImageJobBoolPtr(true) },
		func(c *openAIImageJob) { c.ResultBytes = 100 },
	} {
		require.NoError(t, s.update(childID, change))
		require.NotContains(t, h.imageJobPayload(nil, parent), "repair_declined_id")
		require.NoError(t, s.update(childID, func(c *openAIImageJob) {
			c.Origin = nil
			c.RequestHash = parent.RequestHash
			c.Error = orderedImageRejectedBody
			c.ErrorType = openAIImageJobErrorUnavailable
			c.Retryable = openAIImageJobBoolPtr(false)
			c.ResultBytes = 0
		}))
	}
}

func TestImageRepairHistoryRestart(t *testing.T) {
	cfg := durableImageJobTestConfig(t.TempDir(), 10, 1<<20)
	s := newOpenAIImageJobStore(cfg)
	j := durableImageJobTestJob("imgjob_first", openAIImageJobStatusRunning, time.Now())
	j.PageScope = "private"
	require.NoError(t, s.createWithRequest(j, durableImageJobTestRequest()))
	w := s.originWriter(j)
	require.NoError(t, w(&service.ImageOriginReceipt{AccountID: 8, Host: "one"}))
	require.NoError(t, w(nil))
	require.True(t, s.markFailed(j.ID, time.Now(), 503, "capacity", "api_error", true))
	restarted := newOpenAIImageJobStore(cfg)
	_, err := restarted.listRecoverable()
	require.NoError(t, err)
	next := durableImageJobTestJob("imgjob_second", openAIImageJobStatusPending, time.Now())
	next.PageScope = "private"
	require.NoError(t, restarted.createWithRequest(next, durableImageJobTestRequest()))
	require.Equal(t, []service.ImageVisit{{Account: 8, Host: "one"}}, next.Visits)
}
