//go:build unit

package handler

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOrderedImageRejectionsEscapeOnce(t *testing.T) {
	ids := []int64{101, 102, 103}
	routes := map[string][]int64{"gpt-image-1": ids}
	for _, tc := range []struct {
		code int
		msg  string
	}{{401, "invalid_api_key"}, {402, "insufficient_quota"}, {403, "insufficient_quota"}, {429, "too many requests"}, {502, "upstream unavailable"}, {503, "No available compatible accounts"}} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			u := &openAIImagesFailoverHTTPUpstream{respond: func(int64) (*http.Response, error) {
				return imageRefusalReply(tc.code, fmt.Sprintf(`{"error":{"message":%q}}`, tc.msg)), nil
			}}
			rec, usage := runImageChain(t, routes, ids, 10, u)
			require.Equal(t, ids, u.calls())
			require.Equal(t, 503, rec.Code)
			require.Empty(t, usage)
			require.Empty(t, rec.Header().Get(service.OpenAIImagesDeliveryFailureHeader))
			require.Empty(t, rec.Header().Get(service.OpenAIImagesOutcomeUnknownHeader))
			typ, retry := classifyOpenAIImageJobFailure(rec.Code, rec.Body.String(), nil)
			require.Equal(t, "service_unavailable", typ)
			require.False(t, retry)
			require.False(t, isRetryableLocalImageJobCapacity(rec.Code, rec.Body.String()))
		})
	}
	t.Run("remaining accounts absent", func(t *testing.T) {
		u := &openAIImagesFailoverHTTPUpstream{respond: func(int64) (*http.Response, error) {
			return imageRefusalReply(429, `{"error":{"message":"too many requests"}}`), nil
		}}
		rec, _ := runImageChain(t, routes, ids[:1], 10, u)
		require.Equal(t, ids[:1], u.calls())
		require.Equal(t, orderedImageRejectedBody, rec.Body.String())
	})
}

func imageRefusalReply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestOrderedImageNeverRelabelsUncertainAsDeclined(t *testing.T) {
	ids := []int64{101, 102, 103}
	routes := map[string][]int64{"gpt-image-1": ids}
	for _, tc := range []struct {
		name   string
		code   int
		body   string
		header string
		calls  int
	}{
		{"timeout", 524, "A timeout occurred", "", 1},
		{"generic gateway", 520, "Unknown Error", "", 1},
		{"gateway fault", 502, `{"error":{"message":"bad gateway"}}`, "", 1},
		{"conflicting user error", 503, `{"error":{"type":"invalid_request_error","message":"No available compatible accounts"}}`, "", 1},
		{"ambiguous refusal", 503, `{"error":{"message":"No available compatible accounts"},"usage":{"tokens":10}}`, "", 1},
		{"task", 429, `{"error":{"message":"too many requests"},"task_id":"task-x"}`, "", 1},
		{"refusal", 502, `{"error":{"code":"content_policy_violation","message":"upstream unavailable"}}`, "", 1},
		{"request", 400, `{"error":{"message":"invalid prompt"}}`, "", 1},
		{"receipt", 401, `{"error":{"message":"invalid_api_key"}}`, "X-Task-ID", 1},
		{"bill", 402, `{"error":{"message":"insufficient_quota"}}`, "X-Billing-ID", 1},
		{"location", 503, `{"error":{"message":"No available compatible accounts"}}`, "Location", 1},
		{"empty first response", 200, `{"data":[]}`, "", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &openAIImagesFailoverHTTPUpstream{respond: func(id int64) (*http.Response, error) {
				if id != ids[0] {
					return imageRefusalReply(429, `{"error":{"message":"too many requests"}}`), nil
				}
				r := imageRefusalReply(tc.code, tc.body)
				if tc.header != "" {
					r.Header.Set(tc.header, "existing-receipt")
				}
				return r, nil
			}}
			rec, usage := runImageChain(t, routes, ids, 10, u)
			require.Empty(t, usage)
			require.Equal(t, ids[:tc.calls], u.calls())
			require.NotEqual(t, orderedImageRejectedBody, rec.Body.String())
			typ, _ := classifyOpenAIImageJobFailure(rec.Code, rec.Body.String(), nil)
			require.NotEqual(t, "service_unavailable", typ)
		})
	}
}
