//go:build unit

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const toolSearchTestSchema = `{"type":"object","properties":{"query":{"type":"string"},"max_results":{"type":"number"}},"required":["query","max_results"]}`

func toolSearchTestRequest(t *testing.T, raw string) *AnthropicRequest {
	t.Helper()
	var req AnthropicRequest
	require.NoError(t, json.Unmarshal([]byte(raw), &req))
	return &req
}

func nativeToolSearchJSON(t *testing.T, req *AnthropicRequest) []byte {
	t.Helper()
	out, err := AnthropicToResponses(req)
	require.NoError(t, err)
	require.NoError(t, ApplyNativeToolSearch(req, out))
	body, err := json.Marshal(out)
	require.NoError(t, err)
	return body
}

// Before the reveal Claude Code sends Bash + ToolSearch; after it, the revealed
// WebFetch schema joins tools[] with defer_loading:true and the history carries
// the ToolSearch call plus its tool_reference result.
const toolSearchBeforeReveal = `{"model":"gpt-6-astra","max_tokens":64,
 "tools":[
  {"name":"Bash","description":"run","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}},
  {"name":"ToolSearch","description":"search deferred tools","input_schema":` + toolSearchTestSchema + `}],
 "messages":[{"role":"user","content":"fetch the page"}]}`

const toolSearchAfterReveal = `{"model":"gpt-6-astra","max_tokens":64,
 "tools":[
  {"name":"Bash","description":"run","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}},
  {"name":"ToolSearch","description":"search deferred tools","input_schema":` + toolSearchTestSchema + `},
  {"name":"WebFetch","description":"fetch a url","input_schema":{"type":"object","properties":{"url":{"type":"string"}},"required":["url"]},"defer_loading":true}],
 "messages":[
  {"role":"user","content":"fetch the page"},
  {"role":"assistant","content":[{"type":"tool_use","id":"toolu_search","name":"ToolSearch","input":{"query":"select:WebFetch","max_results":5}}]},
  {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_search","content":[{"type":"tool_reference","tool_name":"WebFetch"},{"type":"tool_reference","tool_name":"WebFetch"},{"type":"tool_reference","tool_name":"Unknown"},{"type":"tool_reference","tool_name":"Bash"}]}]}]}`

func TestApplyNativeToolSearch_SkipsServerTools(t *testing.T) {
	req := toolSearchTestRequest(t, toolSearchAfterReveal)
	req.Tools = append([]AnthropicTool{{Name: "advisor", Type: "advisor_20260301"}}, req.Tools...)
	req.Tools = append(req.Tools, AnthropicTool{Name: "Read"})
	req.Messages[2].Content = json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_search","content":[{"type":"tool_reference","tool_name":"advisor"},{"type":"tool_reference","tool_name":"WebFetch"}]}]`)
	body := nativeToolSearchJSON(t, req)
	require.JSONEq(t, `["function","tool_search","function"]`, gjson.GetBytes(body, "tools.#.type").Raw)
	require.JSONEq(t, `["Bash","Read"]`, gjson.GetBytes(body, "tools.#.name").Raw)
	require.JSONEq(t, `["WebFetch"]`, gjson.GetBytes(body, `input.#(type=="tool_search_output").tools.#.name`).Raw)
}

func TestApplyNativeToolSearch_TopLevelToolsStableAcrossReveal(t *testing.T) {
	before := nativeToolSearchJSON(t, toolSearchTestRequest(t, toolSearchBeforeReveal))
	after := nativeToolSearchJSON(t, toolSearchTestRequest(t, toolSearchAfterReveal))

	require.JSONEq(t, gjson.GetBytes(before, "tools").Raw, gjson.GetBytes(after, "tools").Raw,
		"top-level tools must not change when a deferred tool is revealed (prompt cache prefix)")

	tools := gjson.GetBytes(after, "tools").Array()
	require.Len(t, tools, 2)
	require.Equal(t, "function", tools[0].Get("type").String())
	require.Equal(t, "Bash", tools[0].Get("name").String())

	search := tools[1]
	require.Equal(t, "tool_search", search.Get("type").String())
	require.Equal(t, "client", search.Get("execution").String())
	require.Equal(t, "search deferred tools", search.Get("description").String())
	require.JSONEq(t, toolSearchTestSchema, search.Get("parameters").Raw)
	require.False(t, search.Get("name").Exists(), "tool_search carries no function name")
	require.False(t, search.Get("strict").Exists(), "tool_search is declared without strict")
}

func TestApplyNativeToolSearch_HistoryMapsToNativeItems(t *testing.T) {
	body := nativeToolSearchJSON(t, toolSearchTestRequest(t, toolSearchAfterReveal))
	input := gjson.GetBytes(body, "input").Array()
	require.Len(t, input, 3)

	call := input[1]
	require.Equal(t, "tool_search_call", call.Get("type").String())
	require.Equal(t, "toolu_search", call.Get("call_id").String())
	require.Equal(t, "client", call.Get("execution").String())
	require.Equal(t, "completed", call.Get("status").String())
	require.True(t, call.Get("arguments").IsObject(), "tool_search_call arguments are a JSON object")
	require.Equal(t, "select:WebFetch", call.Get("arguments.query").String())

	output := input[2]
	require.Equal(t, "tool_search_output", output.Get("type").String())
	require.Equal(t, "toolu_search", output.Get("call_id").String())
	require.Equal(t, "client", output.Get("execution").String())
	require.Equal(t, "completed", output.Get("status").String())
	revealed := output.Get("tools").Array()
	require.Len(t, revealed, 1, "duplicate, unknown, and already declared references are dropped")
	require.Equal(t, "function", revealed[0].Get("type").String())
	require.Equal(t, "WebFetch", revealed[0].Get("name").String())
	require.Equal(t, "fetch a url", revealed[0].Get("description").String())
	require.True(t, revealed[0].Get("defer_loading").Bool())
	require.False(t, revealed[0].Get("strict").Bool())
	require.True(t, revealed[0].Get("strict").Exists())
	require.Equal(t, "url", revealed[0].Get("parameters.required.0").String())
}

func TestNativeToolSearchPreservesUpstreamCallIDThroughReplay(t *testing.T) {
	const callID = "fc_call_search"
	item := ResponsesOutput{
		Type: "tool_search_call", ID: "toolsearch_1", CallID: callID, Execution: "client",
		Status: "completed", Arguments: `{"query":"select:WebFetch","max_results":5}`,
	}
	buffered := ResponsesToAnthropic(&ResponsesResponse{Status: "completed", Output: []ResponsesOutput{item}}, "test")
	require.Len(t, buffered.Content, 1)
	require.Equal(t, callID, buffered.Content[0].ID)

	state := NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
	events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &item}, state)
	require.NotEmpty(t, events)
	require.NotNil(t, events[0].ContentBlock)
	require.Equal(t, callID, events[0].ContentBlock.ID)

	req := toolSearchTestRequest(t, strings.ReplaceAll(toolSearchAfterReveal, "toolu_search", buffered.Content[0].ID))
	content, err := json.Marshal(buffered.Content)
	require.NoError(t, err)
	req.Messages[1].Content = content
	body := nativeToolSearchJSON(t, req)
	require.Equal(t, callID, gjson.GetBytes(body, "input.1.call_id").String())
	require.Equal(t, callID, gjson.GetBytes(body, "input.2.call_id").String())
}

func TestApplyNativeToolSearch_NoToolSearchDeclaredKeepsFunctionTools(t *testing.T) {
	req := toolSearchTestRequest(t, toolSearchAfterReveal)
	tools := req.Tools[:0:0]
	for _, tool := range req.Tools {
		if tool.Name != "ToolSearch" {
			tools = append(tools, tool)
		}
	}
	req.Tools = tools

	body := nativeToolSearchJSON(t, req)
	var names []string
	for _, tool := range gjson.GetBytes(body, "tools").Array() {
		require.Equal(t, "function", tool.Get("type").String())
		names = append(names, tool.Get("name").String())
	}
	require.Equal(t, []string{"Bash", "WebFetch"}, names)
	require.NotContains(t, string(body), "tool_search_call")
}

func TestApplyNativeToolSearch_ForcedHiddenToolLeavesRequestUntouched(t *testing.T) {
	for _, name := range []string{"ToolSearch", "WebFetch"} {
		for _, raw := range []string{toolSearchBeforeReveal, toolSearchAfterReveal} {
			req := toolSearchTestRequest(t, raw)
			if name == "WebFetch" {
				req.Tools = append(req.Tools, AnthropicTool{Name: "WebFetch", InputSchema: json.RawMessage(`{"type":"object"}`), DeferLoading: true})
			}
			req.ToolChoice = json.RawMessage(`{"type":"tool","name":"` + name + `"}`)
			want, err := AnthropicToResponses(req)
			require.NoError(t, err)
			wantBody, err := json.Marshal(want)
			require.NoError(t, err)

			require.Equal(t, string(wantBody), string(nativeToolSearchJSON(t, req)), name)
			require.NotContains(t, string(wantBody), "tool_search", name)
		}
	}
}

func TestApplyNativeToolSearch_TrimmedRevealKeepsDeferredFunction(t *testing.T) {
	req := toolSearchTestRequest(t, toolSearchAfterReveal)
	req.Messages = []AnthropicMessage{
		{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"toolu_fetch","name":"WebFetch","input":{"url":"https://example.com"}}]`)},
		{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_fetch","content":"page"}]`)},
	}
	body := nativeToolSearchJSON(t, req)
	tool := gjson.GetBytes(body, "tools.#(name==WebFetch)")
	require.Equal(t, "function", tool.Get("type").String())
	require.True(t, tool.Get("parameters.properties.url").Exists())
	require.Equal(t, "WebFetch", gjson.GetBytes(body, "input.#(type==function_call).name").String())
}

func TestBufferedToolSearchCompletesPartialTerminalOutput(t *testing.T) {
	acc := NewBufferedResponseAccumulator()
	call := ResponsesOutput{Type: "tool_search_call", ID: "toolsearch_1", CallID: "call_search", Status: "completed", Arguments: `{"query":"read"}`}
	acc.ProcessEvent(&ResponsesStreamEvent{Type: "response.output_item.done", OutputIndex: 1, Item: &call})
	resp := &ResponsesResponse{Status: "completed", Output: []ResponsesOutput{
		{Type: "message", Role: "assistant", Content: []ResponsesContentPart{{Type: "output_text", Text: "Looking for a tool."}}},
	}}
	acc.SupplementResponseOutput(resp)
	acc.SupplementResponseOutput(resp)
	require.Len(t, resp.Output, 2)
	require.Equal(t, call, resp.Output[1])

	resp.Output[1].Arguments = ""
	resp.Output[1].Status = ""
	resp.Status = "incomplete"
	acc.SupplementResponseOutput(resp)
	require.Len(t, resp.Output, 2)
	require.Equal(t, call, resp.Output[1])
}

func TestToolSearchDoneAndTerminalMatchComplementaryIdentifiers(t *testing.T) {
	doneItem := ResponsesOutput{
		Type: "tool_search_call", CallID: "call_search", Status: "completed",
		Execution: "client", Arguments: `{"query":"docs","max_results":5}`,
	}
	terminalItem := doneItem
	terminalItem.CallID = ""
	terminalItem.ID = "toolsearch_1"
	terminalItem.Arguments = `{"max_results": 5, "query": "docs"}`
	done := &ResponsesStreamEvent{Type: "response.output_item.done", Item: &doneItem}
	resp := &ResponsesResponse{Status: "completed", Output: []ResponsesOutput{terminalItem}}
	terminal := &ResponsesStreamEvent{Type: "response.completed", Response: resp}

	state := NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
	events := ResponsesEventToAnthropicEvents(done, state)
	events = append(events, ResponsesEventToAnthropicEvents(terminal, state)...)
	var issued []string
	for _, event := range events {
		if event.ContentBlock != nil && event.ContentBlock.Type == "tool_use" {
			issued = append(issued, event.ContentBlock.ID)
		}
	}
	require.Equal(t, []string{"call_search"}, issued)

	acc := NewBufferedResponseAccumulator()
	acc.ProcessEvent(done)
	acc.SupplementResponseOutput(resp)
	require.Len(t, resp.Output, 1)
	require.Equal(t, "call_search", resp.Output[0].CallID)
	require.Equal(t, "toolsearch_1", resp.Output[0].ID)
	require.Len(t, ResponsesToAnthropic(resp, "test").Content, 1)

	acc = NewBufferedResponseAccumulator()
	acc.ProcessEvent(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &terminalItem})
	resp.Output = []ResponsesOutput{doneItem}
	acc.SupplementResponseOutput(resp)
	require.Len(t, resp.Output, 1)
	require.Equal(t, "call_search", resp.Output[0].CallID)
	require.Equal(t, "toolsearch_1", resp.Output[0].ID)

	state = NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
	require.Empty(t, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &terminalItem}, state))
	events = ResponsesEventToAnthropicEvents(terminal, state)
	issued = nil
	for _, event := range events {
		if event.ContentBlock != nil && event.ContentBlock.Type == "tool_use" {
			issued = append(issued, event.ContentBlock.ID)
		}
	}
	require.Equal(t, []string{"call_search"}, issued)

	state = NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
	require.Empty(t, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &terminalItem}, state))
	events = FinalizeResponsesAnthropicStream(state)
	require.NotEmpty(t, events)
	require.NotNil(t, events[0].ContentBlock)
	require.Equal(t, "toolsearch_1", events[0].ContentBlock.ID)
}

func TestToolSearchWaitsWhenDoneOmitsArguments(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
	item := ResponsesOutput{Type: "tool_search_call", CallID: "call_search", Status: "completed", Execution: "client"}
	done := &ResponsesStreamEvent{Type: "response.output_item.done", Item: &item}
	require.Empty(t, ResponsesEventToAnthropicEvents(done, state))
	arguments := `{"query":"docs","max_results":5}`
	terminalItem := ResponsesOutput{Type: "tool_search_call", ID: "search_item", Status: "completed", Arguments: arguments}
	terminal := &ResponsesStreamEvent{Type: "response.completed", Response: &ResponsesResponse{Status: "completed", Output: []ResponsesOutput{terminalItem}}}
	events := ResponsesEventToAnthropicEvents(terminal, state)
	require.NotNil(t, events[0].ContentBlock)
	require.Equal(t, "call_search", events[0].ContentBlock.ID)
	require.JSONEq(t, arguments, events[1].Delta.PartialJSON)
}

func TestToolSearchDoesNotEmitWithoutArgumentsAtEndOfStream(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
	item := ResponsesOutput{Type: "tool_search_call", CallID: "call_search", Status: "completed", Execution: "client"}
	require.Empty(t, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &item}, state))
	for _, event := range FinalizeResponsesAnthropicStream(state) {
		require.Nil(t, event.ContentBlock)
	}
	require.False(t, state.HasToolCall)
}

func TestToolSearchWaitsForLateServerExecution(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
	item := ResponsesOutput{
		Type: "tool_search_call", CallID: "call_search", Status: "completed",
		Arguments: `{"query":"docs","max_results":5}`,
	}
	require.Empty(t, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &item}, state))
	item.Execution = "server"
	terminal := &ResponsesStreamEvent{Type: "response.completed", Response: &ResponsesResponse{Status: "completed", Output: []ResponsesOutput{item}}}
	events := ResponsesEventToAnthropicEvents(terminal, state)
	require.Len(t, events, 2)
	require.Equal(t, "message_delta", events[0].Type)
	require.Equal(t, "end_turn", events[0].Delta.StopReason)
	require.False(t, state.HasToolCall)
}

func TestIncompleteToolSearchUsesTerminalCallIDForCompletedPendingItem(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
	item := ResponsesOutput{Type: "tool_search_call", ID: "search_item", Status: "completed", Execution: "client", Arguments: `{"query":"docs"}`}
	require.Empty(t, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &item}, state))
	terminalItem := ResponsesOutput{Type: "tool_search_call", ID: "search_item", CallID: "call_search"}
	terminal := &ResponsesStreamEvent{Type: "response.incomplete", Response: &ResponsesResponse{Status: "incomplete", Output: []ResponsesOutput{terminalItem}}}
	events := ResponsesEventToAnthropicEvents(terminal, state)
	require.NotNil(t, events[0].ContentBlock)
	require.Equal(t, "call_search", events[0].ContentBlock.ID)
	require.JSONEq(t, item.Arguments, events[1].Delta.PartialJSON)
}

func TestToolSearchBufferedResponseSkipsExplicitlyUnfinishedItems(t *testing.T) {
	failed := ResponsesOutput{Type: "tool_search_call", CallID: "failed", Status: "failed", Execution: "client", Arguments: `{"query":"failed"}`}
	pending := ResponsesOutput{Type: "tool_search_call", CallID: "pending", Status: "in_progress", Execution: "client", Arguments: `{"query":"pending"}`}
	completed := ResponsesOutput{Type: "tool_search_call", CallID: "complete", Status: "completed", Execution: "client", Arguments: `{"query":"docs"}`}
	resp := &ResponsesResponse{Status: "completed", Output: []ResponsesOutput{failed, pending, completed}}
	out := ResponsesToAnthropic(resp, "test")
	require.Len(t, out.Content, 1)
	require.Equal(t, "complete", out.Content[0].ID)
	require.Equal(t, "tool_use", AnthropicStopReasonString(out.StopReason))
}

func TestBufferedFunctionPrefersExactCallIDOverPositionalFallback(t *testing.T) {
	acc := NewBufferedResponseAccumulator()
	a := ResponsesOutput{Type: "function_call", Name: "read", Namespace: "other", EncryptedContent: "other-marker"}
	b := ResponsesOutput{Type: "function_call", CallID: "wanted", Name: "read", Namespace: "right", EncryptedContent: "right-marker"}
	acc.ProcessEvent(&ResponsesStreamEvent{Type: "response.output_item.added", Item: &a, OutputIndex: 0})
	acc.ProcessEvent(&ResponsesStreamEvent{Type: "response.output_item.added", Item: &b, OutputIndex: 1})
	response := &ResponsesResponse{Output: []ResponsesOutput{{Type: "function_call", CallID: b.CallID}}}
	acc.SupplementResponseOutput(response)
	require.Equal(t, b.Namespace, response.Output[0].Namespace)
	require.Equal(t, b.EncryptedContent, response.Output[0].EncryptedContent)
}

func TestBufferedFunctionKeepsEncryptionMarkerFromDone(t *testing.T) {
	acc := NewBufferedResponseAccumulator()
	call := ResponsesOutput{Type: "function_call", CallID: "call_encrypted", Name: "fixture"}
	acc.ProcessEvent(&ResponsesStreamEvent{Type: "response.output_item.added", Item: &call})
	done := call
	done.Namespace = "tools"
	done.Arguments = `{"key":1}`
	done.EncryptedFunctionArgs = json.RawMessage(`["key"]`)
	acc.ProcessEvent(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &done})

	terminalCall := call
	terminalCall.Namespace = ""
	for _, output := range [][]ResponsesOutput{nil, {terminalCall}} {
		resp := &ResponsesResponse{Output: output}
		acc.SupplementResponseOutput(resp)
		require.Equal(t, []ResponsesOutput{done}, resp.Output)
	}
}

func TestApplyNativeToolSearch_OtherToolChoicesKeepNativeMapping(t *testing.T) {
	for _, choice := range []string{
		`{"type":"tool","name":"Bash"}`,
		`{"type":"auto"}`,
		`{"type":"any"}`,
	} {
		req := toolSearchTestRequest(t, toolSearchAfterReveal)
		req.ToolChoice = json.RawMessage(choice)
		body := nativeToolSearchJSON(t, req)
		require.Equal(t, "tool_search", gjson.GetBytes(body, "tools.1.type").String(), choice)
		require.Contains(t, string(body), "tool_search_output", choice)
	}
}

func toolSearchResultRequest(t *testing.T, result string, trailing string) *AnthropicRequest {
	t.Helper()
	return toolSearchTestRequest(t, `{"model":"gpt-6-astra","max_tokens":64,
 "tools":[
  {"name":"ToolSearch","description":"search deferred tools","input_schema":`+toolSearchTestSchema+`},
  {"name":"WebFetch","description":"fetch a url","input_schema":{"type":"object"},"defer_loading":true}],
 "messages":[
  {"role":"user","content":"fetch the page"},
  {"role":"assistant","content":[{"type":"tool_use","id":"toolu_search","name":"ToolSearch","input":{"query":"x","max_results":5}}]},
  {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_search",`+result+`}`+trailing+`]}]}`)
}

func TestApplyNativeToolSearch_ResultTextRidesInFollowingUserMessage(t *testing.T) {
	cases := []struct {
		name, result, trailing, wantText, wantUser string
		wantTools                                  int
	}{
		{"error", `"is_error":true,"content":"<tool_use_error>InputValidationError</tool_use_error>"`, "", "<tool_use_error>InputValidationError</tool_use_error>", "", 0},
		{"no match string", `"content":"No matching deferred tools found"`, "", "No matching deferred tools found", "", 0},
		{"literal empty marker", `"content":"(empty)"`, `,{"type":"text","text":"retry"}`, "(empty)", "retry", 0},
		{"text with reference", `"content":[{"type":"text","text":"found one"},{"type":"tool_reference","tool_name":"WebFetch"}]`, "", "found one", "", 1},
		{"separate part ahead of following text", `"content":"No matching deferred tools found"`, `,{"type":"text","text":"retry"}`, "No matching deferred tools found", "retry", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := nativeToolSearchJSON(t, toolSearchResultRequest(t, tc.result, tc.trailing))
			input := gjson.GetBytes(body, "input").Array()
			require.Len(t, input, 4)
			require.Equal(t, "tool_search_call", input[1].Get("type").String())
			require.Equal(t, "tool_search_output", input[2].Get("type").String())
			require.Len(t, input[2].Get("tools").Array(), tc.wantTools)
			require.Equal(t, "message", input[3].Get("type").String())
			require.Equal(t, "user", input[3].Get("role").String())
			parts := input[3].Get("content").Array()
			require.Equal(t, tc.wantText, parts[0].Get("text").String())
			if tc.wantUser == "" {
				require.Len(t, parts, 1)
				return
			}
			require.Len(t, parts, 2)
			require.Equal(t, `{"type":"input_text","text":"`+tc.wantUser+`"}`, parts[1].Raw)
		})
	}

	t.Run("reference only adds no message", func(t *testing.T) {
		body := nativeToolSearchJSON(t, toolSearchResultRequest(t, `"content":[{"type":"tool_reference","tool_name":"WebFetch"}]`, ""))
		require.Len(t, gjson.GetBytes(body, "input").Array(), 3)
	})
}

func TestResponsesToAnthropic_RestoresToolSearchCall(t *testing.T) {
	var resp ResponsesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_1","status":"completed","output":[
		{"type":"tool_search_call","call_id":"call_search","execution":"client","status":"completed","arguments":{"query":"select:WebFetch","max_results":5}}]}`), &resp))

	out := ResponsesToAnthropic(&resp, "gpt-6-astra")
	require.Len(t, out.Content, 1)
	block := out.Content[0]
	require.Equal(t, "tool_use", block.Type)
	require.Equal(t, "call_search", block.ID)
	require.Equal(t, "ToolSearch", block.Name)
	require.JSONEq(t, `{"query":"select:WebFetch","max_results":5}`, string(block.Input))
	require.Equal(t, "tool_use", AnthropicStopReasonString(out.StopReason))
}

func TestResponsesEventToAnthropic_RestoresToolSearchCall(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	var events []AnthropicStreamEvent
	for _, raw := range []string{
		`{"type":"response.created","response":{"id":"resp_1","model":"gpt-6-astra"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"tool_search_call","call_id":"call_search","execution":"client"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"tool_search_call","call_id":"call_search","execution":"client","status":"completed","arguments":{"query":"docs","max_results":5}}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`,
	} {
		var evt ResponsesStreamEvent
		require.NoError(t, json.Unmarshal([]byte(raw), &evt))
		events = append(events, ResponsesEventToAnthropicEvents(&evt, state)...)
	}

	var start, delta, stop *AnthropicStreamEvent
	for i := range events {
		switch events[i].Type {
		case "content_block_start":
			start = &events[i]
		case "content_block_delta":
			delta = &events[i]
		case "content_block_stop":
			stop = &events[i]
		}
	}
	require.NotNil(t, start)
	require.Equal(t, "tool_use", start.ContentBlock.Type)
	require.Equal(t, "call_search", start.ContentBlock.ID)
	require.Equal(t, "ToolSearch", start.ContentBlock.Name)
	require.NotNil(t, delta)
	require.Equal(t, "input_json_delta", delta.Delta.Type)
	require.JSONEq(t, `{"query":"docs","max_results":5}`, delta.Delta.PartialJSON)
	require.NotNil(t, stop)
	require.Equal(t, *start.Index, *stop.Index)

	last := events[len(events)-2]
	require.Equal(t, "message_delta", last.Type)
	require.Equal(t, "tool_use", last.Delta.StopReason)
}

func TestResponsesEventToAnthropic_RecoversTerminalToolSearchOnce(t *testing.T) {
	for _, tc := range []struct {
		name, execution string
		sendDone        bool
		pendingClient   bool
		missingArgs     bool
		expectedCalls   int
	}{
		{name: "terminal only", execution: "client", expectedCalls: 1},
		{name: "already emitted", execution: "client", sendDone: true, expectedCalls: 1},
		{name: "already executed on server", execution: "server", sendDone: true},
		{name: "server terminal supersedes pending client hint", execution: "server", sendDone: true, pendingClient: true},
		{name: "completed call without arguments", execution: "client", missingArgs: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := NewResponsesEventToAnthropicState()
			responses := &ResponsesResponse{ID: "resp_search", Status: "completed"}
			events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: responses}, state)
			call := ResponsesOutput{Type: "tool_search_call", ID: "search_1", Status: "completed",
				CallID: "call_search", Execution: tc.execution, Arguments: `{"query":"read"}`}
			if tc.missingArgs {
				call.Arguments = ""
			}
			if tc.sendDone {
				done := call
				outputIndex := 0
				if tc.pendingClient {
					done.Execution = "client"
					done.CallID = ""
					outputIndex = 2
				}
				events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
					Type: "response.output_item.done", OutputIndex: outputIndex, Item: &done,
				}, state)...)
			}
			responses.Output = []ResponsesOutput{call}
			events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
				Type: "response.completed", Response: responses,
			}, state)...)
			var toolCalls int
			for _, event := range events {
				if event.Type == "content_block_start" && event.ContentBlock.Name == ToolSearchToolName {
					toolCalls++
				}
			}
			require.Equal(t, tc.expectedCalls, toolCalls)
			stopReason := "end_turn"
			if tc.expectedCalls != 0 {
				stopReason = "tool_use"
			}
			require.Equal(t, stopReason, events[len(events)-2].Delta.StopReason)
			buffered := ResponsesToAnthropic(responses, "gpt-test")
			require.Equal(t, stopReason, AnthropicStopReasonString(buffered.StopReason))
		})
	}
}

func TestResponsesEventToAnthropic_IncompleteTerminalSuppressesPendingServerToolSearch(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
	call := ResponsesOutput{Type: "tool_search_call", CallID: "call_search", Arguments: `{"query":"initial"}`}
	for _, previousIndex := range []int{2, 4} {
		require.Empty(t, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type: "response.output_item.done", OutputIndex: previousIndex, Item: &call,
		}, state))
	}
	finished := call
	finished.Execution = "server"
	finished.Arguments = `{"query":"final"}`
	events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
		Type: "response.incomplete",
		Response: &ResponsesResponse{
			Status: "incomplete", Output: []ResponsesOutput{finished},
		},
	}, state)
	for _, event := range events {
		require.NotEqual(t, "content_block_start", event.Type)
	}
	require.Empty(t, state.toolSearchPending)
}

func TestBufferedToolSearchCoalescesRepeatedDoneCalls(t *testing.T) {
	accumulator := NewBufferedResponseAccumulator()
	call := ResponsesOutput{Type: "tool_search_call", ID: "search_1", CallID: "call_search",
		Status: "completed", Execution: "client", Arguments: `{"query":"docs"}`}
	accumulator.ProcessEvent(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &call})
	repeated := ResponsesOutput{Type: "tool_search_call", CallID: call.CallID}
	accumulator.ProcessEvent(&ResponsesStreamEvent{Type: "response.output_item.done", Item: &repeated})
	response := &ResponsesResponse{Status: "completed"}
	accumulator.SupplementResponseOutput(response)
	require.Equal(t, []ResponsesOutput{call}, response.Output)
	require.Len(t, ResponsesToAnthropic(response, "test").Content, 1)
}

func TestResponsesEventToAnthropic_IncompleteTerminalRetainsCompletedClientToolSearch(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &ResponsesResponse{}}, state)
	unfinished := &ResponsesStreamEvent{
		Type: "response.output_item.done",
		Item: &ResponsesOutput{
			Type: "tool_search_call", CallID: "call_unfinished", Execution: "client",
			Status: "incomplete", Arguments: `{"query":`,
		},
	}
	require.Empty(t, ResponsesEventToAnthropicEvents(unfinished, state))
	var event ResponsesStreamEvent
	require.NoError(t, json.Unmarshal([]byte(`{
		"type":"response.incomplete","response":{"status":"incomplete",
		"incomplete_details":{"reason":"max_output_tokens"},
		"output":[{"type":"tool_search_call","call_id":"call_search","execution":"client","status":"completed","arguments":{"query":"docs"}},
		{"type":"tool_search_call","call_id":"partial","execution":"client","status":"in_progress","arguments":{"query":"partial"}}]}
	}`), &event))

	events := ResponsesEventToAnthropicEvents(&event, state)
	require.Len(t, events, 5)
	require.NotNil(t, events[0].ContentBlock)
	require.Equal(t, "tool_use", events[0].ContentBlock.Type)
	require.Equal(t, "call_search", events[0].ContentBlock.ID)
	require.JSONEq(t, `{"query":"docs"}`, events[1].Delta.PartialJSON)
	require.Equal(t, "max_tokens", events[3].Delta.StopReason)

	buffered := ResponsesToAnthropic(event.Response, "gpt-test")
	require.Len(t, buffered.Content, 1)
	require.Equal(t, "tool_use", buffered.Content[0].Type)
	require.Equal(t, "call_search", buffered.Content[0].ID)
	require.JSONEq(t, `{"query":"docs"}`, string(buffered.Content[0].Input))
	require.Equal(t, "max_tokens", AnthropicStopReasonString(buffered.StopReason))
}
