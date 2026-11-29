package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func feedChatChunks(t *testing.T, state *ChatCompletionsToResponsesStreamState, chunks []string) []ResponsesStreamEvent {
	t.Helper()
	var events []ResponsesStreamEvent
	for _, payload := range chunks {
		var chunk ChatCompletionsChunk
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk))
		events = append(events, ChatCompletionsChunkToResponsesEvents(&chunk, state)...)
	}
	return events
}

func doneFunctionCalls(events []ResponsesStreamEvent) []*ResponsesOutput {
	var calls []*ResponsesOutput
	for _, e := range events {
		if e.Type == "response.output_item.done" && e.Item != nil && e.Item.Type == "function_call" {
			calls = append(calls, e.Item)
		}
	}
	return calls
}

// Google AI Studio's OpenAI-compatible endpoint streams parallel tool calls
// without an index: each call arrives whole in its own chunk with its own id.
// Treating a missing index as 0 merged both calls into one item whose
// arguments were {"cmd":"ls /tmp"}{"cmd":"date"}, so the stream failed.
func TestStream_ParallelToolCallsWithoutIndexStaySeparate(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("gemini-4-neon")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"ls /tmp\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"id":"call_b","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"date\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`,
	})

	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	calls := doneFunctionCalls(events)
	require.Len(t, calls, 2)
	require.Equal(t, "call_a", calls[0].CallID)
	require.JSONEq(t, `{"cmd":"ls /tmp"}`, calls[0].Arguments)
	require.Equal(t, "call_b", calls[1].CallID)
	require.JSONEq(t, `{"cmd":"date"}`, calls[1].Arguments)
}

// Upstreams that omit the index but send the id only on the first chunk (or
// repeat the same id) must still accumulate later fragments into that call.
func TestStream_ToolCallFragmentsWithoutIndexContinueLastCall(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"\"ls /tmp\""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a","function":{"arguments":"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})

	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	calls := doneFunctionCalls(events)
	require.Len(t, calls, 1)
	require.Equal(t, "call_a", calls[0].CallID)
	require.JSONEq(t, `{"cmd":"ls /tmp"}`, calls[0].Arguments)
}

func TestStream_ToolCallWithoutIndexAcceptsLateID(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"name":"read","arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_late","function":{"arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	calls := doneFunctionCalls(events)
	require.Len(t, calls, 1)
	require.Equal(t, "call_late", calls[0].CallID)
	require.JSONEq(t, `{"key":1}`, calls[0].Arguments)
	for _, event := range events {
		if event.Type == "response.output_item.added" && event.Item != nil && event.Item.Type == "function_call" {
			require.Equal(t, "call_late", event.Item.CallID)
		}
	}
}

func TestStream_SparseIndexAndUnindexedToolCallsStaySeparate(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_a","function":{"name":"read","arguments":"{\"key\":1}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_b","function":{"name":"read","arguments":"{\"key\":2}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_c","function":{"name":"read","arguments":"{\"key\":3}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	calls := doneFunctionCalls(events)
	require.Len(t, calls, 3)
	byID := map[string]string{}
	for _, call := range calls {
		byID[call.CallID] = call.Arguments
	}
	require.Equal(t, map[string]string{"call_a": `{"key":1}`, "call_b": `{"key":2}`, "call_c": `{"key":3}`}, byID)
	output := requireChatStreamOutputOrder(t, events)
	require.Equal(t, "call_a", output[0].CallID)
	require.Equal(t, "call_b", output[1].CallID)
	require.Equal(t, "call_c", output[2].CallID)
}

func TestStream_LateToolIDDoesNotReserveAnUnannouncedOutputIndex(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"name":"read","arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"Working on it."}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_late","function":{"arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	output := requireChatStreamOutputOrder(t, events)
	require.Len(t, output, 2)
	require.Equal(t, "message", output[0].Type)
	require.Equal(t, "call_late", output[1].CallID)
	require.JSONEq(t, `{"key":1}`, output[1].Arguments)
}

func TestStream_UnindexedContinuationSurvivesIndexedToolCall(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_a","function":{"name":"read","arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	calls := doneFunctionCalls(events)
	require.Len(t, calls, 2)
	require.Equal(t, "call_a", calls[0].CallID)
	require.JSONEq(t, `{"key":1}`, calls[0].Arguments)
	require.Equal(t, "call_b", calls[1].CallID)
	require.JSONEq(t, `{}`, calls[1].Arguments)
}

func TestStream_ParallelIndexWithoutIDDoesNotAdoptUnindexedCall(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_a","function":{"name":"read","arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"name":"read","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"arguments":"{\"key\":2}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	output := requireChatStreamOutputOrder(t, append(events, FinalizeChatCompletionsResponsesStream(state)...))
	require.Len(t, output, 2)
	require.Equal(t, "call_a", output[0].CallID)
	require.JSONEq(t, `{"key":1}`, output[0].Arguments)
	require.Equal(t, "call_b", output[1].CallID)
	require.JSONEq(t, `{"key":2}`, output[1].Arguments)
}

func TestStream_NewUnindexedCallDoesNotOverwriteIndexedCallAwaitingID(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"name":"read","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_b","function":{"name":"write","arguments":"{\"key\":2}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	calls := doneFunctionCalls(events)
	require.Len(t, calls, 2)
	require.Equal(t, "read", calls[0].Name)
	require.JSONEq(t, `{}`, calls[0].Arguments)
	require.Equal(t, "call_b", calls[1].CallID)
	require.JSONEq(t, `{"key":2}`, calls[1].Arguments)
}

func TestStream_AnonymousDeltaUsesImplicitZeroInIndexedStream(t *testing.T) {
	for _, test := range []struct {
		name     string
		fragment string
	}{
		{"anonymous", `{"function":{"arguments":"1}"}}`},
		{"matching name", `{"function":{"name":"read","arguments":"1}"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := NewChatCompletionsToResponsesStreamState("some-model")
			events := feedChatChunks(t, state, []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"read","arguments":"{\"key\":"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"read","arguments":"{}"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[` + test.fragment + `]}}]}`,
			})
			require.NoError(t, state.ValidateToolCallArguments())
			events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
			output := requireChatStreamOutputOrder(t, events)
			require.Len(t, output, 2)
			require.Equal(t, "call_a", output[0].CallID)
			require.JSONEq(t, `{"key":1}`, output[0].Arguments)
			require.Equal(t, "call_b", output[1].CallID)
			require.JSONEq(t, `{}`, output[1].Arguments)
		})
	}
}

func TestStream_ImplicitZeroAfterUnindexedCallReceivesExplicitIndex(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_a","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_a","function":{}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_b","function":{"name":"read","arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	output := requireChatStreamOutputOrder(t, events)
	require.Len(t, output, 2)
	require.Equal(t, "call_a", output[0].CallID)
	require.JSONEq(t, `{}`, output[0].Arguments)
	require.Equal(t, "call_b", output[1].CallID)
	require.JSONEq(t, `{"key":1}`, output[1].Arguments)
}

func TestStream_AnonymousStartDoesNotJoinIncompleteNonzeroCall(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_one","function":{"name":"read","arguments":"{\"one\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"zero\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_zero","function":{"name":"read","arguments":"0}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	output := requireChatStreamOutputOrder(t, append(events, FinalizeChatCompletionsResponsesStream(state)...))
	require.Len(t, output, 2)
	require.Equal(t, "call_one", output[0].CallID)
	require.JSONEq(t, `{"one":1}`, output[0].Arguments)
	require.Equal(t, "call_zero", output[1].CallID)
	require.JSONEq(t, `{"zero":0}`, output[1].Arguments)
}

func TestStream_ImplicitZeroReceivesLateIdentifierAfterAnotherIndexedTool(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_a","function":{"name":"read","arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	calls := doneFunctionCalls(events)
	require.Len(t, calls, 2)
	for _, call := range calls {
		switch call.CallID {
		case "call_a":
			require.JSONEq(t, `{"key":1}`, call.Arguments)
		case "call_b":
			require.JSONEq(t, `{}`, call.Arguments)
		default:
			t.Fatalf("unexpected tool call %s", call.CallID)
		}
	}
}

func TestStream_NamedImplicitZeroReceivesLateIdentifierAndFirstArguments(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_a","function":{"name":"read","arguments":"{\"key\":1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	calls := doneFunctionCalls(append(events, FinalizeChatCompletionsResponsesStream(state)...))
	require.Len(t, calls, 2)
	arguments := make(map[string]string, len(calls))
	for _, call := range calls {
		arguments[call.CallID] = call.Arguments
	}
	require.Equal(t, map[string]string{"call_a": `{"key":1}`, "call_b": `{}`}, arguments)
}

func TestStream_ImplicitZeroReceivesLateIdentifierAfterCompleteArguments(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":"{\"key\":1}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_a","function":{"name":"read"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	calls := doneFunctionCalls(append(events, FinalizeChatCompletionsResponsesStream(state)...))
	require.Len(t, calls, 2)
	arguments := make(map[string]string, len(calls))
	for _, call := range calls {
		arguments[call.CallID] = call.Arguments
	}
	require.Equal(t, map[string]string{"call_a": `{"key":1}`, "call_b": `{}`}, arguments)
}

func TestStream_ImplicitZeroDoesNotConsumeAnotherCompleteCall(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"read","arguments":"{\"key\":1}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"read","arguments":"{\"key\":2}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	calls := doneFunctionCalls(append(events, FinalizeChatCompletionsResponsesStream(state)...))
	require.Len(t, calls, 2)
	require.NotEqual(t, calls[0].CallID, calls[1].CallID)
	require.JSONEq(t, `{"key":1}`, calls[0].Arguments)
	require.JSONEq(t, `{"key":2}`, calls[1].Arguments)
}

func TestStream_UnindexedCompleteToolDoesNotJoinIncompleteIndexedCall(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_a","function":{"name":"read","arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"read","arguments":"{\"key\":2}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	calls := doneFunctionCalls(append(events, FinalizeChatCompletionsResponsesStream(state)...))
	require.Len(t, calls, 2)
	require.Equal(t, "call_a", calls[0].CallID)
	require.NotEqual(t, calls[0].CallID, calls[1].CallID)
	require.JSONEq(t, `{"key":1}`, calls[0].Arguments)
	require.JSONEq(t, `{"key":2}`, calls[1].Arguments)
}

func TestStream_CustomToolContinuesAfterJSONLikePrefix(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	state.CustomTools = map[string]bool{"edit": true}
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_edit","function":{"name":"edit","arguments":"1"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":" + 2"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	output := requireChatStreamOutputOrder(t, append(events, FinalizeChatCompletionsResponsesStream(state)...))
	require.Len(t, output, 1)
	require.Equal(t, "custom_tool_call", output[0].Type)
	require.Equal(t, "1 + 2", output[0].Input)
}

func TestStream_CompleteToolDoesNotClaimAmbiguousFragmentsForAnotherSlot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
	}{
		{"implicit zero after explicit one", []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_a","function":{"name":"read","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"key\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_b","function":{"name":"read","arguments":"2}"}}]}}]}`,
		}},
		{"explicit one after implicit zero", []string{
			`{"choices":[{"delta":{"tool_calls":[{"id":"call_a","function":{"name":"read","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"name":"read","arguments":"{\"key\":2}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b"}]}}]}`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := NewChatCompletionsToResponsesStreamState("some-model")
			events := feedChatChunks(t, state, tc.chunks)
			require.NoError(t, state.ValidateToolCallArguments())
			calls := doneFunctionCalls(append(events, FinalizeChatCompletionsResponsesStream(state)...))
			require.Len(t, calls, 2)
			arguments := make(map[string]string, len(calls))
			for _, call := range calls {
				arguments[call.CallID] = call.Arguments
			}
			require.Equal(t, map[string]string{"call_a": `{}`, "call_b": `{"key":2}`}, arguments)
		})
	}
}

func TestStream_NewIndexedCallKeepsPreviouslyUnindexedToolSeparate(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"read","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"name":"write","arguments":"2}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	calls := doneFunctionCalls(events)
	require.Len(t, calls, 2)
	require.Equal(t, "read", calls[0].Name)
	require.JSONEq(t, `{}`, calls[0].Arguments)
	require.Equal(t, "call_b", calls[1].CallID)
	require.JSONEq(t, `{"key":2}`, calls[1].Arguments)
}

func TestStream_LateIndexAndNameCompleteUnindexedCall(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"read","arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"read","arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	calls := doneFunctionCalls(events)
	require.Len(t, calls, 1)
	require.Equal(t, "call_a", calls[0].CallID)
	require.JSONEq(t, `{"key":1}`, calls[0].Arguments)
}

func TestStream_IndexedContinuationFindsPreviouslyUnindexedToolCall(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a","function":{"name":"read","arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	output := requireChatStreamOutputOrder(t, events)
	require.Len(t, output, 1)
	require.Equal(t, "call_a", output[0].CallID)
	require.JSONEq(t, `{"key":1}`, output[0].Arguments)
}

func TestStream_IndexedContinuationAfterSparseIndexedTool(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_a","function":{"name":"read","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_b","function":{"name":"write","arguments":"{\"key\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	output := requireChatStreamOutputOrder(t, events)
	require.Len(t, output, 2)
	require.Equal(t, "call_a", output[0].CallID)
	require.JSONEq(t, `{}`, output[0].Arguments)
	require.Equal(t, "call_b", output[1].CallID)
	require.JSONEq(t, `{"key":1}`, output[1].Arguments)
}

func TestStream_UnannouncedCustomToolAllowsFreeFormInput(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	state.CustomTools = map[string]bool{"edit": true}
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"name":"edit","arguments":"1"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":" + 2"}}]}}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	output := requireChatStreamOutputOrder(t, events)
	require.Len(t, output, 1)
	require.Equal(t, "custom_tool_call", output[0].Type)
	require.Equal(t, "1 + 2", output[0].Input)
}

func requireChatStreamOutputOrder(t *testing.T, events []ResponsesStreamEvent) []ResponsesOutput {
	t.Helper()
	last := events[len(events)-1]
	require.Equal(t, "response.completed", last.Type)
	require.NotNil(t, last.Response)
	output := last.Response.Output
	next := 0
	for _, event := range events {
		if event.Type != "response.output_item.added" {
			continue
		}
		require.Equal(t, next, event.OutputIndex)
		require.Less(t, next, len(output))
		require.Equal(t, event.Item.ID, output[next].ID)
		next++
	}
	require.Len(t, output, next)
	return output
}

// Indexed streams (OpenAI, Unity LiteLLM) keep their exact behavior, including
// interleaved fragments for different indices.
func TestStream_IndexedParallelToolCallsUnchanged(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("gpt")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"date\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})

	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	calls := doneFunctionCalls(events)
	require.Len(t, calls, 2)
	byID := map[string]string{}
	for _, c := range calls {
		byID[c.CallID] = c.Arguments
	}
	require.JSONEq(t, `{"cmd":"ls"}`, byID["call_a"])
	require.JSONEq(t, `{"cmd":"date"}`, byID["call_b"])
}
