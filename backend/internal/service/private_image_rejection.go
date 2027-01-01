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
	declined, _ := classifyImageRejection(f)
	return declined
}

// Keep account health and safe failover on the same evidence. A bare
// authentication failure does not establish a broken key.
func classifyImageRejection(f *UpstreamFailoverError) (declined, accountFault bool) {
	if f == nil {
		return false, false
	}
	switch f.Source {
	case "private_image_transport": // unsuccessful dial, no HTTP request sent
		return true, false
	case "private_image_task_rejected": // terminal asynchronous capacity refusal
		return true, false
	}
	b := f.ResponseBody
	if len(b) > 4096 || imageRejectionHasReceipt(f.ResponseHeaders, b) || orderedImageRefusal(b) != nil || orderedImageOutcomeUnknown(f.StatusCode, b) {
		return false, false
	}
	if f.Source == "private_image_capacity" || f.Reason == OpenAIImagesInsufficientBalanceReason {
		return true, f.Reason == OpenAIImagesInsufficientBalanceReason
	}
	msg := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(b)))
	if !gjson.ValidBytes(b) {
		msg = strings.ToLower(strings.TrimSpace(string(b)))
	}
	code := strings.ToLower(extractUpstreamErrorCode(b))
	kind := strings.ToLower(gjson.GetBytes(b, "error.type").String())
	badKey := code == "invalid_api_key" || msg == "invalid_api_key" || msg == "invalid api key"
	noFunds := code == "insufficient_quota" || msg == "insufficient_quota" || msg == "insufficient quota" || msg == "insufficient balance"
	if ((f.StatusCode == 401 || f.StatusCode == 403) && badKey) ||
		((f.StatusCode == 402 || f.StatusCode == 403 || f.StatusCode == 429) && noFunds) {
		return true, true
	}
	switch f.StatusCode {
	case 401:
		return msg == "unauthorized" || kind == "authentication_error", false
	case 429:
		return msg == "too many requests" || msg == "rate limit exceeded" || kind == "rate_limit_error" || code == "rate_limit_exceeded", false
	case 502, 503:
		// orderedImageOutcomeUnknown already required an exact refusal signal.
		return true, false
	}
	return false, false
}

// Unlike a normal 202 Location or task ID, an explicit charge precludes
// another paid submission even if the final poll reports a capacity error.
func imageChargeHeader(header http.Header) bool {
	for _, name := range []string{"X-Billing-ID", "X-Charged", "X-Usage", "X-Image-URL", "X-Request-Cost",
		"X-Order-ID", "Order-ID", "X-Amount-Paid", "X-Charged-Amount", "X-Transaction-ID", "X-Payment-ID", "X-Receipt-ID"} {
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
	// Only test states in a would-be refusal, not a valid async poll.
	for _, name := range []string{"status", "state", "data.status", "error.status", "error.data.status"} {
		switch strings.ToLower(gjson.GetBytes(body, name).String()) {
		case "accepted", "submitted", "processing", "pending", "queued", "running", "in_progress", "completed", "succeeded", "success", "paid", "settled":
			return true
		}
	}
	return false
}

// ReviewableImage400 recognizes a generic bad request with no diagnosis.
// Only a short, empty-of-evidence envelope may be offered for human review.
// Never infer non-acceptance, authorize a retry or bypass a specific refusal.
func ReviewableImage400(h http.Header, raw []byte) bool {
	if len(raw) > 1024 || imageRejectionHasReceipt(h, raw) || imageAcceptanceEvidence(raw) || orderedImageRefusal(raw) != nil || orderedCapacityRejection(400, raw) {
		return false
	}
	text := strings.TrimSpace(strings.ToLower(string(raw)))
	if text == "" || text == "bad request" || text == "upstream request failed" {
		return true
	}
	if !gjson.ValidBytes(raw) || hasDuplicateJSONObjectKeys(gjson.ParseBytes(raw)) {
		return false
	}
	root := gjson.ParseBytes(raw)
	if !root.IsObject() || len(root.Map()) != 1 || !root.Get("error").IsObject() || hasDuplicateJSONObjectKeys(root.Get("error")) {
		return false
	}
	fields := root.Get("error").Map()
	if len(fields) == 0 {
		return false
	}
	for key, v := range fields {
		if key != "type" && key != "code" && key != "message" || v.Type != gjson.String {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(v.Str)) {
		case "bad request", "invalid_request", "invalid_request_error", "invalid request", "api_error", "upstream_error", "upstream request failed", "upstream returned 400", "400 bad request":
		default:
			return false
		}
	}
	return true
}
