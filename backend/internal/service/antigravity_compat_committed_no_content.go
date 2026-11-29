package service

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// antigravityCompatCommittedNoContentError reports a compat stream that
// committed HTTP 200 (pre-content keepalive) and then ended or timed out
// without any content. The response can no longer fail over, so the client
// retries; the handler releases the session's sticky account so that retry is
// scheduled afresh instead of returning to the account that just failed.
type antigravityCompatCommittedNoContentError struct {
	msg   string
	cause error
}

func newAntigravityCompatCommittedNoContentError(msg string) error {
	return &antigravityCompatCommittedNoContentError{msg: msg}
}

func (e *antigravityCompatCommittedNoContentError) Error() string { return e.msg }
func (e *antigravityCompatCommittedNoContentError) Unwrap() error { return e.cause }

type gatewayCompatStickySessionCache interface {
	MarkSessionBindingRevision(ctx context.Context, groupID int64, sessionHash string, accountID int64, attemptTTL time.Duration) (string, error)
	FinishSessionBindingAttempt(ctx context.Context, groupID int64, sessionHash string, accountID int64, revision string, release bool) (bool, error)
	ConfirmSessionBindingAttempt(ctx context.Context, groupID int64, sessionHash string, accountID int64, revision string, ttl time.Duration, restoreMissing bool) error
}

// IsAntigravityCompatCommittedNoContent reports whether err is a compat stream
// that committed its response and then produced no content.
func IsAntigravityCompatCommittedNoContent(err error) bool {
	var target *antigravityCompatCommittedNoContentError
	return errors.As(err, &target)
}

// BeginCompatStickyForward shares a provisional affinity with concurrent
// requests until there is a forwarding result. Antigravity also tracks
// established bindings because an empty committed stream can retire them.
func (s *GatewayService) BeginCompatStickyForward(ctx context.Context, selection *AccountSelectionResult, sessionHash string, antigravity bool) string {
	profitAdmitted := selection.ProfitGateActive()
	if profitAdmitted {
		groupID, accountID := selection.StickyGroupID, selection.Account.ID
		revision, err := s.ReserveStickySessionForForward(ctx, groupID, sessionHash, accountID, true)
		if err != nil {
			slog.Warn("compat_sticky_reservation_failed", "group_id", derefGroupID(groupID), "account_id", accountID, "error", err)
		}
		if revision != "" {
			return revision
		}
	}
	if profitAdmitted || antigravity {
		return s.MarkAntigravityCompatStickyBinding(ctx, selection.StickyGroupID, sessionHash, selection.Account.ID)
	}
	return ""
}

// MarkAntigravityCompatStickyBinding marks the existing binding for one
// request. Only an existing binding to the selected account is marked.
func (s *GatewayService) MarkAntigravityCompatStickyBinding(ctx context.Context, groupID *int64, sessionHash string, accountID int64) string {
	if sessionHash == "" || accountID <= 0 {
		return ""
	}
	cache, ok := s.cache.(gatewayCompatStickySessionCache)
	if !ok {
		return ""
	}
	revision, err := cache.MarkSessionBindingRevision(ctx, derefGroupID(groupID), sessionHash, accountID, stickySessionTTL)
	if err != nil {
		slog.Warn("antigravity_compat_sticky_mark_failed", "group_id", derefGroupID(groupID), "account_id", accountID, "error", err)
		return ""
	}
	return revision
}

// CompleteAntigravityCompatStickyBinding records the outcome of one tracked
// compatible request. A metered partial response still confirms the account that served it.
func (s *GatewayService) CompleteAntigravityCompatStickyBinding(ctx context.Context, groupID *int64, sessionHash string, accountID int64, revision string, result *ForwardResult, err error) bool {
	if revision == "" || sessionHash == "" || accountID <= 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	release := IsAntigravityCompatCommittedNoContent(err)
	disconnectedBeforeContent := result != nil && result.ClientDisconnect && result.FirstTokenMs == nil
	if disconnectedBeforeContent || (err != nil && (result == nil || release)) {
		return s.finishFailedAntigravityCompatStickyAttempt(ctx, groupID, sessionHash, accountID, revision, release)
	}
	cache, ok := s.cache.(gatewayCompatStickySessionCache)
	if !ok {
		return false
	}
	if err := cache.ConfirmSessionBindingAttempt(ctx, derefGroupID(groupID), sessionHash, accountID, revision, stickySessionTTL, false); err != nil {
		slog.Warn("antigravity_compat_sticky_confirmation_failed", "group_id", derefGroupID(groupID), "account_id", accountID, "error", err)
	}
	return false
}

// A committed empty response requests a fresh account, deferred while another
// active attempt can still confirm the existing binding.
func (s *GatewayService) finishFailedAntigravityCompatStickyAttempt(ctx context.Context, groupID *int64, sessionHash string, accountID int64, revision string, release bool) bool {
	gid := derefGroupID(groupID)
	cache, ok := s.cache.(gatewayCompatStickySessionCache)
	if !ok {
		return false
	}
	removed, delErr := cache.FinishSessionBindingAttempt(ctx, gid, sessionHash, accountID, revision, release)
	if delErr != nil {
		slog.Warn("antigravity_compat_sticky_release_failed", "group_id", gid, "account_id", accountID, "error", delErr)
		return false
	}
	if removed {
		slog.Info("antigravity_compat_sticky_released", "group_id", gid, "account_id", accountID)
	}
	return removed
}
