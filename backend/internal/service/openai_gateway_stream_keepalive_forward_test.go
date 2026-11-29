package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// keepaliveForwardBody holds the upstream stream open until the gateway closes it.
type keepaliveForwardBody struct {
	io.ReadCloser
	closed chan struct{}
	once   sync.Once
}

func (b *keepaliveForwardBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return b.ReadCloser.Close()
}

// stalledKeepaliveResponse returns an upstream response that sends the preamble and the given
// keepalive frames, then produces no semantic output until it is closed.
func stalledKeepaliveResponse(frames ...string) *http.Response {
	pr, pw := io.Pipe()
	body := &keepaliveForwardBody{ReadCloser: pr, closed: make(chan struct{})}
	go func() {
		defer func() { _ = pw.Close() }()
		_, _ = pw.Write([]byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_stalled\"}}\n\n"))
		_, _ = pw.Write([]byte("data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_stalled\"}}\n\n"))
		for _, frame := range frames {
			_, _ = pw.Write([]byte(frame))
		}
		select {
		case <-body.closed:
		case <-time.After(5 * time.Second):
		}
	}()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":                   []string{"text/event-stream"},
			"X-Request-Id":                   []string{"request-stalled"},
			"X-Ratelimit-Remaining-Requests": []string{"1"},
		},
		Body: body,
	}
}

func newKeepaliveForwardService(firstOutputTimeoutSeconds int) *OpenAIGatewayService {
	cfg := &config.Config{Gateway: config.GatewayConfig{
		OpenAIFirstOutputTimeoutSeconds: firstOutputTimeoutSeconds,
		MaxLineSize:                     defaultMaxLineSize,
	}}
	return &OpenAIGatewayService{cfg: cfg, responseHeaderFilter: compileResponseHeaderFilter(cfg)}
}

func newKeepaliveForwardContext() (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	return c, rec
}

const (
	upstreamKeepaliveData  = `data: {"type":"keepalive","sequence_number":3}`
	upstreamKeepaliveEvent = "event: keepalive\n" + upstreamKeepaliveData + "\n\n"
)

// An attempt with no staged account headers can forward complete heartbeat
// frames early. Its preamble stays staged until semantic output.
func TestOpenAINativeStreamForwardsUpstreamKeepaliveBeforeFirstOutput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame string
	}{
		{"event_and_data", upstreamKeepaliveEvent},
		{"data_only", upstreamKeepaliveData + "\n\n"},
		{"metadata_before_and_after_data", "id: 7\nevent: keepalive\n" + upstreamKeepaliveData + "\nretry: 1000\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newKeepaliveForwardService(1)
			c, rec := newKeepaliveForwardContext()
			response := stalledKeepaliveResponse(tc.frame)
			response.Header = http.Header{"Content-Type": {"text/event-stream"}}
			_, err := svc.handleStreamingResponse(c.Request.Context(), response, c,
				&Account{ID: 1, Platform: PlatformOpenAI}, time.Now(), "model", "model")

			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr, "no semantic output: the first-output timeout must fail over")
			require.Equal(t, tc.frame, rec.Body.String(), "only the upstream keepalive event reaches the client, verbatim")
			require.Equal(t, -1, OpenAICompactKeepaliveAdjustedWrittenSize(c), "keepalive bytes are not client output")
			require.Empty(t, rec.Result().Header.Values("X-Request-Id"), "account headers stay private before output")
			require.Empty(t, rec.Result().Header.Values("X-Ratelimit-Remaining-Requests"))
		})
	}
}

func TestOpenAINativeStreamClassifiesKeepaliveAtEventBoundary(t *testing.T) {
	for _, tc := range []struct{ name, frame string }{
		{"leading fields", "event: keepalive\nevent: response.output_text.delta\ndata: {\"delta\":\"first words\"}\n\n"},
		{"trailing field", "event: keepalive\ndata: {\"delta\":\"first words\"}\nevent: response.output_text.delta\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := newKeepaliveForwardService(1)
			c, rec := newKeepaliveForwardContext()
			stream := tc.frame + "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_same_attempt\"}}\n\n"
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(stream))}
			result, err := service.handleStreamingResponse(c.Request.Context(), resp, c,
				&Account{ID: 1, Platform: PlatformOpenAI}, time.Now(), "model", "model")

			require.NoError(t, err)
			require.NotNil(t, result.firstTokenMs)
			require.Contains(t, rec.Body.String(), "first words")
			require.Equal(t, rec.Body.Len(), OpenAICompactKeepaliveAdjustedWrittenSize(c))
		})
	}
}

func TestOpenAINativeStreamKeepaliveRetainsTurnStateOnSuccess(t *testing.T) {
	svc := newKeepaliveForwardService(0)
	c, rec := newKeepaliveForwardContext()
	headers := make(http.Header)
	headers.Set(openAICodexTurnStateHeader, "turn-state")
	stream := upstreamKeepaliveEvent +
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\"}}\n\n"
	resp := &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader(stream))}
	_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c,
		&Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, time.Now(), "model", "model")
	require.NoError(t, err)
	require.Equal(t, "turn-state", rec.Result().Header.Get(openAICodexTurnStateHeader))
	require.Contains(t, rec.Body.String(), upstreamKeepaliveEvent)
}

func TestOpenAINativeStreamKeepaliveRetainsSuccessAttemptHeaders(t *testing.T) {
	service := newKeepaliveForwardService(0)
	c, rec := newKeepaliveForwardContext()
	stream := upstreamKeepaliveEvent +
		`data: {"type":"response.output_text.delta","delta":"hello"}` + "\n\n" +
		`data: {"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
	headers := http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {"winning-request"}}
	resp := &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader(stream))}
	_, err := service.handleStreamingResponse(t.Context(), resp, c,
		&Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, time.Now(), "model", "model")
	require.NoError(t, err)
	require.Equal(t, "winning-request", rec.Result().Header.Get("X-Request-Id"))
	require.True(t, strings.HasPrefix(rec.Body.String(), upstreamKeepaliveEvent))
	require.Contains(t, rec.Body.String(), `"delta":"hello"`)
}

func TestOpenAINativeStreamKeepalivePreservesFramingForPassthroughError(t *testing.T) {
	svc := newKeepaliveForwardService(0)
	c, rec := newKeepaliveForwardContext()
	rule := newNonFailoverPassthroughRule(http.StatusBadRequest, "context_length_exceeded", http.StatusBadRequest, "Please shorten the input")
	rule.Platforms = []string{PlatformOpenAI}
	ruleService := &ErrorPassthroughService{}
	ruleService.setLocalCache([]*model.ErrorPassthroughRule{rule})
	BindErrorPassthroughService(c, ruleService)
	stream := upstreamKeepaliveEvent +
		`data: {"type":"response.failed","response":{"error":{"code":"context_length_exceeded","message":"Input exceeds the context window"}}}` + "\n\n"
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(stream))}
	_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c,
		&Account{ID: 1, Platform: PlatformOpenAI}, time.Now(), "model", "model")
	require.ErrorContains(t, err, "passthrough rule matched")
	require.True(t, IsResponseCommitted(c))
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, strings.HasPrefix(rec.Body.String(), upstreamKeepaliveEvent+"event: response.failed\ndata: "))
	require.Contains(t, rec.Body.String(), "Please shorten the input")
}

// After a pre-output failover the next account's stream continues the same response: the client
// sees the first account's keepalive, then the second account's complete stream from its start.
func TestOpenAINativeStreamKeepaliveThenFailoverContinuesWithNextAccount(t *testing.T) {
	svc := newKeepaliveForwardService(1)
	c, rec := newKeepaliveForwardContext()

	firstResponse := stalledKeepaliveResponse(upstreamKeepaliveEvent)
	firstResponse.Header = http.Header{"Content-Type": {"text/event-stream"}}
	_, firstErr := svc.handleStreamingResponse(c.Request.Context(), firstResponse, c,
		&Account{ID: 1, Platform: PlatformOpenAI}, time.Now(), "model", "model")
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, firstErr, &failoverErr)

	secondResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"request-second"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`data: {"type":"response.created","response":{"id":"resp_second"}}`,
			"",
			`data: {"type":"response.output_text.delta","delta":"hello"}`,
			"",
			`data: {"type":"response.completed","response":{"id":"resp_second","usage":{"input_tokens":1,"output_tokens":1}}}`,
			"",
		}, "\n"))),
	}
	result, secondErr := svc.handleStreamingResponse(c.Request.Context(), secondResp, c,
		&Account{ID: 2, Platform: PlatformOpenAI}, time.Now(), "model", "model")
	require.NoError(t, secondErr)
	require.NotNil(t, result)

	body := rec.Body.String()
	require.True(t, strings.HasPrefix(body, upstreamKeepaliveEvent), "first account's keepalive comes first, got %q", body)
	require.NotContains(t, body, "resp_stalled", "the failed attempt's preamble never reaches the client")
	created := strings.Index(body, `"id":"resp_second"`)
	require.Greater(t, created, len(upstreamKeepaliveEvent)-1)
	require.Less(t, created, strings.Index(body, `"delta":"hello"`))
	require.Empty(t, rec.Result().Header.Values("X-Request-Id"), "headers were committed by the keepalive, not the second account")
}

func TestCodexKeepaliveDoesNotCommitHeadersBeforeFailover(t *testing.T) {
	for _, tc := range []struct {
		accountType string
		clientUA    string
	}{
		{accountType: AccountTypeOAuth, clientUA: "codex_cli_rs/0.146.0"},
		{accountType: AccountTypeAPIKey, clientUA: "codex_cli_rs/0.146.0"},
	} {
		t.Run(tc.accountType, func(t *testing.T) {
			service := newKeepaliveForwardService(1)
			c, rec := newKeepaliveForwardContext()
			c.Request.Header.Set("User-Agent", tc.clientUA)
			_, err := service.handleStreamingResponse(c.Request.Context(), stalledKeepaliveResponse(upstreamKeepaliveEvent), c,
				&Account{ID: 1, Platform: PlatformOpenAI, Type: tc.accountType}, time.Now(), "model", "model")
			var failover *UpstreamFailoverError
			require.ErrorAs(t, err, &failover)
			require.False(t, c.Writer.Written())
			require.Empty(t, rec.Body.String())

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(
					`data: {"type":"response.output_text.delta","delta":"hello"}` + "\n\n" +
						`data: {"type":"response.completed","response":{"id":"resp_next","usage":{"input_tokens":5,"output_tokens":1}}}` + "\n\n")),
			}
			resp.Header.Set(openAICodexTurnStateHeader, "turn-state-next")
			_, err = service.handleStreamingResponse(c.Request.Context(), resp, c,
				&Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, time.Now(), "model", "model")
			require.NoError(t, err)
			require.Equal(t, "turn-state-next", rec.Result().Header.Get(openAICodexTurnStateHeader))
			require.Contains(t, rec.Body.String(), `"delta":"hello"`)
			require.NotContains(t, rec.Body.String(), "resp_stalled")
		})
	}
}

// Keepalive events after output started keep their place in the stream: not dropped, not repeated.
func TestOpenAINativeStreamKeepaliveAfterOutputStaysInOrder(t *testing.T) {
	svc := newKeepaliveForwardService(0)
	c, rec := newKeepaliveForwardContext()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`data: {"type":"response.created","response":{"id":"resp_order"}}`,
			"",
			`data: {"type":"response.output_text.delta","delta":"a"}`,
			"",
			"event: keepalive",
			upstreamKeepaliveData,
			"",
			`data: {"type":"response.output_text.delta","delta":"b"}`,
			"",
			`data: {"type":"response.completed","response":{"id":"resp_order","usage":{"input_tokens":1,"output_tokens":2}}}`,
			"",
		}, "\n"))),
	}

	_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, &Account{ID: 1, Platform: PlatformOpenAI}, time.Now(), "model", "model")
	require.NoError(t, err)

	body := rec.Body.String()
	require.Equal(t, 1, strings.Count(body, `"type":"keepalive"`))
	a, ka, b := strings.Index(body, `"delta":"a"`), strings.Index(body, upstreamKeepaliveEvent), strings.Index(body, `"delta":"b"`)
	require.True(t, a < ka && ka < b, "keepalive must stay between the deltas, got %q", body)
}

// Forwarded keepalive events are not output: they must not postpone the first-output timeout,
// so an attempt whose upstream only keeps the stream alive still fails over on time.
func TestOpenAINativeStreamKeepaliveDoesNotResetFirstOutputTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	body := &keepaliveForwardBody{ReadCloser: pr, closed: make(chan struct{})}
	go func() {
		defer func() { _ = pw.Close() }()
		_, _ = pw.Write([]byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_paced\"}}\n\n"))
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.After(4 * time.Second)
		for {
			select {
			case <-body.closed:
				return
			case <-deadline:
				return
			case <-ticker.C:
				if _, err := pw.Write([]byte(upstreamKeepaliveEvent)); err != nil {
					return
				}
			}
		}
	}()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}
	svc := newKeepaliveForwardService(1)
	c, rec := newKeepaliveForwardContext()

	started := time.Now()
	_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, &Account{ID: 1, Platform: PlatformOpenAI}, started, "model", "model")
	elapsed := time.Since(started)

	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Less(t, elapsed, 2500*time.Millisecond, "keepalive events must not reset the first-output timer")
	require.GreaterOrEqual(t, strings.Count(rec.Body.String(), upstreamKeepaliveEvent), 2, "keepalives reached the client before the timeout")
	require.NotContains(t, rec.Body.String(), "resp_paced")
	require.Equal(t, -1, OpenAICompactKeepaliveAdjustedWrittenSize(c))
}

func TestOpenAINativeStreamIncompleteKeepaliveIsNotForwarded(t *testing.T) {
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	body := &keepaliveForwardBody{ReadCloser: reader, closed: make(chan struct{})}
	go func() {
		_, _ = io.WriteString(writer, strings.TrimSuffix(upstreamKeepaliveEvent, "\n"))
	}()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}
	svc := newKeepaliveForwardService(1)
	c, rec := newKeepaliveForwardContext()

	_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, &Account{ID: 1, Platform: PlatformOpenAI}, time.Now(), "model", "model")
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Empty(t, rec.Body.String(), "a heartbeat without an event boundary cannot reach the next attempt")
}
