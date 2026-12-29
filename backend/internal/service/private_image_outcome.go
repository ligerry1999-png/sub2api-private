package service

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const orderedImageHeaderWait = 210 * time.Second

type imageAttemptBody struct {
	io.ReadCloser
	ctx  context.Context
	wait orderedImageWait
}

func (b imageAttemptBody) Close() error {
	defer b.wait.cancel()
	return b.ReadCloser.Close()
}

// End the ordered chain without a failover error. The job worker consumes the
// header and records a non-retryable delivery failure instead of re-enqueuing.
var errImageHeaderTimeout = errors.New("image response header deadline reached")
var errImageOriginUncertain = errors.New("image origin outcome unknown; automatic regeneration skipped")

func holdImageOrigin(c *gin.Context) error {
	c.Header(OpenAIImagesOutcomeUnknownHeader, "true")
	return errImageOriginUncertain
}

func imageDialFailed(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// An intermediary can return an error after the origin accepted a paid POST.
// Allow a replacement on explicit rejection, never on generic gateway errors.
func orderedImageOutcomeUnknown(status int, body []byte) bool {
	if status >= 400 && (imageAcceptanceEvidence(body) || gjson.GetBytes(body, "task_id").Exists() || gjson.GetBytes(body, "error.task_id").Exists()) {
		return true
	}
	switch status {
	case http.StatusRequestTimeout, 499, http.StatusGatewayTimeout, 524:
		return true
	case http.StatusNoContent, http.StatusResetContent, http.StatusPartialContent:
		return true
	}
	if status >= 300 && status < 400 {
		return true
	}
	if status < 400 && len(body) > 4096 && !gjson.GetBytes(body, "error").Exists() && !gjson.GetBytes(body, "code").Exists() {
		return false // normal inline images can be many megabytes
	}
	hasOutput := gjson.GetBytes(body, "data.0").Exists() || gjson.GetBytes(body, "result.data.0").Exists()
	if hasOutput {
		return status >= 400
	}
	// A rejection and a settlement in the same envelope are contradictory.
	if strings.EqualFold(gjson.GetBytes(body, "billing.status").String(), "settled") ||
		gjson.GetBytes(body, "billed_amount_cny").Float() > 0 || gjson.GetBytes(body, "billing.charged_amount_cny").Float() > 0 {
		return true
	}
	code := strings.ToLower(extractUpstreamErrorCode(body))
	msg := strings.ToLower(extractUpstreamErrorMessage(body))
	if msg == "" && len(body) <= 4096 && !gjson.ValidBytes(body) {
		msg = strings.ToLower(strings.TrimSpace(string(body)))
	}
	kind := strings.ToLower(gjson.GetBytes(body, "error.type").String())
	signal := strings.NewReplacer("_", " ", "-", " ").Replace(code + " " + kind + " " + msg)
	for _, marker := range []string{"timeout", "timed out", "deadline exceeded", "connection reset", "unexpected eof", "outcome unknown", "delivery failed", "超时", "连接中断"} {
		if strings.Contains(signal, marker) {
			return true
		}
	}
	if status < 500 || orderedCapacityRejection(status, body) || isOpenAIImagesInsufficientBalance(body) {
		return false
	}
	switch code {
	case "no_available_accounts", "no_available_account", "no_available_channels", "no_available_upstream", "upstream_unavailable", "service_unavailable", "server_unavailable", "no_available_channel", "get_channel_failed", "model_not_found", "rate_limit_exceeded":
		return false
	}
	switch msg {
	case "upstream unavailable", "service unavailable", "service temporarily unavailable", "no available accounts", "no available channel", "服务暂时不可用":
		return false
	}
	return true
}

// Do not interpret a capacity message as a rejection when the envelope
// also contains evidence of work, output, reservation or settlement.
func imageAcceptanceEvidence(body []byte) bool {
	for _, field := range []string{"usage", "error.usage", "job_id", "error.job_id", "error.task_id", "result.task_id", "data.task_id", "output", "url", "b64_json", "data.0", "result.data.0", "image_url", "error.image_url", "accepted", "error.accepted", "charged", "error.charged", "billing", "error.billing", "billed_amount_cny", "error.billed_amount_cny"} {
		v := gjson.GetBytes(body, field)
		if v.Exists() && v.Type != gjson.Null && v.Type != gjson.False && !(v.Type == gjson.Number && v.Float() == 0) {
			return true
		}
	}
	return false
}

// A failed async job can represent a post-generation delivery failure.
// Only explicit pre-generation capacity errors release the saved order.
func rejectedImageTask(status int, wrapped []byte) bool {
	if orderedImageOutcomeUnknown(status, wrapped) {
		return false
	}
	kind := gjson.GetBytes(wrapped, "error.type").String()
	if status == http.StatusTooManyRequests && (kind == "rate_limit_error" || kind == "rate_limit_exceeded") {
		return true
	}
	if status != 502 && status != 503 {
		return false
	}
	switch gjson.GetBytes(wrapped, "error.code").String() {
	case "no_available_accounts", "no_available_account", "no_available_channel", "no_available_channels", "no_available_upstream":
		return true
	}
	return false
}

// Only exact pre-admission signals qualify. A prompt containing the word
// "overload", a policy decision or a generic proxy error is not evidence.
func orderedCapacityRejection(status int, raw []byte) bool {
	if (status != 400 && status != 503) || !gjson.ValidBytes(raw) || !gjson.GetBytes(raw, "error").IsObject() {
		return false
	}
	code := strings.ToLower(gjson.GetBytes(raw, "error.code").String())
	switch code {
	case "no_available_account", "no_available_accounts", "no_available_channel", "no_available_channels", "no_available_upstream":
		return true
	case "", "api_error", "overloaded_error", "server_overloaded":
		switch strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(raw))) {
		case "当前系统过载，如果高密集排队，请稍后重试", "server is overloaded", "model is overloaded, please retry later":
			return true
		}
	}
	return false
}
