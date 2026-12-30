package service

import (
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// ConfirmedImageRejection is intentionally narrower than the set of responses
// for which the gateway can try another account. A final paid fallback outside
// the gateway is safe only when *every* preceding attempt was rejected.
func ConfirmedImageRejection(f *UpstreamFailoverError) bool {
	if f == nil {
		return false
	}
	switch f.Source {
	case "private_image_transport": // unsuccessful dial, no HTTP request sent
		return true
	case "private_image_task_rejected": // terminal asynchronous capacity refusal
		return true
	}
	b := f.ResponseBody
	if orderedImageRefusal(b) != nil || orderedImageOutcomeUnknown(f.StatusCode, b) || imageAcceptanceEvidence(b) || len(b) > 4096 {
		return false
	}
	if f.Source == "private_image_capacity" || f.Reason == OpenAIImagesInsufficientBalanceReason {
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(b)))
	if !gjson.ValidBytes(b) {
		msg = strings.ToLower(strings.TrimSpace(string(b)))
	}
	code := strings.ToLower(extractUpstreamErrorCode(b))
	kind := strings.ToLower(gjson.GetBytes(b, "error.type").String())
	switch f.StatusCode {
	case 401:
		return code == "invalid_api_key" || msg == "invalid_api_key" || msg == "invalid api key" || msg == "unauthorized" || kind == "authentication_error"
	case 402, 403:
		return code == "insufficient_quota" || msg == "insufficient_quota" || msg == "insufficient quota" || msg == "insufficient balance"
	case 429:
		return msg == "too many requests" || msg == "rate limit exceeded" || kind == "rate_limit_error" || code == "rate_limit_exceeded" || code == "insufficient_quota"
	case 502, 503:
		// orderedImageOutcomeUnknown already required an exact refusal signal.
		return true
	}
	return false
}

// Unlike a normal 202 Location or task ID, an explicit charge precludes
// another paid submission even if the final poll reports a capacity error.
func imageChargeHeader(header http.Header) bool {
	for _, name := range []string{"X-Billing-ID", "X-Charged", "X-Usage", "X-Image-URL", "X-Request-Cost"} {
		if len(header.Values(name)) != 0 {
			return true
		}
	}
	return false
}

// Receipt or billing metadata wins over a contradictory error message.
// X-Request-ID and similar trace keys alone do not identify a paid order.
func imageRejectionHasReceipt(header http.Header, body []byte) bool {
	if imageChargeHeader(header) {
		return true
	}
	for _, name := range []string{"Location", "Content-Location", "X-Task-ID", "X-Job-ID", "Operation-Location", "X-Upstream-Request-ID"} {
		if len(header.Values(name)) != 0 {
			return true
		}
	}
	for _, name := range []string{"id", "error.id", "result", "data.id", "data.job_id", "error.data.0", "error.output", "error.url", "error.b64_json", "error.result"} {
		if gjson.GetBytes(body, name).Exists() {
			return true
		}
	}
	return false
}
