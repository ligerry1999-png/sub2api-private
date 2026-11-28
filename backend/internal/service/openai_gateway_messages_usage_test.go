//go:build unit

package service

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAICompatTerminalUsagePreservesCacheWriteLifetimes(t *testing.T) {
	payload := []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":80,"output_tokens":5,"input_tokens_details":{"cache_write_tokens":30,"cache_write_tokens_details":{"ttl_30m_tokens":8,"ttl_12h_tokens":22}}}}}`)
	var event apicompat.ResponsesStreamEvent
	require.NoError(t, json.Unmarshal(payload, &event))
	var usage OpenAIUsage
	updateOpenAICompatTerminalUsage(&usage, &event, payload, false)
	require.Equal(t, 30, usage.CacheCreationInputTokens)
	require.Equal(t, 8, usage.CacheCreation30mInputTokens)
	require.Equal(t, 22, usage.CacheCreation12hInputTokens)
}

func TestCopyOpenAIUsageFromResponsesUsageTrustsCanonicalCacheCreationValue(t *testing.T) {
	usage := &apicompat.ResponsesUsage{
		InputTokens:              20,
		OutputTokens:             2,
		CacheCreationInputTokens: 0,
		InputTokensDetails: &apicompat.ResponsesInputTokensDetails{
			CachedTokens:     3,
			CacheWriteTokens: 19,
		},
	}

	got := copyOpenAIUsageFromResponsesUsage(usage)

	require.Equal(t, 20, got.InputTokens)
	require.Equal(t, 3, got.CacheReadInputTokens)
	require.Zero(t, got.CacheCreationInputTokens)
}

func TestOpenAIStreamingMessagesKeepsTopLevelTerminalUsage(t *testing.T) {
	stream := `data: {"type":"response.created","response":{"id":"resp_metered"}}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":"hello"}` + "\n\n" +
		`data: {"type":"response.completed","response":{"id":"resp_metered","usage":{"input_tokens":100,"output_tokens":1}},"usage":{"input_tokens":100,"output_tokens":50}}` + "\n\n"
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(stream))}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	service := &OpenAIGatewayService{}
	result, err := service.handleAnthropicStreamingResponse(resp, c, rawChatCompletionsTestAccount(), "gpt-5.4", "gpt-5.4", "gpt-5.4", time.Now())
	require.NoError(t, err)
	require.Equal(t, 100, result.Usage.InputTokens)
	require.Equal(t, 50, result.Usage.OutputTokens)
}
