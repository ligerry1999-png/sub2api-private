package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const repairWindow = 7 * time.Minute

var pageScopePattern = regexp.MustCompile("^[0-9a-f]{32}$")

type imageRepairRule struct {
	AllowTransport bool   `json:"allow_transport_failure"`
	Key            int64  `json:"key_id"`
	Group          int64  `json:"group_id"`
	Account        int64  `json:"account_id"`
	Model          string `json:"model"`
	Cost           int64  `json:"max_cny_micros"`
}

func repairRule(j *openAIImageJob) (imageRepairRule, bool) {
	var r imageRepairRule
	if json.Unmarshal([]byte(os.Getenv("PRIVATE_IMAGE_REPAIR")), &r) != nil || j.GroupID == nil ||
		r.Key <= 0 || r.Key != j.APIKeyID || r.Group <= 0 || r.Group != *j.GroupID || r.Model == "" || r.Model != j.Model ||
		r.Account <= 0 || r.Cost <= 0 || r.Cost > 500000 {
		return r, false
	}
	return r, true
}

func repairOffer(j *openAIImageJob, now time.Time) (imageRepairRule, bool) {
	r, eligible, visited := repairEligibility(j, now)
	return r, eligible && !visited
}

func (j *openAIImageJob) imageScopePrefixes() (task, page string) {
	task = fmt.Sprintf("%d/%d/%d/", j.APIKeyID, j.UserID, *j.GroupID)
	page = openAIImageJobIdempotencyScope(j.APIKeyID, j.Endpoint, fmt.Sprintf("%d/%d/%s/", j.UserID, *j.GroupID, j.Model))
	return task, page
}

// Both scope values are bound to this authenticated parent at creation. An
// old queued job, a repair child and an unscoped request cannot opt in later.
func (j *openAIImageJob) canRecordTextOnly() bool {
	if !j.TextOnlyEnabled || !j.SingleImage || j.RepairOf != "" || j.RequestHash == "" || j.GroupID == nil {
		return false
	}
	task, page := j.imageScopePrefixes()
	t, taskOK := strings.CutPrefix(j.TaskScope, task)
	p, pageOK := strings.CutPrefix(j.PageScope, page)
	return taskOK && pageOK && pageScopePattern.MatchString(t) && pageScopePattern.MatchString(p)
}

// The worker also has to finish with the canonical redacted failure. A marker
// alone cannot override a different final error, restart or late receipt.
func (j *openAIImageJob) textOnlyFailure() bool {
	o := j.Origin
	return o != nil && o.TextOnly && j.canRecordTextOnly() && o.AccountID > 0 && o.Host != "" && o.Binding != "" &&
		o.RequestID == "" && !o.TransportFailure && !o.NoReceiptTimeout && !o.ReviewOnly && o.ReviewStatus == 0 &&
		j.Status == openAIImageJobStatusFailed && j.FinishedAt != nil && j.HTTPStatus == http.StatusBadRequest &&
		j.ErrorType == openAIImageJobErrorInvalidRequest && j.Retryable != nil && !*j.Retryable &&
		j.Error == `{"error":{"code":"upstream_text_reply","message":"Upstream returned text without an image","type":"invalid_request_error"}}`
}

// A used account cannot take a second paid request for the same page.
func repairEligibility(j *openAIImageJob, now time.Time) (imageRepairRule, bool, bool) {
	r, ok := repairRule(j)
	if !ok || !j.SingleImage || j.RepairOf != "" || j.PageScope == "" || j.Status != openAIImageJobStatusFailed ||
		j.Retryable == nil || *j.Retryable || j.FinishedAt == nil ||
		now.Before(*j.FinishedAt) || now.Sub(*j.FinishedAt) >= repairWindow || j.RequestHash == "" ||
		j.Origin == nil || j.ResultBytes > 0 || j.Origin.ChargeEvidence || j.Origin.ReviewOnly || j.Origin.TaskID != "" || j.Origin.Finalizing || j.Origin.Host == "" {
		return r, false, false
	}
	if j.Origin.TextOnly {
		if !j.textOnlyFailure() {
			return r, false, false
		}
	} else if j.ErrorType != openAIImageJobErrorDelivery || (!j.Origin.NoReceiptTimeout && (!r.AllowTransport || !j.Origin.TransportFailure)) {
		return r, false, false
	}
	tracked, visited := false, len(j.Visits) >= service.MaxImageSuppliers
	for _, v := range j.Visits {
		visited = visited || (v.Account == r.Account && os.Getenv("PRIVATE_IMAGE_ROUTING") == "")
		if v.Host == "" {
			return r, false, false
		}
		if v.Account == j.Origin.AccountID && v.Host == j.Origin.Host {
			tracked = true
		}
	}
	return r, tracked, visited
}

func repairID(parent *openAIImageJob) string {
	sum := sha256.Sum256([]byte("repair/v1/" + parent.ID + "/" + parent.RequestHash))
	return "imgjob_" + hex.EncodeToString(sum[:16])
}

// Quote and admission must agree with the scheduler, including a changed
// account or a generations payload carrying inline reference images.
func (h *OpenAIGatewayHandler) imageRepairTarget(c *gin.Context, job *openAIImageJob, rule imageRepairRule, req *openAIImageJobRequest) (managed, ready bool) {
	if c == nil || c.Request == nil {
		return true, false
	}
	key, _ := middleware2.GetAPIKeyFromContext(c)
	op, tier := job.RouteOperation, job.ImageSize
	// Previous jobs predate the private operation field. Only inspect the
	// retained, hash-bound payload for such jobs, never guess from a title.
	if op == "" && h.gatewayService != nil && os.Getenv("PRIVATE_IMAGE_ROUTING") != "" {
		if req == nil {
			req, _ = h.imageJobStore.readRequest(job.ID)
		}
		if req != nil && req.Endpoint == job.Endpoint && openAIImageJobRequestHash(req.Endpoint, req.ContentType, req.Body) == job.RequestHash {
			parsedCtx := cloneRequestContextForImageJob(c, req.Endpoint, req.Body)
			parsedCtx.Request.Header.Set("Content-Type", req.ContentType)
			if r, err := h.gatewayService.ParseOpenAIImagesRequest(parsedCtx, req.Body); err == nil && !r.Stream && r.N == 1 && r.Model == job.Model {
				op, tier = r.ImageRouteOperation(), r.SizeTier
			}
		}
	}
	ctx := service.WithBudgetedImageHistory(c.Request.Context(), job.Visits, rule.Account, rule.Cost)
	return h.gatewayService.ImageRepairTarget(ctx, key, rule.Group, rule.Account, rule.Model, op, tier)
}

// Identifying an existing child for a GET is independent of authorizing a new purchase.
func sameImageRepair(parent, child *openAIImageJob) bool {
	return child.ID == repairID(parent) && child.RepairOf == parent.ID &&
		child.UserID == parent.UserID && child.APIKeyID == parent.APIKeyID &&
		parent.PageScope != "" && child.PageScope == parent.PageScope &&
		parent.RequestHash != "" && child.RequestHash == parent.RequestHash &&
		child.Endpoint == parent.Endpoint && child.Model == parent.Model
}

func (h *OpenAIGatewayHandler) addRepairStatus(c *gin.Context, payload gin.H, job *openAIImageJob) {
	receipt := job.ResultBytes > 0 || (job.Origin != nil && (job.Origin.ChargeEvidence || job.Origin.TaskID != "" || job.Origin.Finalizing))
	if receipt && job.PageScope != "" && job.Status == openAIImageJobStatusFailed {
		payload["has_delivery_evidence"] = true
	}
	if job.RepairOf != "" {
		payload["repair_of"] = job.RepairOf
		return
	}
	if h == nil || h.imageJobStore == nil || job.Status != openAIImageJobStatusFailed {
		return
	}
	// Old direct 400s kept the diagnostic but not the new review flag.
	// Preserve the lookup-only default on incomplete or conflicting records.
	review400 := job.ErrorType == openAIImageJobErrorInvalidRequest && job.HTTPStatus == 400 &&
		job.Retryable != nil && !*job.Retryable && job.Origin != nil && job.Origin.Host != "" &&
		job.RequestHash != "" && job.Error != "" && service.ReviewableImage400(nil, []byte(job.Error))
	textOnly := job.textOnlyFailure()
	marked := job.Origin != nil && job.Origin.TextOnly
	if !marked && !review400 && job.ErrorType != openAIImageJobErrorDelivery {
		return
	}
	scope := job.PageScope
	if !job.SingleImage || len(scope) < 32 || !pageScopePattern.MatchString(scope[len(scope)-32:]) {
		payload["repair_disposition"] = "lookup_only"
		return
	}
	payload["repair_page_scope"] = scope[len(scope)-32:]
	child, exists := h.imageJobStore.get(repairID(job))
	if exists {
		if !sameImageRepair(job, child) {
			payload["repair_disposition"] = "lookup_only"
			return
		}
		payload["repair_job_id"] = child.ID
	}
	// A later receipt protects the existing order without hiding the child.
	if job.Origin == nil || receipt || (marked && !textOnly) ||
		(!textOnly && !review400 && !job.Origin.NoReceiptTimeout && !job.Origin.TransportFailure && !job.Origin.ReviewOnly) {
		payload["repair_disposition"] = "lookup_only"
		return
	}
	if textOnly {
		payload["repair_disposition"] = "text_only"
	} else if job.Origin.ReviewOnly || review400 {
		payload["repair_disposition"] = "manual_review"
		if job.Origin.ReviewStatus == 400 || review400 {
			payload["repair_review_reason"] = "unclassified_input"
		}
	} else if job.Origin.TransportFailure {
		payload["repair_disposition"] = "transport_failure"
	} else {
		payload["repair_disposition"] = "timeout"
	}
	if exists {
		// A retry is still the same purchase. Only this exact terminal
		// gateway rejection with an empty origin journal releases the next
		// provider. A missing child or a bare 503 is never sufficient.
		if child.Status == openAIImageJobStatusFailed && child.Origin == nil && child.ResultBytes == 0 &&
			child.ErrorType == openAIImageJobErrorUnavailable && child.HTTPStatus == http.StatusServiceUnavailable &&
			child.Retryable != nil && !*child.Retryable && child.Error == orderedImageRejectedBody {
			payload["repair_declined_id"] = child.ID
		}
	} else if rule, ok, visited := repairEligibility(job, time.Now()); ok {
		if _, ready := h.imageRepairTarget(c, job, rule, nil); visited || !ready {
			payload["repair_direct_allowed"] = true
		} else if job.RetainUntil != nil {
			payload["repair_max_cny_micros"] = rule.Cost
		}
	}
}

// RepairImageJob accepts no new prompt, URL, provider, or submit body from the caller.
// The atomic job directory is the idempotency claim even after Redis loss.
func (h *OpenAIGatewayHandler) RepairImageJob(c *gin.Context) {
	parent, ok := h.lookupImageJob(c)
	if !ok {
		return
	}
	key, _ := middleware2.GetAPIKeyFromContext(c)
	subject, found := middleware2.GetAuthSubjectFromContext(c)
	if !found || parent.UserID != subject.UserID || key.GroupID == nil || parent.GroupID == nil || *key.GroupID != *parent.GroupID || !service.GroupAllowsImageGeneration(key.Group) {
		c.Status(http.StatusForbidden)
		return
	}
	id := repairID(parent)
	store := h.imageJobStore
	if old, exists := store.get(id); exists {
		if !sameImageRepair(parent, old) {
			c.Status(http.StatusConflict)
			return
		}
		c.JSON(http.StatusAccepted, h.imageJobPayload(c, old))
		return
	}
	now := time.Now()
	rule, allowed := repairOffer(parent, now)
	var input struct {
		Cost int64 `json:"max_cny_micros"`
	}
	if !allowed || parent.RetainUntil == nil || h.imageJobDispatcher == nil || now.Sub(*parent.FinishedAt) < 3*time.Minute || c.ShouldBindJSON(&input) != nil || input.Cost != rule.Cost {
		c.Status(http.StatusConflict)
		return
	}
	req, err := store.readRequest(parent.ID)
	if err != nil || req.Endpoint != parent.Endpoint || openAIImageJobRequestHash(req.Endpoint, req.ContentType, req.Body) != parent.RequestHash {
		c.Status(http.StatusConflict)
		return
	}
	if managed, ready := h.imageRepairTarget(c, parent, rule, req); managed && !ready {
		c.Status(http.StatusConflict)
		return
	}
	// Forward through the normal gateway, including authentication, moderation,
	// model mapping, account and user concurrency and billing.
	child := &openAIImageJob{ID: id, Status: openAIImageJobStatusPending, Endpoint: parent.Endpoint, UserID: parent.UserID,
		APIKeyID: parent.APIKeyID, GroupID: parent.GroupID, Model: parent.Model, ImageSize: parent.ImageSize,
		CreatedAt: now, UpdatedAt: now, RequestHash: parent.RequestHash, RepairOf: parent.ID,
		RepairAccount: rule.Account, RepairCost: rule.Cost, Visits: parent.Visits,
		TaskScope: parent.TaskScope, PageScope: parent.PageScope, RouteOperation: parent.RouteOperation}
	if err := store.createWithRequest(child, req); err != nil {
		c.Status(http.StatusConflict)
		return
	}
	store.deleteRequest(parent.ID)
	// The durable reconciler also recovers a missed enqueue.
	_ = h.imageJobDispatcher.Enqueue(c.Request.Context(), id)
	c.JSON(http.StatusAccepted, h.imageJobPayload(c, child))
}

type imagePrior struct {
	at     time.Time
	visits []service.ImageVisit
}

func (s *openAIImageJobStore) rememberFailure(j *openAIImageJob) {
	if j.PageScope == "" || j.Status != openAIImageJobStatusFailed || len(j.Visits) == 0 || time.Since(j.UpdatedAt) > 2*time.Hour {
		return
	}
	if s.prior == nil {
		s.prior = make(map[string]imagePrior)
	}
	if old := s.prior[j.PageScope]; j.UpdatedAt.After(old.at) {
		s.prior[j.PageScope] = imagePrior{j.UpdatedAt, j.Visits}
	}
}
