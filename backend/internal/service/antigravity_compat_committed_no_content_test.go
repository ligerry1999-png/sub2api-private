package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// runCompatStreamToEnd drives the compat stream handler with an upstream that
// closes without content, optionally waiting for the first downstream write.
func runCompatStreamToEnd(t *testing.T, afterKeepalive bool, closeErr error) error {
	t.Helper()
	svc := newAntigravityCompatService(config.GatewayConfig{
		MaxLineSize: defaultMaxLineSize, StreamDataIntervalTimeout: 30, StreamKeepaliveInterval: 0,
	}, nil)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/responses", nil)
	reader, pipeWriter := io.Pipe()
	defer func() { _ = reader.Close() }()
	defer func() { _ = pipeWriter.Close() }()
	interval := time.Second
	wrote := make(chan struct{}, 1)
	if afterKeepalive {
		interval = 10 * time.Millisecond
		c.Writer = &antigravityCompatNotifyingWriter{ResponseWriter: c.Writer, wrote: wrote}
	} else {
		require.NoError(t, pipeWriter.CloseWithError(closeErr))
	}
	resp := &http.Response{StatusCode: http.StatusOK, Body: reader}
	done := make(chan error, 1)
	go func() {
		_, err := svc.handleAntigravityCompatStreamWithKeepaliveInterval(
			c, resp, time.Now(), "gemini-4-hydrogen-high",
			newAntigravityResponsesStreamAdapter("gemini-4-hydrogen-high"), "test", interval, 2*time.Second,
		)
		done <- err
	}()
	if afterKeepalive {
		select {
		case <-wrote:
			require.NoError(t, pipeWriter.CloseWithError(closeErr))
		case <-time.After(time.Second):
			t.Fatal("compat stream did not write a keepalive")
		}
	}
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("compat stream handler did not return")
		return nil
	}
}

func TestAntigravityCompatEmptyStreamAfterKeepaliveIsCommittedNoContent(t *testing.T) {
	err := runCompatStreamToEnd(t, true, nil)
	require.Error(t, err)
	require.True(t, IsAntigravityCompatCommittedNoContent(err), "got %v", err)
}

func TestAntigravityCompatPreContentTimeoutAfterKeepaliveIsCommittedNoContent(t *testing.T) {
	svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, nil)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", nil)
	reader, pipeWriter := io.Pipe()
	defer func() { _ = reader.Close() }()
	defer func() { _ = pipeWriter.Close() }()
	_, err := svc.handleAntigravityCompatStreamWithKeepaliveInterval(
		c, &http.Response{StatusCode: http.StatusOK, Body: reader}, time.Now(),
		"gemini-4-hydrogen-high", newAntigravityResponsesStreamAdapter("gemini-4-hydrogen-high"), "test",
		5*time.Millisecond, 250*time.Millisecond,
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "pre-content stream timeout")
	require.Contains(t, recorder.Body.String(), ": ping\n\n")
	require.True(t, IsAntigravityCompatCommittedNoContent(err), "got %v", err)
}

func TestAntigravityCompatEmptyStreamBeforeKeepaliveStaysFailover(t *testing.T) {
	err := runCompatStreamToEnd(t, false, nil)
	var failoverErr *UpstreamFailoverError
	require.True(t, errors.As(err, &failoverErr), "got %v", err)
	require.False(t, IsAntigravityCompatCommittedNoContent(err))
}

func TestAntigravityCompatReadFailureAfterKeepaliveIsCommittedNoContent(t *testing.T) {
	err := runCompatStreamToEnd(t, true, io.ErrUnexpectedEOF)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.True(t, IsAntigravityCompatCommittedNoContent(err))
}

type compatStickyRevisionCache struct {
	stubGatewayCache
	revision string
}

func (c *compatStickyRevisionCache) MarkSessionBindingRevision(_ context.Context, _ int64, sessionHash string, accountID int64) (string, error) {
	if c.sessionBindings[sessionHash] != accountID {
		return "", nil
	}
	return c.revision, nil
}

func (c *compatStickyRevisionCache) CompareAndDeleteSessionAccountID(_ context.Context, _ int64, sessionHash string, accountID int64, revision string) (bool, error) {
	if c.sessionBindings[sessionHash] != accountID || c.revision != revision {
		return false, nil
	}
	delete(c.sessionBindings, sessionHash)
	return true, nil
}

func (c *compatStickyRevisionCache) CompareAndBindSessionAccountID(_ context.Context, _ int64, sessionHash string, accountID int64, _ time.Duration) (bool, error) {
	if current := c.sessionBindings[sessionHash]; current != 0 && current != accountID {
		return false, nil
	}
	c.sessionBindings[sessionHash] = accountID
	c.revision = ""
	return true, nil
}

func TestAntigravityCompatibleStickyBindingSurvivesSuccessfulStream(t *testing.T) {
	ctx := t.Context()
	const session = "overlapping-streams"
	emptyStream := newAntigravityCompatCommittedNoContentError("empty stream")
	for _, failureFirst := range []bool{false, true} {
		cache := &compatStickyRevisionCache{
			stubGatewayCache: stubGatewayCache{sessionBindings: map[string]int64{session: 5}},
			revision:         "successful-stream",
		}
		svc := &GatewayService{cache: cache}
		revision := svc.MarkAntigravityCompatStickyBinding(ctx, nil, session, 5)
		cache.revision = "failed-stream"
		if failureFirst {
			require.True(t, svc.ReleaseStickySessionAfterCommittedNoContent(ctx, nil, session, 5, "failed-stream", emptyStream))
		}
		svc.ConfirmAntigravityCompatStickyBinding(ctx, nil, session, 5, revision)
		require.False(t, svc.ReleaseStickySessionAfterCommittedNoContent(ctx, nil, session, 5, "failed-stream", emptyStream))
		require.Equal(t, int64(5), cache.sessionBindings[session])

		cache.sessionBindings[session] = 6
		svc.ConfirmAntigravityCompatStickyBinding(ctx, nil, session, 5, revision)
		require.Equal(t, int64(6), cache.sessionBindings[session])
	}
}

func TestReleaseStickySessionAfterCommittedNoContent(t *testing.T) {
	ctx := context.Background()
	groupID := int64(10)
	committed := &antigravityCompatCommittedNoContentError{msg: "empty Antigravity compatibility stream after keepalive"}
	newCache := func(accountID int64) *compatStickyRevisionCache {
		return &compatStickyRevisionCache{
			stubGatewayCache: stubGatewayCache{sessionBindings: map[string]int64{"sess": accountID}},
			revision:         "first-attempt",
		}
	}

	t.Run("unbinds the session from the account that failed", func(t *testing.T) {
		cache := newCache(5)
		svc := &GatewayService{cache: cache}
		revision := svc.MarkAntigravityCompatStickyBinding(ctx, &groupID, "sess", 5)
		require.True(t, svc.ReleaseStickySessionAfterCommittedNoContent(ctx, &groupID, "sess", 5, revision, committed))
		_, bound := cache.sessionBindings["sess"]
		require.False(t, bound)
	})

	t.Run("keeps a binding that already moved to another account", func(t *testing.T) {
		cache := newCache(6)
		svc := &GatewayService{cache: cache}
		require.Empty(t, svc.MarkAntigravityCompatStickyBinding(ctx, &groupID, "sess", 5))
		require.False(t, svc.ReleaseStickySessionAfterCommittedNoContent(ctx, &groupID, "sess", 5, cache.revision, committed))
		require.Equal(t, int64(6), cache.sessionBindings["sess"])
	})

	t.Run("keeps a newer binding to the same account", func(t *testing.T) {
		cache := newCache(5)
		svc := &GatewayService{cache: cache}
		revision := svc.MarkAntigravityCompatStickyBinding(ctx, &groupID, "sess", 5)
		require.NotEmpty(t, revision)
		cache.revision = "second-attempt"
		require.False(t, svc.ReleaseStickySessionAfterCommittedNoContent(ctx, &groupID, "sess", 5, revision, committed))
		require.Equal(t, int64(5), cache.sessionBindings["sess"])
	})

	t.Run("ignores other errors", func(t *testing.T) {
		cache := newCache(5)
		svc := &GatewayService{cache: cache}
		require.False(t, svc.ReleaseStickySessionAfterCommittedNoContent(ctx, &groupID, "sess", 5, cache.revision, errors.New("stream data interval timeout")))
		require.Equal(t, int64(5), cache.sessionBindings["sess"])
	})

	t.Run("no session hash is a no-op", func(t *testing.T) {
		cache := newCache(5)
		svc := &GatewayService{cache: cache}
		require.False(t, svc.ReleaseStickySessionAfterCommittedNoContent(ctx, &groupID, "", 5, cache.revision, committed))
		require.Equal(t, int64(5), cache.sessionBindings["sess"])
	})
}
