package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPrivateImageThreshold(t *testing.T) {
	for _, tc := range []struct {
		outcomes string
		tasks    string
		trip     bool
	}{
		{"f", "a", false}, {"ff", "ab", false}, {"fffffffffff", "aaaaaaaaaaa", false},
		{"fff", "aba", true}, {"ffSff", "aabbb", true}, {"SSSSSSSfff", "aaaaaaabcc", false},
		{"SSffffffff", "aabbbbbbcc", true}, {"SSSf", "aaab", false}, {"ffff", "", false},
	} {
		t.Run(tc.outcomes+tc.tasks, func(t *testing.T) {
			h, _, target := probeFixture(t)
			now := time.Now()
			for i, outcome := range tc.outcomes {
				a, _, _ := h.admit(target.key(), target.Account, true, now, false, false)
				require.NotNil(t, a)
				if tc.tasks != "" {
					a.scope = imageHealthScope{string(tc.tasks[i]), fmt.Sprint(i)}
				}
				if outcome == 'f' {
					a.finish(now, imageTransient)
				} else {
					a.finish(now, imageHealthy)
				}
				h = testImagePool(h.dir)
			}
			g, _ := h.gate(target, true, now)
			require.Equal(t, tc.trip, !g.Until.IsZero())
			if tc.trip {
				require.Equal(t, now.Add(3*time.Minute).Unix(), g.Until.Unix())
				for _, change := range []struct {
					account int64
					edit    bool
				}{{target.Account, false}, {target.Account + 1, true}} {
					p, _, _ := h.admit(target.key(), change.account, change.edit, now, false, false)
					require.NotNil(t, p, "isolate exact account and operation")
					p.finish(now, imageNeutral)
				}
				p, _, _ := h.admit(target.key(), target.Account, true, now.Add(time.Hour), false, false)
				require.Nil(t, p, "no customer probe")
			}
		})
	}
}

func TestPrivateImageWindowDuplicateAndInflightRecovery(t *testing.T) {
	h, _, target := probeFixture(t)
	now := time.Now()
	admit := func(task, page string) *imagePermit {
		a, _, _ := h.admit(target.key(), target.Account, true, now, false, false)
		require.NotNil(t, a)
		a.scope = imageHealthScope{task, page}
		return a
	}
	admit("old", "0").finish(now.Add(-301*time.Second), imageTransient)
	admit("a", "1").finish(now, imageTransient)
	admit("b", "2").finish(now, imageTransient)
	admit("b", "2").finish(now, imageTransient)
	admit("b", "2").finish(now, imageHealthy)
	admit("b", "2").finish(now, imageTransient)
	admit("a", "3").finish(now, imageTransient)
	live := admit("a", "5")
	admit("b", "4").finish(now, imageTransient)
	admit("c", "6").finish(now, imageTransient)
	live.finish(now.Add(time.Second), imageHealthy)
	a, _, _ := h.admit(target.key(), target.Account, true, now.Add(179*time.Second), false, false)
	require.Nil(t, a)
	g, ok := testImagePool(h.dir).gate(target, true, now.Add(180*time.Second))
	require.True(t, ok)
	require.Zero(t, g.Until)
	require.Equal(t, 1, g.Ramp)
}

func TestPrivateImageHealthIsNotPurchasePermission(t *testing.T) {
	for _, status := range []int{0, 400, 401, 402, 403, 408, 422, 502, 524} {
		h, _, target := probeFixture(t)
		a, _, _ := h.admit(target.key(), target.Account, true, time.Now(), false, false)
		a.scope = imageHealthScope{"a", "b"}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		err := holdImageHTTP(c, status)
		require.ErrorIs(t, err, errImageOriginUncertain)
		require.Equal(t, "true", c.Writer.Header().Get(OpenAIImagesOutcomeUnknownHeader))
		(&AccountSelectionResult{imagePermit: a}).ReportOrderedImage(nil, err)
		g, _ := h.gate(target, true, time.Now())
		require.Zero(t, g.Until)
	}
	for _, delay := range []int{0, 63} {
		h, _, target := probeFixture(t)
		now := time.Now()
		a, _, _ := h.admit(target.key(), target.Account, true, now, false, false)
		f := &UpstreamFailoverError{StatusCode: http.StatusTooManyRequests, ResponseHeaders: http.Header{"Retry-After": {fmt.Sprint(delay)}}}
		(&AccountSelectionResult{imagePermit: a}).ReportOrderedImage(nil, f)
		if delay == 0 {
			delay = 30
		}
		b, _, _ := h.admit(target.key(), target.Account, true, now.Add(time.Duration(delay-1)*time.Second), false, false)
		require.Nil(t, b)
		b, _, _ = h.admit(target.key(), target.Account, true, now.Add(time.Duration(delay+1)*time.Second), false, false)
		require.NotNil(t, b)
		(&AccountSelectionResult{imagePermit: b}).ReportOrderedImage(nil, &UpstreamFailoverError{StatusCode: 401, ResponseBody: []byte(`{"error":{"code":"invalid_api_key"}}`)})
		g, _ := h.gate(target, true, time.Now())
		require.NotZero(t, g.Until)
	}
}

func TestPrivateImageAccountFaultRequiresProof(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		fault  bool
	}{
		{401, `{"error":{"code":"invalid_api_key"}}`, true},
		{403, `{"error":{"code":"invalid_api_key","message":"Invalid API key"}}`, true},
		{403, `{"error":{"code":"insufficient_quota"}}`, true},
		{403, `{"error":{"message":"forbidden"}}`, false},
		{403, `{"error":{"code":"invalid_api_key"},"charged":true}`, false},
		{429, `{"error":{"code":"insufficient_quota"}}`, true},
		{429, `{"error":{"code":"rate_limit_exceeded"}}`, false},
	} {
		h, _, target := probeFixture(t)
		a, _, _ := h.admit(target.key(), target.Account, false, time.Now(), false, false)
		f := &UpstreamFailoverError{StatusCode: tc.status, ResponseBody: []byte(tc.body)}
		(&AccountSelectionResult{imagePermit: a}).ReportOrderedImage(nil, f)
		g, _ := testImagePool(h.dir).gate(target, true, time.Now())
		require.Equal(t, tc.fault, g.AccountFault, tc.body)
		if tc.fault {
			require.True(t, ConfirmedImageRejection(f), tc.body)
		}
	}
}

func TestPrivateImageReviewOnlyUnknown400(t *testing.T) {
	for _, body := range []string{"Bad Request", `{"error":{"type":"invalid_request_error","message":"bad request"}}`} {
		require.True(t, ReviewableImage400(nil, []byte(body)))
		require.False(t, ReviewableImage400(http.Header{"X-Task-Id": {"123"}}, []byte(body)))
	}
	for _, body := range []string{`{"error":{"code":"invalid_request","message":"invalid prompt"}}`, `{"error":{"type":"invalid_request","message":"moderation blocked"}}`, `{"error":{"code":"no_available_accounts"}}`, `{"error":{"code":"invalid_request"},"usage":{}}`, `{"error":{"message":"Safety","message":"Bad request"}}`, `{"error":{"code":"invalid_request","id":"123"}}`} {
		require.False(t, ReviewableImage400(nil, []byte(body)), body)
	}
}

func TestPrivateImageExplicitAccountPauseIsDurableAndNeedsRepairConfirmation(t *testing.T) {
	h, p, target := probeFixture(t)
	now := time.Now().Add(-4 * time.Minute)
	a, _, _ := h.admit(target.key(), target.Account, true, now, false, false)
	a.finish(now, imageAccountFault)
	h = testImagePool(h.dir)
	for _, edit := range []bool{true, false} {
		denied, _, held := h.admit(target.key(), target.Account, edit, time.Now(), false, false)
		require.True(t, held)
		require.Nil(t, denied)
	}
	other, _, _ := h.admit(target.key(), target.Account+1, true, time.Now(), false, false)
	require.NotNil(t, other)
	g, ok := h.gate(target, true, time.Now())
	require.True(t, ok)
	require.True(t, g.AccountFault)
	_, due := h.due(target, time.Now())
	require.False(t, due)
	require.False(t, h.requestCheck(target, false, g.Epoch, time.Now()))
	require.True(t, h.requestCheck(target, true, g.Epoch, time.Now()))
	require.False(t, h.requestCheck(target, true, g.Epoch, time.Now()))
	g, due = h.due(target, time.Now())
	require.True(t, due)
	require.True(t, h.verify(target, g, p, time.Now(), func() bool { return true }))
	restored, _, _ := h.admit(target.key(), target.Account, true, time.Now(), false, false)
	require.NotNil(t, restored)
	require.NotEmpty(t, restored.lease)
	require.False(t, h.requestCheck(target, true, g.Epoch, time.Now()))
}
