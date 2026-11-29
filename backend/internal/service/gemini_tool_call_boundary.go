package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// geminiToolCallBoundary tracks identity separately from the function name.
// Native object-valued args without IDs represent independent calls, including
// identical calls. String-valued arguments use stream mode even when the first
// chunk is already complete JSON; retain duplicate strings and the terminal
// object snapshot in that call. Without IDs, a terminal snapshot and a new
// identical call after strings are indistinguishable; prefer the snapshot.
type geminiToolCallBoundary struct {
	upstreamID string
	stringArgs bool
}

func (b *geminiToolCallBoundary) startsNewBlock(openName, seenJSON, argsJSON string, fc map[string]any) bool {
	name, _ := fc["name"].(string)
	if strings.TrimSpace(name) == "" {
		name = "tool"
	}
	if name != openName {
		return true
	}
	id, _ := fc["id"].(string)
	if id != "" && b.upstreamID != "" {
		return id != b.upstreamID
	}
	if !json.Valid([]byte(seenJSON)) {
		return false
	}
	// Keep the existing delta accumulator's duplicate/rewind behavior for a
	// string-argument call. Do not deduplicate separate complete native calls.
	if b.stringArgs && strings.HasPrefix(seenJSON, strings.TrimSuffix(argsJSON, "\u0000")) {
		return false
	}
	return true
}

func (b *geminiToolCallBoundary) observe(fc map[string]any) {
	if b.upstreamID == "" {
		b.upstreamID, _ = fc["id"].(string)
	}
	// The representation determines the mode, not whether the first string
	// happens to contain complete JSON. An object consumes the final snapshot,
	// allowing the next anonymous native object to be an independent call.
	_, b.stringArgs = fc["args"].(string)
}

func (b *geminiToolCallBoundary) argumentsJSON(seenJSON string, args any) string {
	switch v := args.(type) {
	case nil:
	case string:
		if strings.TrimSpace(v) != "" {
			return v
		}
	default:
		if encoded, err := json.Marshal(args); err == nil && len(encoded) > 0 {
			snapshot := string(encoded)
			if b.stringArgs && json.Valid([]byte(seenJSON)) {
				decoder := json.NewDecoder(strings.NewReader(seenJSON))
				decoder.UseNumber()
				var received any
				if decoder.Decode(&received) == nil {
					if canonical, err := json.Marshal(received); err == nil && string(canonical) == snapshot {
						// A terminal object may sort keys differently from
						// the string already sent to the client.
						return seenJSON
					}
				}
			}
			return snapshot
		}
	}
	return "{}"
}

// Identified argument fragments may arrive interleaved, but the downstream
// Messages converter can only have one content block open at a time.
type geminiDeferredToolPart struct {
	part       map[string]any
	arguments  geminiTextDelta
	upstreamID string
	waiting    bool
}

type geminiToolPartQueue struct {
	queued       []*geminiDeferredToolPart
	deferredByID map[string]*geminiDeferredToolPart
	completed    map[string]struct{}
	bytes        int64
}

func (q *geminiToolPartQueue) add(parts []map[string]any, frameBytes int, limit int64) ([]map[string]any, error) {
	if len(q.completed) > 0 {
		parts = slices.DeleteFunc(parts, func(part map[string]any) bool {
			call, _ := part["functionCall"].(map[string]any)
			id, _ := call["id"].(string)
			_, completed := q.completed[id]
			return completed
		})
	}
	if len(parts) == 0 {
		return nil, nil
	}
	var ready []map[string]any
	if len(q.queued) == 0 {
		first := len(parts)
		for i, part := range parts {
			call, _ := part["functionCall"].(map[string]any)
			id, _ := call["id"].(string)
			if id != "" && geminiStartsIncompleteArguments(call["args"]) {
				first = i
				break
			}
		}
		if first == len(parts) {
			return parts, nil
		}
		ready, parts = parts[:first:first], parts[first:]
	}
	q.bytes += int64(frameBytes)
	if q.bytes > limit {
		return nil, fmt.Errorf("%w: Gemini tool fragments exceed %d bytes", ErrUpstreamResponseBodyTooLarge, limit)
	}
	for _, part := range parts {
		call, _ := part["functionCall"].(map[string]any)
		id, _ := call["id"].(string)
		textArgs, stringArgs := call["args"].(string)
		if _, completed := q.completed[id]; completed {
			continue
		}
		var nestedSuffix bool
		startsContainer := geminiStartsArgumentContainer(textArgs)
		if id == "" && stringArgs && (!startsContainer || geminiIncompleteArguments(textArgs)) {
			// A fragment without an ID can continue a uniquely named pending call.
			// A container-shaped suffix must complete that exact argument.
			name, _ := call["name"].(string)
			for pendingID, pending := range q.deferredByID {
				start, _ := pending.part["functionCall"].(map[string]any)
				initialName, _ := start["name"].(string)
				if pending.waiting && name == initialName {
					if id != "" {
						id = "" // ambiguous among still-pending calls
						break
					}
					id = pendingID
				}
			}
			if startsContainer && id != "" {
				seen := q.deferredByID[id].arguments.seen.String()
				nestedSuffix = json.Valid([]byte(seen + strings.TrimSuffix(textArgs, "\u0000")))
				if !nestedSuffix {
					id = ""
				}
			}
		}
		if entry := q.deferredByID[id]; entry != nil {
			start, _ := entry.part["functionCall"].(map[string]any)
			name, _ := call["name"].(string)
			priorName, _ := start["name"].(string)
			if strings.TrimSpace(priorName) == "" && strings.TrimSpace(name) != "" {
				start["name"] = name
			}
			if signature, ok := part["thoughtSignature"].(string); ok && signature != "" {
				entry.part["thoughtSignature"] = signature
			}
			args := call["args"]
			if text, ok := args.(string); ok {
				switch {
				case nestedSuffix:
					_, _ = entry.arguments.seen.WriteString(strings.TrimSuffix(text, "\u0000"))
					args = entry.arguments.seen.String()
				case entry.waiting:
					entry.arguments.next(text)
					args = entry.arguments.seen.String()
				case strings.TrimSpace(strings.TrimSuffix(text, "\u0000")) == "":
					args = nil
				}
			}
			if args != nil && !geminiIncompleteArguments(args) {
				start["args"] = args
				entry.waiting = false
			}
			continue
		}
		entry := &geminiDeferredToolPart{part: part, upstreamID: id}
		if id != "" {
			if geminiStartsIncompleteArguments(call["args"]) {
				entry.arguments.next(textArgs)
				entry.waiting = true
			}
			if q.deferredByID == nil {
				q.deferredByID = make(map[string]*geminiDeferredToolPart)
			}
			q.deferredByID[id] = entry
		}
		q.queued = append(q.queued, entry)
	}
	for len(q.queued) > 0 && !q.queued[0].waiting {
		entry := q.queued[0]
		ready = append(ready, entry.part)
		if entry.upstreamID != "" {
			// A ready call can still gain a signature while an earlier
			// pending call blocks its position in the output queue.
			delete(q.deferredByID, entry.upstreamID)
			if q.completed == nil {
				q.completed = make(map[string]struct{})
			}
			q.completed[entry.upstreamID] = struct{}{}
		}
		q.queued[0] = nil
		q.queued = q.queued[1:]
	}
	if len(q.queued) == 0 {
		q.queued = nil
		q.bytes = 0
	}
	return ready, nil
}

func geminiIncompleteArguments(value any) bool {
	text, ok := value.(string)
	text = strings.TrimSpace(strings.TrimSuffix(text, "\u0000"))
	return ok && text != "" && !json.Valid([]byte(text))
}

func geminiStartsIncompleteArguments(value any) bool {
	text, _ := value.(string)
	// A suffix with a newly revealed call ID may belong to the already
	// emitted anonymous call. Queue only fragments that start a new value.
	return geminiStartsArgumentContainer(text) && geminiIncompleteArguments(value)
}

func geminiStartsArgumentContainer(text string) bool {
	text = strings.TrimSpace(text)
	return strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[")
}
