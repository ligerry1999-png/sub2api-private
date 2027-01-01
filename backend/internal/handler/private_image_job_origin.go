package handler

import (
	"context"
	"errors"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const imageOriginHeader = "X-Sub2API-Image-Origin-Ticket"

var errImageOriginUnavailable = errors.New("original image order could not be verified; regeneration skipped")

// The job worker reaches the gateway through loopback HTTP. Bind a single
// execution to its store without treating the public job ID as authority.
func (s *openAIImageJobStore) newOriginTicket(jobID string) string {
	key := uuid.NewString()
	s.originTickets.Store(key, jobID)
	return key
}

func (h *OpenAIGatewayHandler) imageOriginContext(ctx context.Context, c *gin.Context, userID, keyID int64, body []byte) (context.Context, error) {
	ticket := c.GetHeader(imageOriginHeader)
	if ticket == "" {
		return ctx, nil
	}
	c.Request.Header.Del(imageOriginHeader)
	if h.imageJobStore == nil {
		return ctx, errImageOriginUnavailable
	}
	value, found := h.imageJobStore.originTickets.LoadAndDelete(ticket)
	jobID, ok := value.(string)
	if !found || !ok || jobID == "" || jobID != c.GetHeader("X-Sub2API-Image-Job-ID") {
		return ctx, errImageOriginUnavailable
	}
	job, ok := h.imageJobStore.get(jobID)
	if !ok || job.Status != openAIImageJobStatusRunning || job.APIKeyID != keyID || job.UserID != userID ||
		job.Endpoint != c.Request.URL.Path || (job.RequestHash != "" && job.RequestHash != openAIImageJobRequestHash(job.Endpoint, c.GetHeader("Content-Type"), body)) {
		return ctx, errImageOriginUnavailable
	}
	if job.RepairOf != "" && job.Origin == nil {
		rule, allowed := repairRule(job)
		parent, ok := h.imageJobStore.get(job.RepairOf)
		if !ok || parent.FinishedAt == nil || time.Since(*parent.FinishedAt) < 3*time.Minute || time.Since(*parent.FinishedAt) >= repairWindow || repairID(parent) != job.ID {
			return ctx, errImageOriginUnavailable
		}
		key, found := middleware2.GetAPIKeyFromContext(c)
		if _, eligible := repairOffer(parent, time.Now()); !eligible || !allowed || !found || key.GroupID == nil || *key.GroupID != rule.Group || rule.Account != job.RepairAccount || rule.Cost != job.RepairCost || !service.HasOrderedImages(ctx) || time.Since(job.CreatedAt) > 10*time.Minute {
			return ctx, errImageOriginUnavailable
		}
	}
	if len(job.Visits) > 0 || job.RepairOf != "" || (job.PageScope != "" && service.HasOrderedImages(ctx)) {
		if !service.HasOrderedImages(ctx) {
			return ctx, errImageOriginUnavailable
		}
		ctx = service.WithBudgetedImageHistory(ctx, job.Visits, job.RepairAccount, job.RepairCost)
		ctx = service.WithImageHealthScope(ctx, job.TaskScope, job.PageScope)
		if job.Origin == nil && job.canRecordTextOnly() {
			ctx = service.WithTextOnlyImageOrigin(ctx)
		}
	}
	if job.Origin == nil && !service.HasOrderedImages(ctx) {
		return ctx, nil
	}
	return service.WithImageOriginJournal(ctx, job.Origin, h.imageJobStore.originWriter(job))
}

func equalImageOrigin(a, b *service.ImageOriginReceipt) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Compare and persist under the job lock. An older worker or another loopback
// request must not be able to replace a sent/accepted order with a new one.
func (s *openAIImageJobStore) originWriter(execution *openAIImageJob) func(*service.ImageOriginReceipt) error {
	expected := execution.Origin
	return func(next *service.ImageOriginReceipt) error {
		saved := false
		err := s.update(execution.ID, func(current *openAIImageJob) {
			if current.Status != openAIImageJobStatusRunning || current.Attempts != execution.Attempts ||
				current.RequestHash != execution.RequestHash || !equalImageOrigin(current.Origin, expected) {
				return
			}
			if next != nil && expected == nil {
				visit := service.ImageVisit{Account: next.AccountID, Host: next.Host}
				if current.PageScope != "" && (len(current.Visits) >= service.MaxImageSuppliers ||
					slices.ContainsFunc(current.Visits, func(old service.ImageVisit) bool {
						return old.Account == visit.Account || (old.Host != "" && old.Host == visit.Host)
					})) {
					return
				}
				if !slices.Contains(current.Visits, visit) {
					current.Visits = append(current.Visits, visit)
				}
			}
			current.Origin = next
			saved = true
		})
		if err != nil || !saved {
			return errImageOriginUnavailable
		}
		// Only the critical 'about to send', 'accepted' and 'finalizing'
		// transitions need a durability barrier. Keep fsync outside the
		// shared job lock so slow disks do not block unrelated status reads.
		if next != nil && !syncImageOrigin(s.jobDir(execution.ID)) {
			return errImageOriginUnavailable
		}
		expected = next
		return nil
	}
}

func syncImageOrigin(directory string) bool {
	for _, path := range []string{filepath.Join(directory, "meta.json"), directory} {
		f, err := os.Open(path)
		if err != nil {
			return false
		}
		err = f.Sync()
		if closeErr := f.Close(); err != nil || closeErr != nil {
			return false
		}
	}
	return true
}

// Never retry a rejection, or interpret a missing second decision as approval.
func recheckImageAudit(ctx context.Context, first *securityaudit.Decision, check func() *securityaudit.Decision, after time.Duration) *securityaudit.Decision {
	if first == nil || first.AllowNextStage || first.Kind != securityaudit.DecisionUnavailable || (first.Legacy != nil && first.Legacy.Blocked) {
		return first
	}
	select {
	case <-ctx.Done():
	case <-time.After(after):
		if next := check(); next != nil {
			return next
		}
	}
	return first
}
