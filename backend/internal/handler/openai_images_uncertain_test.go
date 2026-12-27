//go:build unit

package handler

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOrderedImageUncertainStopsBeforePaidFallback(t *testing.T) {
	for i, tc := range []struct {
		name   string
		status int
		body   string
		err    error
		safe   bool
	}{
		{"origin may still render after 524", 524, "gateway timeout", nil, false},
		{"gateway timeout", 504, "gateway timeout", nil, false},
		{"ambiguous wrapped timeout", 503, "{\"error\":{\"type\":\"UPSTREAM_TIMEOUT\",\"code\":\"service_unavailable\"}}", nil, false},
		{"temporary error with a paid result", 502, `{"error":{"message":"upstream unavailable"},"data":[{"url":"https://example.invalid/maybe.png"}]}`, nil, false},
		{"settled but empty", 200, `{"data":[],"billing":{"status":"settled","credits":1}}`, nil, false},
		{"plain timeout wrapped as unavailable", 200, "service temporarily unavailable: gateway timeout", nil, false},
		{"timeout while waiting for headers", 0, "", context.DeadlineExceeded, false},
		{"server closed after submit", 0, "", io.ErrUnexpectedEOF, false},
		{"incomplete accepted response", 202, "{}", nil, false},
		{"dial failed before sending", 0, "", &net.OpError{Op: "dial", Err: context.DeadlineExceeded}, true},
		{"rate limit", 429, "too many requests", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := int64(30000 + i*2)
			ids := []int64{first, first + 1}
			upstream := &openAIImagesFailoverHTTPUpstream{respond: func(id int64) (*http.Response, error) {
				if id == first && tc.err != nil {
					return nil, tc.err
				}
				status, body := tc.status, tc.body
				if id != first {
					status = http.StatusOK
					body = "{\"data\":[{\"b64_json\":\"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2XkAAAAASUVORK5CYII=\"}]}"
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}}
			rec, usage := runImageChain(t, map[string][]int64{"gpt-image-1": ids}, ids, 10, upstream)
			if tc.safe {
				require.Equal(t, ids, upstream.calls())
				require.Equal(t, http.StatusOK, rec.Code)
				require.Len(t, usage, 1)
				require.Empty(t, rec.Header().Get(service.OpenAIImagesOutcomeUnknownHeader))
				return
			}
			require.Equal(t, ids[:1], upstream.calls())
			require.GreaterOrEqual(t, rec.Code, 400)
			require.Equal(t, "true", rec.Header().Get(service.OpenAIImagesOutcomeUnknownHeader))
			require.Empty(t, usage)
		})
	}
}
