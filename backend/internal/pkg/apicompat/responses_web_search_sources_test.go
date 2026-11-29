//go:build unit

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	webSearchCallWithTwoSources = `{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"q1","sources":[` +
		`{"type":"url","url":"https://a.example/1"},{"type":"url","url":"https://a.example/2"}]}}`
	webSearchCallWithOneSource = `{"type":"web_search_call","id":"ws_2","status":"completed","action":{"type":"search","query":"q2","sources":[` +
		`{"type":"url","url":"https://b.example/1"}]}}`
	webSearchSourcesWantWS1 = `[{"type":"web_search_result","url":"https://a.example/1","title":"https://a.example/1","encrypted_content":"","page_age":null},` +
		`{"type":"web_search_result","url":"https://a.example/2","title":"https://a.example/2","encrypted_content":"","page_age":null}]`
	webSearchSourcesWantWS2 = `[{"type":"web_search_result","url":"https://b.example/1","title":"https://b.example/1","encrypted_content":"","page_age":null}]`
)

func decodeWebSearchItem(t *testing.T, raw string) ResponsesOutput {
	t.Helper()
	var item ResponsesOutput
	require.NoError(t, json.Unmarshal([]byte(raw), &item))
	return item
}

// webSearchResultContents returns each web_search_tool_result content keyed by
// the server_tool_use id it answers.
func webSearchResultContents(blocks []AnthropicContentBlock) map[string]string {
	out := map[string]string{}
	for _, block := range blocks {
		if block.Type == "web_search_tool_result" {
			out[block.ToolUseID] = string(block.Content)
		}
	}
	return out
}

func nonStreamingWebSearchResults(t *testing.T, items ...string) map[string]string {
	t.Helper()
	resp := &ResponsesResponse{ID: "resp_ws", Status: "completed"}
	for _, raw := range items {
		resp.Output = append(resp.Output, decodeWebSearchItem(t, raw))
	}
	return webSearchResultContents(ResponsesToAnthropic(resp, "gpt-5.5").Content)
}

func streamingWebSearchResults(t *testing.T, items ...string) map[string]string {
	t.Helper()
	state := NewResponsesEventToAnthropicState()
	events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
		Type:     "response.created",
		Response: &ResponsesResponse{ID: "resp_ws", Model: "gpt-5.5"},
	}, state)
	for i, raw := range items {
		item := decodeWebSearchItem(t, raw)
		events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:        "response.output_item.done",
			OutputIndex: i,
			Item:        &item,
		}, state)...)
	}
	events = append(events, FinalizeResponsesAnthropicStream(state)...)
	var blocks []AnthropicContentBlock
	for _, evt := range events {
		if evt.Type == "content_block_start" && evt.ContentBlock != nil {
			blocks = append(blocks, *evt.ContentBlock)
		}
	}
	return webSearchResultContents(blocks)
}

func TestResponsesEventToAnthropic_WebSearchSources(t *testing.T) {
	got := streamingWebSearchResults(t, webSearchCallWithTwoSources, webSearchCallWithOneSource)
	require.Len(t, got, 2)
	require.JSONEq(t, webSearchSourcesWantWS1, got["srvtoolu_ws_1"])
	require.JSONEq(t, webSearchSourcesWantWS2, got["srvtoolu_ws_2"])
}

func TestResponsesEventToAnthropic_WebSearchSourcesDoNotDelayText(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
		Type: "response.created", Response: &ResponsesResponse{ID: "resp_search"},
	}, state)
	item := decodeWebSearchItem(t, `{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"q1"}}`)
	events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &item}, state)
	require.Len(t, events, 4)
	require.Equal(t, "server_tool_use", events[0].ContentBlock.Type)
	textEvents := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
		Type: "response.output_text.delta", OutputIndex: 2, Delta: "First words",
	}, state)
	require.NotEmpty(t, textEvents)
	require.NotNil(t, textEvents[len(textEvents)-1].Delta)
	require.Equal(t, "First words", textEvents[len(textEvents)-1].Delta.Text)
	item = decodeWebSearchItem(t, webSearchCallWithTwoSources)
	item.Action.Query = ""
	terminalOnly := decodeWebSearchItem(t, webSearchCallWithOneSource)
	events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
		Type:     "response.completed",
		Response: &ResponsesResponse{ID: "resp_search", Status: "completed", Output: []ResponsesOutput{item, terminalOnly}},
	}, state)...)
	var results []json.RawMessage
	for _, event := range events {
		if event.Type != "content_block_start" {
			continue
		}
		if event.ContentBlock.Type == "server_tool_use" && event.ContentBlock.ID == "srvtoolu_ws_1" {
			require.JSONEq(t, `{"query":"q1"}`, string(event.ContentBlock.Input))
		}
		if event.ContentBlock.Type == "web_search_tool_result" {
			results = append(results, event.ContentBlock.Content)
		}
	}
	require.Len(t, results, 2)
	require.JSONEq(t, "[]", string(results[0]))
	require.JSONEq(t, webSearchSourcesWantWS2, string(results[1]))
	require.Empty(t, FinalizeResponsesAnthropicStream(state))
}

func TestResponsesToAnthropic_WebSearchSources(t *testing.T) {
	got := nonStreamingWebSearchResults(t, webSearchCallWithTwoSources, webSearchCallWithOneSource)
	require.Len(t, got, 2)
	require.JSONEq(t, webSearchSourcesWantWS1, got["srvtoolu_ws_1"])
	require.JSONEq(t, webSearchSourcesWantWS2, got["srvtoolu_ws_2"])
}

func TestWebSearchSourcesEntryRules(t *testing.T) {
	got := nonStreamingWebSearchResults(t, `{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"q",`+
		`"sources":[{"url":"https://a"},{"url":""},{"url":1},"https://b",{"title":"x"}]}}`)
	require.JSONEq(t, `[{"type":"web_search_result","url":"https://a","title":"https://a","encrypted_content":"","page_age":null}]`, got["srvtoolu_ws_1"])
}

func TestWebSearchOpenPageReturnsSinglePage(t *testing.T) {
	got := nonStreamingWebSearchResults(t, `{"type":"web_search_call","id":"ws_1","status":"completed",`+
		`"action":{"type":"open_page","url":"https://docs.example/page?id=1#top","sources":[]}}`)
	require.JSONEq(t, `[{"type":"web_search_result","url":"https://docs.example/page?id=1#top","title":"https://docs.example/page?id=1#top","encrypted_content":"","page_age":null}]`,
		got["srvtoolu_ws_1"])
}

func TestWebSearchExplicitEmptySourcesAreEmittedImmediately(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	var item ResponsesOutput
	require.NoError(t, json.Unmarshal([]byte(`{"type":"web_search_call","id":"ws_empty","status":"completed","action":{"type":"search","sources":[ ]}}`), &item))
	events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &item}, state)
	for _, event := range events {
		if event.ContentBlock != nil && event.ContentBlock.Type == "web_search_tool_result" {
			require.JSONEq(t, "[]", string(event.ContentBlock.Content))
			return
		}
	}
	t.Fatal("explicit empty search results must not wait for the terminal event")
}

func TestWebSearchOpenPageRequiresCompletedURL(t *testing.T) {
	for name, item := range map[string]string{
		"empty url": `{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"open_page","url":""}}`,
	} {
		t.Run(name, func(t *testing.T) {
			require.JSONEq(t, `[]`, nonStreamingWebSearchResults(t, item)["srvtoolu_ws_1"])
		})
	}
}

func TestWebSearchNonStringActionURLKeepsEvent(t *testing.T) {
	for name, url := range map[string]string{"number": `123`, "object": `{"a":1}`, "array": `["a"]`} {
		t.Run(name, func(t *testing.T) {
			raw := `{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"open_page","url":` + url + `}}`
			got := nonStreamingWebSearchResults(t, raw)
			require.JSONEq(t, `[]`, got["srvtoolu_ws_1"])
			require.JSONEq(t, `[]`, streamingWebSearchResults(t, raw)["srvtoolu_ws_1"])
		})
	}
}

func TestWebSearchCallsThatDidNotCompleteProduceNoBlocks(t *testing.T) {
	for _, status := range []string{"failed", "in_progress"} {
		t.Run(status, func(t *testing.T) {
			raw := `{"type":"web_search_call","id":"ws_1","status":"` + status + `","action":{"type":"search","query":"q","sources":[{"url":"https://a.example/1"}]}}`
			require.Empty(t, nonStreamingWebSearchResults(t, raw))
			require.Empty(t, streamingWebSearchResults(t, raw))
		})
	}
}

func TestResponsesEventToAnthropic_WebSearchLateItemIDDoesNotRepeat(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sources json.RawMessage
	}{
		{name: "unchanged sources"},
		{name: "sources added at completion", sources: json.RawMessage(`[]`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := NewResponsesEventToAnthropicState()
			ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
			search := decodeWebSearchItem(t, webSearchCallWithTwoSources)
			withoutID := search
			withoutID.ID = ""
			if tc.sources != nil {
				action := *withoutID.Action
				action.Sources = tc.sources
				withoutID.Action = &action
			}
			first := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &withoutID}, state)
			require.Len(t, first, 4)

			last := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
				Type: "response.completed", Response: &ResponsesResponse{Status: "completed", Output: []ResponsesOutput{search}},
			}, state)
			require.Len(t, last, 2)
			require.Equal(t, "message_delta", last[0].Type)
			require.Equal(t, "message_stop", last[1].Type)
		})
	}
}

func TestResponsesEventToAnthropic_TerminalSearchCanReuseAnEarlierIndex(t *testing.T) {
	for _, id := range []string{"ws_1", ""} {
		t.Run("terminal id="+id, func(t *testing.T) {
			state := NewResponsesEventToAnthropicState()
			ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
			earlier := decodeWebSearchItem(t, `{"type":"web_search_call","status":"completed","action":{"type":"search","query":"first","sources":[]}}`)
			first := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
				Type: "response.output_item.done", Item: &earlier,
			}, state)
			require.Len(t, first, 4)

			search := decodeWebSearchItem(t, webSearchCallWithTwoSources)
			search.ID = id
			last := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
				Type: "response.completed", Response: &ResponsesResponse{Status: "completed", Output: []ResponsesOutput{search}},
			}, state)
			require.Len(t, last, 6)
			require.NotNil(t, last[0].ContentBlock)
			require.NotNil(t, last[2].ContentBlock)
			require.NotEqual(t, first[0].ContentBlock.ID, last[0].ContentBlock.ID)
			require.Equal(t, last[0].ContentBlock.ID, last[2].ContentBlock.ToolUseID)
			if id != "" {
				require.Equal(t, "srvtoolu_ws_1", last[2].ContentBlock.ToolUseID)
			}
			require.JSONEq(t, webSearchSourcesWantWS1, string(last[2].ContentBlock.Content))

			buffered := ResponsesToAnthropic(&ResponsesResponse{Status: "completed", Output: []ResponsesOutput{earlier, search}}, "test")
			require.Len(t, buffered.Content, 4)
			require.NotEqual(t, buffered.Content[0].ID, buffered.Content[2].ID)
			require.Equal(t, buffered.Content[2].ID, buffered.Content[3].ToolUseID)
		})
	}
}

func TestResponsesStreamEvent_WebSearchActionsSurviveWireRoundTrip(t *testing.T) {
	for _, input := range []string{
		webSearchCallWithTwoSources,
		`{"type":"web_search_call","id":"ws_page","status":"completed","action":{"type":"open_page","url":"https://a.example/page"}}`,
	} {
		search := decodeWebSearchItem(t, input)
		raw, err := json.Marshal(ResponsesStreamEvent{Type: "response.output_item.done", Item: &search})
		require.NoError(t, err)
		var wire ResponsesStreamEvent
		require.NoError(t, json.Unmarshal(raw, &wire))
		require.NotNil(t, wire.Item)
		require.Equal(t, search.Action, wire.Item.Action)
	}
}

func TestBufferedResponses_WebSearchDoneSuppliesMissingTerminalSources(t *testing.T) {
	search := decodeWebSearchItem(t, webSearchCallWithTwoSources)
	for _, output := range [][]ResponsesOutput{
		nil,
		{{Type: "web_search_call", ID: search.ID, Status: "completed"}},
		{decodeWebSearchItem(t, `{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search"}}`)},
		{decodeWebSearchItem(t, `{"type":"web_search_call","id":"ws_1","status":"completed","action":{"query":"q1"}}`)},
	} {
		acc := NewBufferedResponseAccumulator()
		acc.ProcessEvent(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &search})
		terminal := &ResponsesResponse{Status: "completed", Output: output}
		acc.SupplementResponseOutput(terminal)
		require.Len(t, terminal.Output, 1)
		require.Equal(t, "search", terminal.Output[0].Action.Type)
		require.Equal(t, "q1", terminal.Output[0].Action.Query)
		results := webSearchResultContents(ResponsesToAnthropic(terminal, "test").Content)
		require.JSONEq(t, webSearchSourcesWantWS1, results["srvtoolu_ws_1"])
	}
}

func TestBufferedResponses_WebSearchTerminalActionFieldsTakePrecedence(t *testing.T) {
	search := decodeWebSearchItem(t, webSearchCallWithTwoSources)
	acc := NewBufferedResponseAccumulator()
	acc.ProcessEvent(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &search})

	for _, fields := range []string{`"type":"search","query":"terminal","sources":[]`, `"type":"search","query":"terminal","sources":null`, `"type":"open_page"`} {
		item := decodeWebSearchItem(t, `{"type":"web_search_call","id":"ws_1","status":"completed","action":{`+fields+`}}`)
		terminal := &ResponsesResponse{Status: "completed", Output: []ResponsesOutput{item}}
		acc.SupplementResponseOutput(terminal)
		require.Equal(t, item.Action, terminal.Output[0].Action)
	}
}
