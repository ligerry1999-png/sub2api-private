package service

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// A proxy trace is a reconciliation key, never evidence of a refund.
// Only a complete, recognizable transport failure can offer a delayed repair.
// The legacy 524 edge rule and standard client errors retain their own gates.
func imageTransportDisposition(status int, h http.Header, raw []byte) (automatic, review bool) {
	unknownClient := status >= 400 && status < 500 && http.StatusText(status) == ""
	if status == 524 || status >= 600 || (status < 500 && status != 408 && !unknownClient) || len(raw) > 1024 {
		return false, false
	}
	for _, key := range []string{"Location", "Content-Location", "X-Task-ID", "X-Job-ID", "X-Billing-ID", "X-Charged", "X-Usage", "X-Image-URL", "X-Request-Cost", "Operation-Location", "X-Upstream-Request-ID"} {
		if len(h.Values(key)) != 0 {
			return false, false
		}
	}
	for _, key := range []string{"X-Request-ID", "X-Client-Request-ID", "X-OneAPI-Request-ID"} {
		if ids := h.Values(key); len(ids) > 0 {
			if len(ids) != 1 || len(imageBillingReferences(http.Header{http.CanonicalHeaderKey(key): ids})) != 1 || strings.Contains(ids[0], ",") {
				return false, false
			}
		}
	}
	text := strings.ToLower(strings.TrimSpace(string(raw)))
	// Only an empty or explicitly transient gateway response may enter
	// the separate capped replacement path. Never replay the original POST.
	gateway := status == 502 || status == 503 || status == 504 || status == 520
	if gateway && !orderedImageOutcomeUnknown(status, raw) {
		return false, false // explicit pre-admission rejection: continue ordered failover
	}
	if text == "" && gateway {
		return true, false
	}
	if text == "" {
		// No diagnostic body. Require a trace for human reconciliation.
		return false, len(imageBillingReferences(h)) != 0
	}
	if strings.HasPrefix(text, "{") {
		var valid bool
		text, valid = transportMessage(raw, true)
		if !valid {
			return false, false
		}
	}
	if gateway {
		switch text {
		case "upstream service temporarily unavailable", "the origin web server returned an invalid or incomplete response.":
			return true, false
		}
	}
	switch text {
	case "upstream request failed", "gateway timeout", "bad gateway", "upstream timeout", "upstream timed out", "connection reset by peer", "upstream connection reset", "deadline exceeded", "unexpected eof":
		return true, false
	}
	return false, false
}

// Reject extra fields and duplicate keys even when the last value looks safe.
// Limit nesting to the optional error object. Never persist provider text.
func transportMessage(raw []byte, outer bool) (string, bool) {
	if !json.Valid(raw) {
		return "", false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return "", false
	}
	seen := map[string]bool{}
	var message string
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] {
			return "", false
		}
		seen[key] = true
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return "", false
		}
		var v string
		if key == "error" && outer && len(value) > 0 && value[0] == '{' {
			if message != "" {
				return "", false
			}
			message, ok = transportMessage(value, false)
			if !ok {
				return "", false
			}
			continue
		}
		if json.Unmarshal(value, &v) != nil || strings.TrimSpace(v) == "" {
			return "", false
		}
		v = strings.ToLower(strings.TrimSpace(v))
		switch key {
		case "error", "message":
			if message != "" || (key == "error" && !outer) {
				return "", false
			}
			message = v
		case "type", "code":
			switch v {
			case "upstream_error", "server_error", "gateway_error", "service_unavailable", "gateway_timeout", "upstream_timeout", "bad_gateway":
			default:
				return "", false
			}
		default:
			return "", false
		}
	}
	return message, message != ""
}
