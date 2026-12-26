package service

import (
	"net/http"
	"regexp"
	"strings"

	"go.uber.org/zap"
)

var (
	imageRayID      = regexp.MustCompile("^[0-9a-fA-F]{16}-[A-Z]{3}$")
	imageLedgerUUID = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
	imageOneAPIID   = regexp.MustCompile(`^[A-Za-z0-9]{39}$`)
)

// A 524 can lose every origin header. A Ray ID helps the vendor investigate
// that timeout. It isn't unique, so keep it local and out of billing_refs.
func imageTimeoutRay(status int, h http.Header) zap.Field {
	if status == 524 {
		if ids := h.Values("CF-Ray"); len(ids) == 1 && imageRayID.MatchString(ids[0]) {
			return zap.String("timeout_ray", ids[0])
		}
	}
	return zap.Skip()
}

// imageBillingReferences records join keys on the physical attempt, including
// failed responses that never produce a usage row. Only a unique match in the
// supplier's statement can prove a debit. This never changes any billing ID,
// forward header, account setting, idempotency key or retry decision.
func imageBillingReferences(h http.Header) []string {
	var refs []string
	for _, spec := range []struct {
		name, prefix string
		valid        *regexp.Regexp
	}{
		{"X-Client-Request-ID", "client:", imageLedgerUUID},
		{"X-Request-ID", "local:", imageLedgerUUID},
		{"X-OneAPI-Request-ID", "", imageOneAPIID},
	} {
		// Cascaded gateways can return multiple fields or a comma-separated
		// chain. Reject a malformed or oversized chain in full.
		values := h.Values(spec.name)
		if len(values) == 0 || len(values) > 4 {
			continue
		}
		var tokens []string
		for _, value := range values {
			if len(value) > 256 {
				tokens = nil
				break
			}
			tokens = append(tokens, strings.Split(value, ",")...)
		}
		if len(tokens) > 4 {
			continue
		}
		seen := make(map[string]bool, len(tokens))
		first := len(refs)
		for _, token := range tokens {
			id := strings.Trim(token, " \t")
			if !spec.valid.MatchString(id) {
				refs = refs[:first]
				break
			}
			if !seen[id] {
				seen[id] = true
				refs = append(refs, sha256Hex([]byte(spec.prefix + id))[:24])
			}
		}
	}
	return refs
}
