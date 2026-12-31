package service

import (
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// Cloudflare's structured error pages have 17 fields, including an instance
// bound to CF-Ray. This recognizes a timeout for manual review only. The
// origin can still complete or charge. Never interpret retryable as a refund.
// https://developers.cloudflare.com/fundamentals/reference/error-responses/
// Caller already checked the 524 status, size, Ray format, duplicate fields
// and conflicting receipt, settlement or moderation evidence.
func structuredImage524(h http.Header, f map[string]gjson.Result, origin ImageOriginReceipt) bool {
	if len(f) != 17 || origin.Host == "" || origin.Started.IsZero() || origin.TaskID != "" || origin.ChargeEvidence ||
		len(h.Values("Content-Type")) != 1 || len(h.Values("Retry-After")) != 1 || h.Get("Retry-After") != "120" {
		return false
	}
	// An unrecognized vendor header may identify a paid order. Only allow
	// standard browser security extensions on this particular edge response.
	for k := range h {
		name := http.CanonicalHeaderKey(k)
		if strings.HasPrefix(name, "X-") && name != "X-Frame-Options" && name != "X-Content-Type-Options" && name != "X-Xss-Protection" {
			return false
		}
	}
	media, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil || (media != "application/json" && media != "application/problem+json") {
		return false
	}
	ray, _, _ := strings.Cut(h.Get("CF-Ray"), "-")
	if f["error_code"].Raw != "524" || f["retry_after"].Raw != "120" ||
		f["cloudflare_error"].Type != gjson.True || f["retryable"].Type != gjson.True || f["owner_action_required"].Type != gjson.True ||
		f["type"].Str != "https://developers.cloudflare.com/support/troubleshooting/http-status-codes/cloudflare-5xx-errors/error-524/" ||
		f["title"].Str != "Error 524: A timeout occurred" || f["error_name"].Str != "origin_response_timeout" ||
		f["error_category"].Str != "origin" || f["zone"].Str != origin.Host || f["instance"].Str != ray || f["ray_id"].Str != ray {
		return false
	}
	stamp, err := time.Parse(time.RFC3339, f["timestamp"].Str)
	if err != nil || stamp.Before(origin.Started.Add(-time.Minute)) || stamp.After(time.Now().Add(time.Minute)) {
		return false
	}
	detail, advice, footer := f["detail"].Str, f["what_you_should_do"].Str, f["footer"].Str
	return strings.HasPrefix(detail, "The origin web server ") && strings.Contains(strings.ToLower(detail), "timeout") && strings.HasSuffix(detail, " to respond.") &&
		strings.HasPrefix(advice, "**Wait and retry.** ") && strings.Contains(advice, "120 seconds") && strings.HasSuffix(advice, " origin.") &&
		strings.HasPrefix(footer, "This error was generated ") && strings.Contains(footer, "Cloudflare") && strings.HasSuffix(footer, "website owner.") &&
		!conflictingImage524Text.MatchString(detail+" "+advice+" "+footer)
}

// These fields contain English prose only. Reject extra links, identifiers,
// escaped non-text values and conflicting guidance even in a familiar envelope.
var conflictingImage524Text = regexp.MustCompile(`(?i)[^a-z0-9 .,*-]|charge|bill|usage|debit|cost|pay|paid|price|fee|credit|settle|refund|accept|order|task|job|image|policy|refus|reject|moderation|safety`)
