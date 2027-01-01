package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

const (
	originPollWindow = 30 * time.Minute
	originTaskLimit  = 2 << 20 // Sub2API offloads images and returns a compact URL.
)

var (
	originTaskID    = regexp.MustCompile("^imgtask_[0-9a-f]{16}([0-9a-f]{16})?$")
	originRequestID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")
)

// ImageOriginReceipt is private job metadata. An empty TaskID means a POST
// might have left the process without a usable receipt. It never permits replay.
type ImageOriginReceipt struct {
	Host             string    `json:"host,omitempty"`
	ChargeEvidence   bool      `json:"charge_evidence,omitempty"`
	ReviewStatus     int       `json:"review_status,omitempty"`
	ReviewOnly       bool      `json:"review_only,omitempty"`
	TextOnly         bool      `json:"text_only,omitempty"`
	TransportFailure bool      `json:"transport_failure,omitempty"`
	NoReceiptTimeout bool      `json:"no_receipt_timeout,omitempty"`
	AccountID        int64     `json:"account_id"`
	Binding          string    `json:"binding"`
	TaskID           string    `json:"task_id,omitempty"`
	RequestID        string    `json:"request_id,omitempty"`
	Started          time.Time `json:"started"`
	Finalizing       bool      `json:"finalizing,omitempty"`
}

// CanResume permits status reads only within the original order's deadline.
// The account, origin and current credentials are checked again before GET.
func (r *ImageOriginReceipt) CanResume() bool {
	if r == nil || r.AccountID <= 0 || r.Binding == "" || !originTaskID.MatchString(r.TaskID) || r.Finalizing {
		return false
	}
	age := time.Since(r.Started)
	return age >= 0 && age < originPollWindow
}

type originJournalKey struct{}
type imageOriginJournal struct {
	previous *ImageOriginReceipt
	save     func(*ImageOriginReceipt) error
}

// WithImageOriginJournal is installed only by the authenticated internal job
// worker. A restart must never send a previous order to a new account.
func WithImageOriginJournal(ctx context.Context, previous *ImageOriginReceipt, save func(*ImageOriginReceipt) error) (context.Context, error) {
	if previous != nil {
		ids, _ := ctx.Value(orderedImagesKey{}).([]int64)
		allowed := false
		for _, id := range ids {
			if id == previous.AccountID {
				allowed = true
				break
			}
		}
		// Disabling new submissions must not discard a stored receipt. The
		// authenticated worker also verifies group membership, origin and
		// credential binding before its pinned GET in requestImageOrigin.
		if p := requestPlan(ctx); p != nil && !allowed {
			v, found := p.suppliers[previous.AccountID]
			allowed = found && v.Host == previous.Host
		}
		if !allowed || !previous.CanResume() {
			return ctx, errImageOriginUncertain
		}
		ctx = context.WithValue(ctx, orderedImagesKey{}, []int64{previous.AccountID})
	}
	return context.WithValue(ctx, originJournalKey{}, imageOriginJournal{previous, save}), nil
}

func (j imageOriginJournal) store(receipt *ImageOriginReceipt) error {
	if j.save == nil {
		return nil
	}
	return j.save(receipt)
}

func originTaskMatches(task ImageTask, id string) bool {
	return task.Object == "image.generation.task" && originTaskID.MatchString(id) &&
		(task.ID == id || task.TaskID == id) && (task.ID == "" || task.ID == id) && (task.TaskID == "" || task.TaskID == id)
}

// Derive both endpoints from the operator's validated base URL. A response's
// Location/poll_url is untrusted and must never receive an API key.
func originTaskRoot(req *http.Request) string {
	u := *req.URL
	if u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	for _, suffix := range []string{"/images/generations", "/images/edits"} {
		if strings.HasSuffix(u.Path, suffix) {
			u.Path = strings.TrimSuffix(u.Path, suffix) + "/images/tasks/"
			u.RawPath = ""
			return u.String()
		}
	}
	return ""
}

// Extract only a canonical task ID from a 202 receipt. Neither the authority
// nor any path in a response is ever used to construct the outgoing GET.
func originLocationID(req *http.Request, root string, resp *http.Response) string {
	values := resp.Header.Values("Location")
	if root == "" || resp.StatusCode != http.StatusAccepted || len(values) != 1 {
		return ""
	}
	for _, prefix := range []string{root, strings.TrimPrefix(root, "https://"+req.URL.Host)} {
		if id, ok := strings.CutPrefix(values[0], prefix); ok && originTaskID.MatchString(id) {
			return id
		}
	}
	return ""
}

func (s *OpenAIGatewayService) requestImageOrigin(ctx context.Context, c *gin.Context, account *Account, req *http.Request, proxyURL, endpoint string, ordered bool) (*http.Response, error) {
	if !ordered {
		return s.submitImageAttempt(ctx, c, account, req, proxyURL, endpoint, false)
	}
	j, _ := ctx.Value(originJournalKey{}).(imageOriginJournal)
	root := originTaskRoot(req)
	binding := sha256Hex([]byte(req.URL.String() + "\x00" + req.Header.Get("Authorization")))
	if prior := j.previous; prior != nil {
		if root == "" || prior.Binding != binding || prior.AccountID != account.ID {
			return nil, holdImageOrigin(c)
		}
		h := make(http.Header)
		if originRequestID.MatchString(prior.RequestID) {
			h.Set("X-Request-Id", prior.RequestID)
		}
		return s.pollImageOrigin(ctx, c, account, req, proxyURL, root, *prior, h)
	}
	if account.GetExtraString("private_image_task_mode") == "sub2api" {
		if root == "" {
			return nil, holdImageOrigin(c)
		}
		req.URL.Path += "/async"
		req.URL.RawPath = ""
	}
	receipt := ImageOriginReceipt{AccountID: account.ID, Host: imageHost(req.URL.String()), Binding: binding, Started: time.Now().UTC()}
	if err := j.store(&receipt); err != nil {
		return nil, holdImageOrigin(c)
	}
	resp, err := s.submitImageAttempt(ctx, c, account, req, proxyURL, endpoint, true)
	if err != nil {
		if err == errImageHeaderTimeout {
			expired := receipt
			expired.NoReceiptTimeout = true
			_ = j.store(&expired)
			return nil, holdImageHTTP(c, http.StatusRequestTimeout)
		}
		return nil, err
	}
	// Capture only the actual upstream status, before generic gateway error translation.
	if plan := requestPlan(ctx); plan != nil && resp.StatusCode >= 400 && resp.StatusCode < 600 {
		plan.lastStatus = resp.StatusCode
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		return resp, nil
	}
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, holdImageOrigin(c)
	}
	// Some gateways retain the original receipt even on an HTTP timeout.
	// Preserve normal handling of refusals and explicit pre-accept rejections.
	location := originLocationID(req, root, resp)
	raw, readErr := readOriginBody(resp)
	if readErr != nil && location == "" {
		return nil, holdImageOrigin(c)
	}
	var task ImageTask
	if location != "" && !json.Valid(raw) {
		// After receiving the acceptance header the connection may break
		// mid-JSON. Never accept a conflicting identifier from a partial body.
		for _, field := range []string{"id", "task_id"} {
			if v := gjson.GetBytes(raw, field); v.Exists() && v.String() != location {
				return nil, holdImageOrigin(c)
			}
		}
		task = ImageTask{TaskID: location, Object: "image.generation.task", Status: ImageTaskStatusProcessing}
	} else if json.Unmarshal(raw, &task) != nil || (!strings.HasPrefix(task.ID, "imgtask_") && task.TaskID == "" && task.Object != "image.generation.task") {
		if resp.StatusCode == http.StatusAccepted {
			return nil, holdImageOrigin(c)
		}
		if resp.StatusCode == http.StatusBadRequest && readErr == nil && location == "" && j.save != nil &&
			ctx.Value(textOnlyImageOriginKey{}) == true && textOnlyImageReply(resp, raw) {
			// Keep only the verified signal, never the upstream's free-form text.
			failed := receipt
			failed.TextOnly = true
			if j.store(&failed) != nil {
				return nil, holdImageHTTP(c, http.StatusBadRequest)
			}
			reply := &OpenAIImagesUpstreamError{StatusCode: http.StatusBadRequest, ErrorType: "invalid_request_error",
				Code: "upstream_text_reply", Message: "Upstream returned text without an image"}
			writeOpenAIImagesUpstreamErrorResponse(c, reply)
			return nil, reply
		}
		if resp.StatusCode == 400 && j.save != nil && ReviewableImage400(resp.Header, raw) {
			// The journal compares the prior receipt to the persisted copy.
			// Mutating it in place would discard the manual review evidence.
			review := receipt
			review.ReviewOnly, review.ReviewStatus = true, 400
			_ = j.store(&review)
			return nil, holdImageHTTP(c, 400)
		}
		automatic, review := imageTransportDisposition(resp.StatusCode, resp.Header, raw)
		if readErr == nil && (automatic || review) {
			failure := receipt
			failure.TransportFailure, failure.ReviewOnly = automatic, review
			recorded := j.save != nil && j.store(&failure) == nil
			logger.FromContext(ctx).Info("openai.images.transport_failure",
				zap.String("image_job_id", safeImageJobID(c)), zap.Int64("account_id", account.ID),
				zap.Int("upstream_status", resp.StatusCode), zap.Bool("recorded", recorded))
			return nil, holdImageHTTP(c, resp.StatusCode, resp.Header)
		}
		if resp.StatusCode == 524 && readErr == nil {
			_, scoped := ctx.Value(imageHealthKey{}).(imageHealthScope)
			eligible, review := classifyImage524(resp.Header, raw, receipt, scoped)
			recorded := false
			if eligible || review {
				expired := receipt
				expired.NoReceiptTimeout, expired.ReviewOnly = eligible, review
				recorded = j.save != nil && j.store(&expired) == nil
			}
			logger.FromContext(ctx).Info("openai.images.edge_timeout",
				zap.String("image_job_id", safeImageJobID(c)), zap.Int64("account_id", account.ID),
				zap.Int("body_bytes", len(raw)), zap.Bool("unreceipted", eligible), zap.Bool("review", review),
				zap.Bool("structured_524", len(raw) <= 4096 && gjson.GetBytes(raw, "cloudflare_error").Type == gjson.True), zap.Bool("recorded", recorded))
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return resp, nil
	}
	id := task.TaskID
	if id == "" {
		id = task.ID
	}
	if root == "" || (location != "" && location != id) || !originTaskMatches(task, id) ||
		task.Status != ImageTaskStatusProcessing || len(task.Result) > 0 || len(task.Error) > 0 || task.ImageURL != "" {
		return nil, holdImageOrigin(c)
	}
	accepted := receipt
	accepted.TaskID = id
	accepted.ChargeEvidence = imageChargeHeader(resp.Header) || imageAcceptanceEvidence(raw)
	if value := resp.Header.Get("X-Request-Id"); originRequestID.MatchString(value) {
		accepted.RequestID = value
	}
	if err := j.store(&accepted); err != nil {
		return nil, holdImageOrigin(c)
	}
	return s.pollImageOrigin(ctx, c, account, req, proxyURL, root, accepted, resp.Header)
}

// A transport trace alone does not authorize a new purchase. The original
// status and body have their own strict allowlist for each failure type.
func imageNoReceiptEvidence(h http.Header, raw []byte) bool {
	// A transport trace can accompany a timeout. Only ledger identifiers
	// or actual task references are evidence of a possible receipt.
	traces := h.Values("X-Request-Id")
	if imageRejectionHasReceipt(h, raw) || len(imageBillingReferences(h)) != 0 || len(traces) > 1 {
		return false
	}
	trace := strings.ToLower(strings.TrimSpace(h.Get("X-Request-Id")))
	if strings.Contains(trace, ",") || strings.HasPrefix(trace, "imgtask_") || strings.HasPrefix(trace, "imgjob_") {
		return false
	}
	for _, key := range []string{"X-Client-Request-ID", "X-OneAPI-Request-ID"} {
		if len(h.Values(key)) != 0 {
			return false
		}
	}
	if imageAcceptanceEvidence(raw) || orderedImageRefusal(raw) != nil {
		return false
	}
	for _, field := range []string{"task_id", "id", "error.id"} {
		if gjson.GetBytes(raw, field).Exists() {
			return false
		}
	}
	return true
}

func reviewableImage524(h http.Header, raw []byte) bool {
	if !imageNoReceiptEvidence(h, raw) {
		return false
	}
	text := strings.ToLower(strings.TrimSpace(string(raw)))
	switch text {
	case "", "a timeout occurred", "timeout":
		return true
	}
	ids := h.Values("CF-Ray")
	if len(ids) != 1 || !imageRayID.MatchString(ids[0]) {
		return false
	}
	// Do not match a number embedded in an arbitrary gateway exception.
	switch text {
	case "error code: 524", "cloudflare 524", "524: a timeout occurred", "524 a timeout occurred", "524", "error 524", "cloudflare error 524":
		return true
	}
	if strings.HasPrefix(text, "<") {
		for _, marker := range []string{"task_id", "job_id", "imgtask_", "imgjob_", "charged", "billing", "billed", "policy_violation", "content_policy", "content policy", "moderation", "safety policy", "审核", "扣费"} {
			if strings.Contains(text, marker) {
				return false
			}
		}
		return strings.Contains(text, "524") && strings.Contains(text, "a timeout occurred")
	}
	return edge524JSON.MatchString(text) || edge524NestedJSON.MatchString(text)
}

// Only recognize tightly bounded, complete timeout envelopes. A Cloudflare
// trace and byte count alone say nothing about billing or acceptance.
func classifyImage524(h http.Header, raw []byte, origin ImageOriginReceipt, scoped bool) (automatic, review bool) {
	if origin.TaskID != "" || origin.ChargeEvidence || origin.Finalizing || origin.ReviewOnly {
		return false, false
	}
	if reviewableImage524(h, raw) {
		// A plain timeout, a number or an HTML page lacks the binding
		// required for an automatic purchase, even on a new order.
		return false, true
	}
	ids := h.Values("CF-Ray")
	if len(ids) != 1 || !imageRayID.MatchString(ids[0]) || len(raw) > 4096 || !json.Valid(raw) || !imageNoReceiptEvidence(h, raw) {
		return false, false
	}
	if text, ok := transportMessage(raw, true); ok {
		switch text {
		case "gateway timeout", "upstream timeout", "a timeout occurred", "upstream timed out":
			return false, true
		}
	}
	obj := gjson.ParseBytes(raw)
	if !obj.IsObject() || hasDuplicateJSONObjectKeys(obj) || obj.Get("status").Raw != "524" {
		return false, false
	}
	if obj.Get("cloudflare_error").Exists() {
		// Only a new request bound to both the original task and page
		// can enter the existing no-receipt timeout path. Never reinterpret
		// a previously stored manual/unknown receipt based on its size.
		matched := structuredImage524(h, obj.Map(), origin)
		return scoped && matched, !scoped && matched
	}
	if !strings.EqualFold(obj.Get("title").String(), "A timeout occurred") {
		return false, false
	}
	for k, v := range obj.Map() {
		switch k {
		case "status", "title":
		case "type":
			if v.String() != "https://developers.cloudflare.com/support/troubleshooting/http-status-codes/cloudflare-5xx-errors/error-524/" {
				return false, false
			}
		case "detail":
			if !strings.EqualFold(v.String(), "The origin web server timed out responding to this request.") {
				return false, false
			}
		default:
			return false, false
		}
	}
	return false, true
}

// Full matches reject extra fields and duplicate keys, even when the last key looks safe.
const edge524Message = `"(error code: 524|cloudflare 524|524: a timeout occurred)"`

var (
	edge524JSON       = regexp.MustCompile(`^\{\s*"(error|message)"\s*:\s*` + edge524Message + `\s*\}$`)
	edge524NestedJSON = regexp.MustCompile(`^\{\s*"error"\s*:\s*\{\s*"message"\s*:\s*` + edge524Message + `\s*\}\s*\}$`)
)

func readOriginBody(resp *http.Response) ([]byte, error) {
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, originTaskLimit+1))
	if err != nil || len(raw) > originTaskLimit {
		return raw, errImageOriginUncertain
	}
	return raw, nil
}

func (s *OpenAIGatewayService) pollImageOrigin(ctx context.Context, c *gin.Context, account *Account, submit *http.Request, proxyURL, root string, receipt ImageOriginReceipt, headers http.Header) (*http.Response, error) {
	ctx, cancel := context.WithDeadline(ctx, receipt.Started.Add(originPollWindow))
	defer cancel()
	polls, failures := 0, 0
	outcome := "unknown"
	defer func() {
		logger.FromContext(c.Request.Context()).Info("openai.images.origin_lookup",
			zap.Int64("account_id", account.ID), zap.String("image_job_id", safeImageJobID(c)),
			zap.String("outcome", outcome), zap.Int("reads", polls),
			zap.Int64("elapsed_ms", time.Since(receipt.Started).Milliseconds()))
	}()
	delay := originRetryAfter(headers)
	for {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return nil, holdImageOrigin(c)
			case <-time.After(delay):
			}
		}
		if ctx.Err() != nil {
			return nil, holdImageOrigin(c)
		}
		polls++
		priorEvidence := receipt.ChargeEvidence
		task, retry, err := s.readImageOrigin(ctx, account, submit, proxyURL, root+receipt.TaskID, &receipt)
		// Keep polling for a deliverable result, but do not lose evidence
		// across an intermediate status or a worker restart.
		if !priorEvidence && receipt.ChargeEvidence {
			journal, _ := ctx.Value(originJournalKey{}).(imageOriginJournal)
			snapshot := receipt
			if journal.store(&snapshot) != nil {
				return nil, holdImageOrigin(c)
			}
		}
		delay = originPollDelay(time.Since(receipt.Started))
		if retry > delay {
			delay = retry
		}
		if err != nil {
			failures++
			if retry == 0 || failures >= 4 {
				return nil, holdImageOrigin(c)
			}
			continue
		}
		failures = 0
		if !originTaskMatches(task, receipt.TaskID) {
			return nil, holdImageOrigin(c)
		}
		switch task.Status {
		case ImageTaskStatusProcessing:
			if len(task.Error) > 0 || len(task.Result) > 0 || task.ImageURL != "" {
				return nil, holdImageOrigin(c)
			}
		case ImageTaskStatusFailed:
			if len(task.Result) > 0 || task.ImageURL != "" || !gjson.ParseBytes(task.Error).IsObject() {
				return nil, holdImageOrigin(c)
			}
			wrapped := append(append([]byte(`{"error":`), task.Error...), '}')
			if refusal := orderedImageRefusal(wrapped); refusal != nil {
				outcome = "refused"
				writeOpenAIImagesUpstreamErrorResponse(c, refusal)
				return nil, refusal
			}
			// A storage failure may come AFTER generation. Only an explicit
			// capacity rejection is proof that no image was commissioned.
			if !receipt.ChargeEvidence && rejectedImageTask(task.HTTPStatus, wrapped) {
				outcome = "rejected"
				return nil, &UpstreamFailoverError{StatusCode: task.HTTPStatus, Source: "private_image_task_rejected"}
			}
			return nil, holdImageOrigin(c)
		case ImageTaskStatusCompleted:
			images := gjson.GetBytes(task.Result, "data")
			if task.HTTPStatus != http.StatusOK || len(task.Error) > 0 || !images.IsArray() || len(images.Array()) == 0 ||
				gjson.GetBytes(task.Result, "error").Exists() {
				return nil, holdImageOrigin(c)
			}
			for _, item := range images.Array() {
				if _, ok := imageLogResultFromJSON([]byte(item.Raw)); !ok {
					return nil, holdImageOrigin(c)
				}
			}
			// Another worker must not finalize usage a second time if this
			// process is interrupted after returning the completed image.
			journal, _ := ctx.Value(originJournalKey{}).(imageOriginJournal)
			receipt.Finalizing = true
			if journal.store(&receipt) != nil {
				return nil, holdImageOrigin(c)
			}
			// Use the POST's identifiers for billing. Never treat a status GET
			// as another generated image or forward its request ID to the caller.
			h := headers.Clone()
			if h == nil {
				h = make(http.Header)
			}
			for _, k := range []string{"Location", "Retry-After", "Content-Length", "Content-Encoding", "Transfer-Encoding"} {
				h.Del(k)
			}
			h.Set("Content-Type", "application/json")
			outcome = "recovered"
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(bytes.NewReader(task.Result))}, nil
		default:
			return nil, holdImageOrigin(c)
		}
	}
}

func (s *OpenAIGatewayService) readImageOrigin(ctx context.Context, account *Account, submit *http.Request, proxyURL, endpoint string, receipt *ImageOriginReceipt) (ImageTask, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	ctx = WithHTTPUpstreamRedirectsDisabled(WithHTTPUpstreamProfile(ctx, HTTPUpstreamProfileOpenAI))
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ImageTask{}, 0, errImageOriginUncertain
	}
	r.Header.Set("Authorization", submit.Header.Get("Authorization"))
	r.Header.Set("Accept", "application/json")
	r.Header.Set("Cache-Control", "no-cache")
	if ua := submit.UserAgent(); ua != "" {
		r.Header.Set("User-Agent", ua)
	}
	resp, err := s.doOpenAIUpstream(r, proxyURL, account)
	if err != nil {
		return ImageTask{}, 3 * time.Second, errImageOriginUncertain
	}
	receipt.ChargeEvidence = receipt.ChargeEvidence || imageChargeHeader(resp.Header)
	retry := originRetryAfter(resp.Header)
	body, readErr := readOriginBody(resp)
	if resp.StatusCode != http.StatusOK {
		// Even a transient status response may report settlement. Never
		// let a later capacity error turn it into a free retry.
		receipt.ChargeEvidence = receipt.ChargeEvidence || imageAcceptanceEvidence(body)
		if resp.StatusCode == 429 || resp.StatusCode == 408 || resp.StatusCode >= 500 {
			if retry < 3*time.Second {
				retry = 3 * time.Second
			}
			return ImageTask{}, retry, errImageOriginUncertain
		}
		return ImageTask{}, 0, errImageOriginUncertain
	}
	if readErr != nil {
		return ImageTask{}, 3 * time.Second, readErr
	}
	var task ImageTask
	if err = json.Unmarshal(body, &task); err != nil {
		return ImageTask{}, 0, errImageOriginUncertain
	}
	if task.Status != ImageTaskStatusCompleted && imageAcceptanceEvidence(body) {
		receipt.ChargeEvidence = true
	}
	return task, retry, nil
}

func originPollDelay(elapsed time.Duration) time.Duration {
	switch {
	case elapsed >= 10*time.Minute:
		return 30 * time.Second
	case elapsed >= 5*time.Minute:
		return 15 * time.Second
	case elapsed >= time.Minute:
		return 6 * time.Second
	default:
		return 3 * time.Second
	}
}

func originRetryAfter(h http.Header) time.Duration {
	if n, err := strconv.Atoi(h.Get("Retry-After")); err == nil && n > 0 {
		return time.Duration(min(n, 60)) * time.Second
	}
	return 0
}
