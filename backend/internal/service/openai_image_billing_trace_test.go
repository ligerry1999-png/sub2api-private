package service

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestImageBillingReferences(t *testing.T) {
	const a = "58980c83-97ef-4763-88e9-61c1c4d29110"
	const b = "94ca5fb4-254c-44ea-aeaa-57877e00dae1"
	const one = "20261225010203000001123456789012345abcd"
	h := http.Header{}
	h.Add("X-Client-Request-ID", a+", "+b)
	h.Add("X-Client-Request-ID", b)
	h.Add("X-Request-ID", a)
	h.Add("X-OneAPI-Request-ID", one)
	h.Set("X-Authorization", a)
	h.Set("CF-Ray", "1234567890abcdef-LAX")
	// Hash the exact billing key, not a comma-joined chain and not an untyped UUID.
	require.ElementsMatch(t, []string{
		sha256Hex([]byte("client:" + a))[:24],
		sha256Hex([]byte("client:" + b))[:24],
		sha256Hex([]byte("local:" + a))[:24],
		sha256Hex([]byte(one))[:24],
	}, imageBillingReferences(h))
	require.Equal(t, []string{a + ", " + b, b}, h.Values("X-Client-Request-ID"))
	require.Empty(t, imageBillingReferences(nil))
	for _, bad := range []string{"api-key", "Bearer " + a, strings.Repeat(a+",", 10) + b, "not-an-id," + a, a + "\n" + b, strings.Repeat("a", 1025)} {
		h := http.Header{}
		h.Add("X-Client-Request-ID", bad)
		require.Empty(t, imageBillingReferences(h))
	}
}

func TestImageBillingAttemptTrace(t *testing.T) {
	const id = "58980c83-97ef-4763-88e9-61c1c4d29110"
	for _, code := range []int{200, 429, 524} {
		body := []byte(`{"model":"gpt-image-2","prompt":"private prompt"}`)
		c, _ := newOpenAIImagesTestContext(t, body)
		log, records := observer.New(zap.InfoLevel)
		ctx := logger.IntoContext(context.Background(), zap.New(log))
		c.Request = c.Request.WithContext(ctx)
		c.Request.Header.Set("X-Sub2API-Image-Job-ID", "imgjob_billing_001")
		response := openAIImagesJSONResponse()
		response.StatusCode = code
		response.Header.Del("X-Request-ID")
		if code != 524 {
			response.Header.Set("X-Client-Request-ID", id)
		} else {
			response.Header.Set("CF-Ray", "1234567890abcdef-LAX")
		}
		upstream := &httpUpstreamRecorder{resp: response}
		svc := newOpenAIImagesTestService(upstream)
		parsed, err := svc.ParseOpenAIImagesRequest(c, body)
		require.NoError(t, err)
		account := &Account{ID: 156, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "test-token", "base_url": "https://image-upstream.example/v1"}}
		result, err := svc.ForwardImages(ctx, c, account, body, parsed, "")
		if code == 200 {
			require.NoError(t, err)
			require.Equal(t, 1, result.ImageCount)
			require.Equal(t, id, result.UpstreamHeaders.Get("X-Client-Request-ID"))
		} else {
			require.Error(t, err)
		}
		started := records.FilterMessage("openai.images.upstream_attempt_started").All()
		ended := records.FilterMessage("openai.images.upstream_attempt_completed").All()
		require.Len(t, started, 1)
		require.Len(t, ended, 1)
		fields := ended[0].ContextMap()
		require.Equal(t, started[0].ContextMap()["upstream_attempt_id"], fields["upstream_attempt_id"])
		require.Equal(t, "imgjob_billing_001", fields["image_job_id"])
		if code == 524 {
			require.Empty(t, fields["billing_refs"])
			require.Equal(t, "1234567890abcdef-LAX", fields["timeout_ray"])
		} else {
			require.NotContains(t, fields, "timeout_ray")
			require.Equal(t, []any{sha256Hex([]byte("client:" + id))[:24]}, fields["billing_refs"])
		}
		require.Empty(t, upstream.lastReq.Header.Get("X-Client-Request-ID"))
		require.NotContains(t, fields, "prompt")
	}
}

func TestImageTimeoutRayRejectsAmbiguousHeaders(t *testing.T) {
	for _, values := range [][]string{nil, {"secret"}, {"1234567890abcdef-LAX", "1234567890abcdef-LAX"}} {
		require.Equal(t, zap.Skip(), imageTimeoutRay(524, http.Header{"Cf-Ray": values}))
	}
	require.Equal(t, zap.Skip(), imageTimeoutRay(200, http.Header{"Cf-Ray": {"1234567890abcdef-LAX"}}))
}
