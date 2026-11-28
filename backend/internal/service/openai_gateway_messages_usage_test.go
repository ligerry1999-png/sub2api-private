//go:build unit

package service

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
)

func TestOpenAICompatTerminalUsagePreservesCacheWriteLifetimes(t *testing.T) {
	payload := []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":80,"output_tokens":5,"input_tokens_details":{"cache_write_tokens":30,"cache_write_tokens_details":{"ttl_30m_tokens":8,"ttl_12h_tokens":22}}}}}`)
	var event apicompat.ResponsesStreamEvent
	require.NoError(t, json.Unmarshal(payload, &event))
	var usage OpenAIUsage
	updateOpenAICompatTerminalUsage(&usage, &event, payload)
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
