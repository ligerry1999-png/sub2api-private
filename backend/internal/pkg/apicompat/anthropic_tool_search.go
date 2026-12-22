package apicompat

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// ToolSearchToolName is Claude Code's client-executed tool-search tool. Under
// the native protocol it maps to the Responses `tool_search` tool, its
// tool_use to a `tool_search_call` and its tool_result to a
// `tool_search_output`; an upstream tool_search_call comes back under this name.
const ToolSearchToolName = "ToolSearch"

// emptyToolResultOutput is what convertToolResultOutput emits for a
// tool_result without text.
const emptyToolResultOutput = "(empty)"

// ApplyNativeToolSearch rewrites a Responses request produced by
// AnthropicToResponses so Claude Code's ToolSearch uses the native
// client-executed tool_search protocol of the ChatGPT/Codex backend.
//
// Deferred tools never reach the top-level tools: revealed definitions ride in
// the history's tool_search_output instead, so the top-level tools (the head of
// the prompt-cache prefix) stay identical before and after a reveal.
func ApplyNativeToolSearch(req *AnthropicRequest, out *ResponsesRequest) error {
	declared := false
	deferred := make(map[string]bool)
	for _, t := range req.Tools {
		if t.DeferLoading {
			deferred[t.Name] = true
		} else if t.Name == ToolSearchToolName {
			declared = true
		}
	}
	// The Responses API has no tool_choice value that forces tool_search or a
	// tool declared only in tool_search_output, so a request forcing either
	// keeps every tool and call as a plain function.
	if !declared || forcesHiddenTool(req.ToolChoice, deferred) {
		return nil
	}
	revealed, completeHistory := toolSearchReveals(req.Messages, deferred)
	if !completeHistory {
		// A compacted history can keep the tool call and discard its reveal.
		// Keep the function definitions so the retained calls still resolve.
		return nil
	}

	schemas := make(map[string]AnthropicTool, len(req.Tools))
	kept := make([]AnthropicTool, 0, len(req.Tools))
	for _, t := range req.Tools {
		schemas[t.Name] = t
		if t.DeferLoading {
			continue
		}
		kept = append(kept, t)
	}
	tools := convertAnthropicToolsToResponses(kept)
	for i, t := range tools {
		if t.Name == ToolSearchToolName {
			// Codex declares this tool without a name or strict.
			tools[i] = ResponsesTool{
				Type:        "tool_search",
				Execution:   "client",
				Description: t.Description,
				Parameters:  t.Parameters,
			}
		}
	}
	out.Tools = tools

	if len(revealed) == 0 {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(out.Input, &items); err != nil {
		return err
	}
	rewritten := make([]json.RawMessage, 0, len(items))
	var pendingText []string
	flush := func(next json.RawMessage) (json.RawMessage, error) {
		text := strings.Join(pendingText, "\n\n")
		pendingText = nil
		return userMessageWithLeadingText(next, text)
	}
	for _, raw := range items {
		var item ResponsesInputItem
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		if len(pendingText) > 0 && item.Type != "function_call_output" {
			// A tool_search_output has no field for the result text, so it rides
			// in the user message that follows the run of tool outputs.
			merged, err := flush(raw)
			if err != nil {
				return err
			}
			if item.Type == "message" && item.Role == "user" {
				raw = merged
			} else {
				rewritten = append(rewritten, merged)
			}
		}
		reveal, isSearch := revealed[item.CallID]
		if !isSearch {
			rewritten = append(rewritten, raw)
			continue
		}
		var native any
		switch item.Type {
		case "function_call":
			native = map[string]any{
				"type":      "tool_search_call",
				"call_id":   item.CallID,
				"execution": "client",
				"status":    "completed",
				"arguments": jsonObjectOrEmpty(item.Arguments),
			}
		case "function_call_output":
			loaded := make([]any, 0, len(reveal.toolNames))
			for _, name := range reveal.toolNames {
				t, ok := schemas[name]
				if !ok || !t.DeferLoading || unsupportedAnthropicServerTool(t.Type) {
					continue
				}
				loaded = append(loaded, map[string]any{
					"type":          "function",
					"name":          name,
					"description":   t.Description,
					"defer_loading": true,
					"strict":        false,
					"parameters":    normalizeToolParameters(t.InputSchema),
				})
			}
			native = map[string]any{
				"type":      "tool_search_output",
				"call_id":   item.CallID,
				"execution": "client",
				"status":    "completed",
				"tools":     loaded,
			}
			if item.Output != "" && (item.Output != emptyToolResultOutput || reveal.hasText) {
				pendingText = append(pendingText, item.Output)
			}
		default:
			rewritten = append(rewritten, raw)
			continue
		}
		encoded, err := json.Marshal(native)
		if err != nil {
			return err
		}
		rewritten = append(rewritten, encoded)
	}
	if len(pendingText) > 0 {
		tail, err := flush(nil)
		if err != nil {
			return err
		}
		rewritten = append(rewritten, tail)
	}
	input, err := json.Marshal(rewritten)
	if err != nil {
		return err
	}
	out.Input = input
	return nil
}

// userMessageWithLeadingText returns next with a separate input_text part for
// text placed ahead of its existing parts when next is a user message, and
// otherwise a new user message holding text. Existing parts stay untouched.
func userMessageWithLeadingText(next json.RawMessage, text string) (json.RawMessage, error) {
	lead, err := json.Marshal(ResponsesContentPart{Type: "input_text", Text: text})
	if err != nil {
		return nil, err
	}
	var msg ResponsesInputItem
	if len(next) > 0 && json.Unmarshal(next, &msg) == nil && msg.Type == "message" && msg.Role == "user" {
		var parts []json.RawMessage
		if json.Unmarshal(msg.Content, &parts) == nil {
			content, err := json.Marshal(append([]json.RawMessage{lead}, parts...))
			if err != nil {
				return nil, err
			}
			msg.Content = content
			return json.Marshal(msg)
		}
	}
	content, err := json.Marshal([]json.RawMessage{lead})
	if err != nil {
		return nil, err
	}
	return json.Marshal(ResponsesInputItem{Type: "message", Role: "user", Content: content})
}

func forcesHiddenTool(raw json.RawMessage, deferred map[string]bool) bool {
	var choice struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &choice) != nil {
		return false
	}
	return choice.Type == "tool" && (choice.Name == ToolSearchToolName || deferred[choice.Name])
}

type nativeToolSearchReveal struct {
	toolNames []string
	hasText   bool
}

// toolSearchReveals maps each ToolSearch call to its referenced tools and the
// presence of actual result text. The function bridge may synthesize "(empty)".
func toolSearchReveals(msgs []AnthropicMessage, deferred map[string]bool) (map[string]nativeToolSearchReveal, bool) {
	reveals := make(map[string]nativeToolSearchReveal)
	loaded := make(map[string]bool)
	for _, m := range msgs {
		var blocks []AnthropicContentBlock
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			switch {
			case b.Type == "tool_use" && b.Name == ToolSearchToolName && b.ID != "":
				reveals[toResponsesCallID(b.ID)] = nativeToolSearchReveal{}
			case b.Type == "tool_use" && deferred[b.Name] && !loaded[b.Name]:
				return nil, false
			case b.Type == "tool_result":
				id := toResponsesCallID(b.ToolUseID)
				reveal, isSearch := reveals[id]
				if !isSearch {
					continue
				}
				var inner []AnthropicContentBlock
				if json.Unmarshal(b.Content, &inner) != nil {
					var text string
					if json.Unmarshal(b.Content, &text) == nil && text != "" {
						reveal.hasText = true
					}
				}
				seen := make(map[string]bool)
				for _, ib := range inner {
					if ib.Type == "text" && ib.Text != "" {
						reveal.hasText = true
					}
					if ib.Type == "tool_reference" && ib.ToolName != "" && !seen[ib.ToolName] {
						seen[ib.ToolName] = true
						loaded[ib.ToolName] = true
						reveal.toolNames = append(reveal.toolNames, ib.ToolName)
					}
				}
				reveals[id] = reveal
			}
		}
	}
	return reveals, true
}

// toolSearchCallToolUse turns an upstream tool_search_call back into the
// ToolSearch tool_use Claude Code executes; its call_id round-trips as the
// tool_use id that the next turn's tool_result answers.
func toolSearchCallToolUse(item ResponsesOutput) AnthropicContentBlock {
	return AnthropicContentBlock{
		Type:  "tool_use",
		ID:    nonEmpty(item.CallID, item.ID),
		Name:  ToolSearchToolName,
		Input: jsonObjectOrEmpty(item.Arguments),
	}
}

// jsonObjectOrEmpty keeps raw when it is a JSON object; both tool_search_call
// arguments and tool_use input must be objects.
func jsonObjectOrEmpty(raw string) json.RawMessage {
	var probe map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &probe) != nil || probe == nil {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(raw)
}

func compatibleToolSearchIDs(a, b ResponsesOutput) bool {
	return a.Type == "tool_search_call" && b.Type == "tool_search_call" &&
		(a.CallID == "" || b.CallID == "" || a.CallID == b.CallID) &&
		(a.ID == "" || b.ID == "" || a.ID == b.ID)
}

func sameToolSearchOutput(a, b ResponsesOutput) bool {
	return compatibleToolSearchIDs(a, b) &&
		(a.Execution == "" || b.Execution == "" || a.Execution == b.Execution) &&
		sameOptionalJSON(a.Arguments, b.Arguments)
}

func sameToolSearchIdentity(a, b ResponsesOutput) bool {
	if a.Type != "tool_search_call" || b.Type != "tool_search_call" {
		return false
	}
	if a.CallID != "" && b.CallID != "" {
		return a.CallID == b.CallID
	}
	return a.ID != "" && a.ID == b.ID
}

func completeToolSearchOutput(item *ResponsesOutput, fallback ResponsesOutput) {
	item.ID = nonEmpty(item.ID, fallback.ID)
	item.CallID = nonEmpty(item.CallID, fallback.CallID)
	item.Arguments = nonEmpty(item.Arguments, fallback.Arguments)
	item.Execution = nonEmpty(item.Execution, fallback.Execution)
	item.Status = nonEmpty(item.Status, fallback.Status)
}

func sameOptionalJSON(a, b string) bool {
	if a == "" || b == "" || a == b {
		return true
	}
	left, leftOK := decodeToolJSON([]byte(a))
	right, rightOK := decodeToolJSON([]byte(b))
	return leftOK && rightOK && reflect.DeepEqual(left, right)
}

func resToAnthMergePendingToolSearch(item *ResponsesOutput, outputIndex int, terminal bool, state *ResponsesEventToAnthropicState) bool {
	atIndex := state.toolSearchPending[outputIndex]
	if terminal && (item.CallID != "" || item.ID != "") {
		// A terminal snapshot can reorder or omit preceding items. Reconcile
		// every earlier occurrence of this call before falling back to position.
		identity := *item
		matched := sameToolSearchIdentity(atIndex, identity)
		if matched {
			completeToolSearchOutput(item, atIndex)
			delete(state.toolSearchPending, outputIndex)
		}
		for _, index := range slices.Sorted(maps.Keys(state.toolSearchPending)) {
			pending := state.toolSearchPending[index]
			if sameToolSearchIdentity(pending, identity) {
				completeToolSearchOutput(item, pending)
				delete(state.toolSearchPending, index)
				matched = true
			}
		}
		if matched {
			return true
		}
	}
	if sameToolSearchOutput(atIndex, *item) {
		completeToolSearchOutput(item, atIndex)
		delete(state.toolSearchPending, outputIndex)
		return true
	}
	return false
}

func resToAnthHandleToolSearchDone(item ResponsesOutput, outputIndex int, terminal bool, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if item.Execution == "server" || (item.Status != "" && item.Status != "completed") {
		return nil
	}
	hasArguments := strings.TrimSpace(item.Arguments) != ""
	if !terminal && (item.CallID == "" || item.Execution == "" || !hasArguments) {
		// Wait for any missing call ID, execution mode, or arguments before
		// committing this as a client tool call.
		if state.toolSearchPending == nil {
			state.toolSearchPending = make(map[int]ResponsesOutput)
		}
		state.toolSearchPending[outputIndex] = item
		return nil
	}
	if !hasArguments {
		return nil
	}
	keys := make([]string, 0, 2)
	if item.CallID != "" {
		keys = append(keys, "call:"+item.CallID)
	}
	if item.ID != "" {
		keys = append(keys, "item:"+item.ID)
	}
	if len(keys) == 0 {
		keys = append(keys, "index:"+strconv.Itoa(outputIndex))
	}
	alreadyEmitted := terminal && sameToolSearchOutput(state.toolSearchEmittedAt[outputIndex], item)
	if state.toolSearchEmitted == nil {
		state.toolSearchEmitted = make(map[string]bool)
	}
	for _, key := range keys {
		alreadyEmitted = alreadyEmitted || state.toolSearchEmitted[key]
		state.toolSearchEmitted[key] = true
	}
	if alreadyEmitted {
		return nil
	}
	if !terminal {
		if state.toolSearchEmittedAt == nil {
			state.toolSearchEmittedAt = make(map[int]ResponsesOutput)
		}
		state.toolSearchEmittedAt[outputIndex] = item
	}
	events := closeCurrentBlock(state)
	block := toolSearchCallToolUse(item)
	input := block.Input
	block.Input = json.RawMessage(`{}`)
	idx := state.ContentBlockIndex
	state.HasToolCall = true
	events = append(events,
		AnthropicStreamEvent{Type: "content_block_start", Index: &idx, ContentBlock: &block},
		AnthropicStreamEvent{Type: "content_block_delta", Index: &idx, Delta: &AnthropicDelta{Type: "input_json_delta", PartialJSON: string(input)}},
		AnthropicStreamEvent{Type: "content_block_stop", Index: &idx},
	)
	state.ContentBlockIndex++
	return events
}

func resToAnthFlushPendingToolSearches(state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	var events []AnthropicStreamEvent
	for _, index := range slices.Sorted(maps.Keys(state.toolSearchPending)) {
		item := state.toolSearchPending[index]
		delete(state.toolSearchPending, index)
		events = append(events, resToAnthHandleToolSearchDone(item, index, true, state)...)
	}
	return events
}
