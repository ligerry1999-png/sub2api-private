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
	if status < 500 || isOpenAIImagesInsufficientBalance(body) {
		return false
	}
	switch code {
	case "upstream_unavailable", "service_unavailable", "server_unavailable", "no_available_channel", "get_channel_failed", "model_not_found", "rate_limit_exceeded":
		return false
	}
	switch msg {
	case "upstream unavailable", "service unavailable", "service temporarily unavailable", "no available accounts", "no available channel", "服务暂时不可用":
		return false
	}
	return true
}
