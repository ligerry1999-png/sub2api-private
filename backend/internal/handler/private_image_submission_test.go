//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestImageJobSubmissionRecoveryDoesNotClaimOrQueue(t *testing.T) {
	h, q, done := newQueuedOpenAIImageJobAdmissionHandler(t, 10, 1<<20)
	defer done()
	key := strings.Repeat("a", 32)
	lookup := func(key string, id int64, op string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("GET", "/v1/image-jobs/by-submission?operation="+op, nil)
		c.Params = gin.Params{{Key: "job_id", Value: "by-submission"}}
		c.Request.Header.Set("Idempotency-Key", key)
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: id, UserID: 11})
		h.GetImageJob(c)
		return rec
	}
	require.Equal(t, http.StatusNotFound, lookup(key, 22, "generation").Code)
	require.Empty(t, q.(*fakeOpenAIImageJobQueue).idempotency)
	first := submitFakeOpenAIImageJob(t, h, key, "some private words")
	require.Equal(t, http.StatusAccepted, first.Code)
	id := imageJobIDFromAdmissionResponse(t, first)
	for range 2 {
		rec := lookup(key, 22, "generation")
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, id, imageJobIDFromAdmissionResponse(t, rec))
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		require.NotContains(t, rec.Body.String(), key)
		require.NotContains(t, rec.Body.String(), "some private words")
	}
	require.Equal(t, http.StatusNotFound, lookup(key, 23, "generation").Code)
	require.Equal(t, http.StatusNotFound, lookup(key, 22, "edit").Code)
	require.Equal(t, http.StatusBadRequest, lookup("", 22, "generation").Code)
	require.Equal(t, http.StatusBadRequest, lookup(key, 22, "unexpected").Code)
	require.Len(t, q.(*fakeOpenAIImageJobQueue).idempotency, 1)
	reservation, err := q.Reserve(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, id, reservation.JobID)
	requireOpenAIImageJobQueueEmpty(t, q)
}

func TestImageJobSubmissionDoesNotStealInFlightClaim(t *testing.T) {
	h, q, done := newQueuedOpenAIImageJobAdmissionHandler(t, 10, 1<<20)
	defer done()
	key := strings.Repeat("b", 32)
	scope := openAIImageJobIdempotencyScope(22, "/v1/images/generations", key)
	_, claimed, err := q.ClaimIdempotency(t.Context(), scope, "imgjob_creating")
	require.NoError(t, err)
	require.True(t, claimed)
	second := submitFakeOpenAIImageJob(t, h, key, "same")
	require.Equal(t, http.StatusServiceUnavailable, second.Code)
	require.Equal(t, "imgjob_creating", q.(*fakeOpenAIImageJobQueue).idempotency[scope])
	requireOpenAIImageJobQueueEmpty(t, q)
}

func TestImageJobSubmissionDistinguishesUnknownFromClaimInFlight(t *testing.T) {
	h, q, done := newQueuedOpenAIImageJobAdmissionHandler(t, 10, 1<<20)
	defer done()
	key := strings.Repeat("c", 32)
	read := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("GET", "/v1/image-jobs/by-submission?operation=edit&inspect=claim", nil)
		c.Params = gin.Params{{Key: "job_id", Value: "by-submission"}}
		c.Request.Header.Set("Idempotency-Key", key)
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 22, UserID: 11})
		h.GetImageJob(c)
		return rec
	}
	absent := read()
	require.Equal(t, http.StatusOK, absent.Code)
	require.JSONEq(t, `{"status":"unclaimed","endpoint":"/v1/images/edits"}`, absent.Body.String())
	scope := openAIImageJobIdempotencyScope(22, "/v1/images/edits", key)
	_, claimed, err := q.ClaimIdempotency(t.Context(), scope, "imgjob_creating")
	require.NoError(t, err)
	require.True(t, claimed)
	require.Equal(t, http.StatusNotFound, read().Code)
	requireOpenAIImageJobQueueEmpty(t, q)
}
