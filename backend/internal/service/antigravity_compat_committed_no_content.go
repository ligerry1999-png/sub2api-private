package service

import (
	"context"
	"errors"
	"log/slog"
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

type gatewayStickySessionDeleteCache interface {
	MarkSessionBindingRevision(ctx context.Context, groupID int64, sessionHash string, accountID int64) (string, error)
	CompareAndDeleteSessionAccountID(ctx context.Context, groupID int64, sessionHash string, accountID int64, revision string) (bool, error)
}

// IsAntigravityCompatCommittedNoContent reports whether err is a compat stream
// that committed its response and then produced no content.
func IsAntigravityCompatCommittedNoContent(err error) bool {
	var target *antigravityCompatCommittedNoContentError
	return errors.As(err, &target)
}

// MarkAntigravityCompatStickyBinding returns the revision this stream can later
// release. Only an existing binding to the selected account is marked.
func (s *GatewayService) MarkAntigravityCompatStickyBinding(ctx context.Context, groupID *int64, sessionHash string, accountID int64) string {
	if sessionHash == "" || accountID <= 0 {
		return ""
	}
	cache, ok := s.cache.(gatewayStickySessionDeleteCache)
	if !ok {
		return ""
	}
	revision, err := cache.MarkSessionBindingRevision(ctx, derefGroupID(groupID), sessionHash, accountID)
	if err != nil {
		slog.Warn("antigravity_compat_sticky_mark_failed", "group_id", derefGroupID(groupID), "account_id", accountID, "error", err)
		return ""
	}
	return revision
}

// ConfirmAntigravityCompatStickyBinding retains affinity for a stream that
// served content. A concurrent request may have marked or removed the same
// account's binding, which must not override a successful response.
func (s *GatewayService) ConfirmAntigravityCompatStickyBinding(ctx context.Context, groupID *int64, sessionHash string, accountID int64, revision string) {
	if revision == "" {
		return
	}
	cache, ok := s.cache.(GatewayStickySessionCompareCache)
	if !ok {
		return
	}
	if _, err := cache.CompareAndBindSessionAccountID(ctx, derefGroupID(groupID), sessionHash, accountID, stickySessionTTL); err != nil {
		slog.Warn("antigravity_compat_sticky_confirmation_failed", "group_id", derefGroupID(groupID), "account_id", accountID, "error", err)
	}
}

// ReleaseStickySessionAfterCommittedNoContent removes only the binding marked
// by this stream. Another stream or a later refresh can keep the same account.
func (s *GatewayService) ReleaseStickySessionAfterCommittedNoContent(ctx context.Context, groupID *int64, sessionHash string, accountID int64, revision string, err error) bool {
	if sessionHash == "" || accountID <= 0 || revision == "" || !IsAntigravityCompatCommittedNoContent(err) {
		return false
	}
	gid := derefGroupID(groupID)
	cache, ok := s.cache.(gatewayStickySessionDeleteCache)
	if !ok {
		return false
	}
	removed, delErr := cache.CompareAndDeleteSessionAccountID(ctx, gid, sessionHash, accountID, revision)
	if delErr != nil {
		slog.Warn("antigravity_compat_sticky_release_failed", "group_id", gid, "account_id", accountID, "error", delErr)
		return false
	}
	if removed {
		slog.Info("antigravity_compat_sticky_released", "group_id", gid, "account_id", accountID, "reason", err.Error())
	}
	return removed
}
