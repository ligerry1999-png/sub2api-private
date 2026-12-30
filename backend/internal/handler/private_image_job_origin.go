package handler

import (
	"context"
	"errors"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"os"
	"path/filepath"
	"slices"
	"time"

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
		key, found := middleware2.GetAPIKeyFromContext(c)
		if !allowed || !found || key.GroupID == nil || *key.GroupID != rule.Group || rule.Account != job.RepairAccount || rule.Cost != job.RepairCost || !service.HasOrderedImages(ctx) || time.Since(job.CreatedAt) > 10*time.Minute {
			return ctx, errImageOriginUnavailable
		}
	}
	if len(job.Visits) > 0 || job.RepairOf != "" || (job.PageScope != "" && service.HasOrderedImages(ctx)) {
		if !service.HasOrderedImages(ctx) {
			return ctx, errImageOriginUnavailable
		}
		ctx = service.WithImageHistory(ctx, job.Visits, job.RepairAccount)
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
