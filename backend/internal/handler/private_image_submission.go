package handler

import (
	"net/http"
	"regexp"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

var imageSubmissionKey = regexp.MustCompile("^[a-f0-9]{32}$")

// GET /v1/image-jobs/by-submission?operation=generation|edit
// The existing authenticated status route accepts this reserved non-job ID.
// No prompt, POST body or signed download URL is needed for this recovery.
func (h *OpenAIGatewayHandler) getImageJobBySubmission(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil || apiKey.ID <= 0 || apiKey.UserID <= 0 {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "Image job authentication required")
		return
	}
	endpoint := map[string]string{"generation": "/v1/images/generations", "edit": "/v1/images/edits"}[c.Query("operation")]
	keys := c.Request.Header.Values("Idempotency-Key")
	if endpoint == "" || len(keys) != 1 || !imageSubmissionKey.MatchString(keys[0]) {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Invalid image submission reference")
		return
	}
	if h.imageJobDispatcher == nil || h.imageJobDispatcher.queue == nil || h.imageJobStore == nil {
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Image submission lookup unavailable")
		return
	}
	scope := openAIImageJobIdempotencyScope(apiKey.ID, endpoint, keys[0])
	id, err := h.imageJobDispatcher.queue.LookupIdempotency(c.Request.Context(), scope)
	if err != nil {
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Image submission lookup unavailable")
		return
	}
	// Only an authenticated missing mapping can report an unclaimed key.
	// A claimed but not yet persisted job must remain ambiguous, as must
	// timeouts, bare 404s and legacy servers. This is not proof of no debit.
	if id == "" && c.Query("inspect") == "claim" {
		c.JSON(http.StatusOK, gin.H{"status": "unclaimed", "endpoint": endpoint})
		return
	}
	job, ok := h.imageJobStore.get(id)
	if !ok || job.ID != id || job.APIKeyID != apiKey.ID || job.UserID != apiKey.UserID || job.Endpoint != endpoint {
		h.errorResponse(c, http.StatusNotFound, "not_found_error", "Image job not found")
		return
	}
	// A minimal receipt prevents customer inputs, private origin metadata and
	// links from being replayed. The caller must use the normal status API.
	c.JSON(http.StatusOK, gin.H{"job_id": job.ID, "status": job.Status, "endpoint": job.Endpoint})
}
