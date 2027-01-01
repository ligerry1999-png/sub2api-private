//go:build unit

package service

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

// A capacity message can be copied from a downstream service even though
// its parent already accepted or charged this request.
func TestOrderedImageConflictingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"settled", 503, `{"error":{"message":"no available compatible accounts"},"data":{"charged":true,"billing":{"status":"settled"}}}`},
		{"nested task", 429, `{"error":{"message":"rate limit exceeded","data":{"task_id":"` + originID + `"}}}`},
		{"delivered", 503, `{"error":{"message":"no available compatible accounts"},"data":{"url":"https://example.test/image.png"}}`},
		{"accepted", 503, `{"error":{"message":"no available compatible accounts"},"data":{"accepted":true}}`},
		{"amount", 503, `{"error":{"message":"no available compatible accounts"},"charged_amount_cny":0.1}`},
		{"order in error", 503, `{"error":{"code":"no_available_accounts","data":{"order_id":"ord-1"}}}`},
		{"processing", 503, `{"status":"processing","error":{"message":"no available compatible accounts"}}`},
		{"conflicting flags", 503, `{"charged":false,"charged":true,"error":{"code":"no_available_accounts"}}`},
		{"same key inside error", 503, `{"error":{"charged":true,"charged":false,"code":"no_available_accounts"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &originScenario{t: t, postStatus: tc.code, responses: []string{tc.body}}
			_, err, unknown := testOrigin(t, o, nil, originContext(t), "/v1/images/generations")
			require.ErrorIs(t, err, errImageOriginUncertain)
			require.Equal(t, "true", unknown)
			require.False(t, ConfirmedImageRejection(&UpstreamFailoverError{StatusCode: tc.code, ResponseBody: []byte(tc.body)}))
		})
	}
}

func TestPrivateImageOrderHeadersVetoAllPurchases(t *testing.T) {
	for _, key := range []string{"X-Order-ID", "X-Amount-Paid", "X-Charged", "X-Billing-ID", "X-Receipt-ID", "X-Transaction-ID"} {
		t.Run(key, func(t *testing.T) {
			h := make(http.Header)
			h.Set(key, "paid123")
			require.False(t, ConfirmedImageRejection(&UpstreamFailoverError{StatusCode: 503, ResponseHeaders: h,
				ResponseBody: []byte(`{"error":{"code":"no_available_accounts"}}`)}))
			require.False(t, ReviewableImage400(h, []byte("Bad Request")))
			automatic, review := classifyImage524(h, []byte("timeout"), ImageOriginReceipt{}, true)
			require.False(t, automatic || review)
			automatic, review = imageTransportDisposition(502, h, []byte("bad gateway"))
			require.False(t, automatic || review)
		})
	}
}

type originChargeScenario struct {
	*originScenario
	responseOverride string
}

func (o originChargeScenario) Do(r *http.Request, proxy string, id int64, limit int) (*http.Response, error) {
	resp, err := o.originScenario.Do(r, proxy, id, limit)
	if resp != nil && len(o.paths) == 2 && o.responseOverride == "poll503" {
		resp.StatusCode = http.StatusServiceUnavailable
	}
	if resp != nil && ((len(o.paths) == 1 && o.responseOverride == "postCharge") ||
		(len(o.paths) == 2 && o.responseOverride == "pollCharge")) {
		resp.Header.Set("X-Charged", "true")
	}
	return resp, err
}

func TestOrderedImageAsyncChargeEvidence(t *testing.T) {
	const rate = `{` + originFields + `,"status":"failed","http_status":429,"error":{"type":"rate_limit_error"}}`
	billed := strings.Replace(originProcessing, `"status":`, `"billing":{"status":"settled"},"status":`, 1)
	for _, tc := range []struct {
		name             string
		replies          []string
		responseOverride string
		want             string
	}{
		{"submit header", []string{originProcessing, rate}, "postCharge", "hold"},
		{"submit settlement", []string{billed, rate}, "", "hold"},
		{"poll header", []string{originProcessing, rate}, "pollCharge", "hold"},
		{"intermediate poll", []string{originProcessing, billed, rate}, "", "hold"},
		{"intermediate 503 with charge", []string{originProcessing, billed, rate}, "poll503", "hold"},
		{"error receipt", []string{originProcessing, strings.Replace(rate, `"type":`, `"data":{"charged":true},"type":`, 1)}, "", "hold"},
		{"safe decline", []string{originProcessing, rate}, "", "switch"},
		{"transient poll then safe decline", []string{originProcessing, `{"error":{"message":"server busy"}}`, rate}, "poll503", "switch"},
		{"safety", []string{originProcessing, strings.Replace(rate, `"type":`, `"code":"content_policy_violation","type":`, 1)}, "", "refuse"},
		{"billed then delivered", []string{billed, originDone}, "", "deliver"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := originChargeScenario{&originScenario{t: t, postStatus: 202, responses: tc.replies}, tc.responseOverride}
				var saved *ImageOriginReceipt
				ctx, err := WithImageOriginJournal(originContext(t), nil, func(r *ImageOriginReceipt) error { saved = r; return nil })
				require.NoError(t, err)
				result, err, unknown := testOrigin(t, o, nil, ctx, "/v1/images/generations")
				require.Len(t, o.paths, len(tc.replies))
				switch tc.want {
				case "hold":
					require.ErrorIs(t, err, errImageOriginUncertain)
					require.Equal(t, "true", unknown)
					require.NotNil(t, saved)
					require.Equal(t, originID, saved.TaskID)
					// A worker restart may only poll the same order. A later
					// capacity error must not discard the earlier charge.
					raw, err := json.Marshal(saved)
					require.NoError(t, err)
					var restored ImageOriginReceipt
					require.NoError(t, json.Unmarshal(raw, &restored))
					resumed, err := WithImageOriginJournal(originContext(t), &restored, nil)
					require.NoError(t, err)
					again := &originScenario{t: t, responses: []string{rate}}
					_, err, _ = testOrigin(t, again, nil, resumed, "/v1/images/generations")
					require.ErrorIs(t, err, errImageOriginUncertain)
					require.Equal(t, []string{"GET /provider/v1/images/tasks/" + originID}, again.paths)
				case "switch":
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.True(t, ConfirmedImageRejection(failure))
					require.Nil(t, saved)
				case "refuse":
					var refused *OpenAIImagesUpstreamError
					require.ErrorAs(t, err, &refused)
					require.Equal(t, "content_policy_violation", refused.Code)
				case "deliver":
					require.NoError(t, err)
					require.Equal(t, 1, result.ImageCount)
				}
			})
		})
	}
}
