package v2

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	sdk "github.com/coder/acp-go-sdk"
)

// ToolCallUpdate is a v2 upsert. Unset patches preserve fields, null resets
// defaults, and values replace fields. Metadata patches merge top-level keys.
// IDs belong to one invocation and must never be reused within the session.
type ToolCallUpdate struct {
	ToolCallID   string                                `json:"toolCallId"`
	Name         sdk.Patch[string]                     `json:"name,omitzero"`
	Title        sdk.Patch[string]                     `json:"title,omitzero"`
	Kind         sdk.Patch[string]                     `json:"kind,omitzero"`
	Status       sdk.Patch[string]                     `json:"status,omitzero"`
	Content      sdk.Patch[[]json.RawMessage]          `json:"content,omitzero"`
	Locations    sdk.Patch[[]ToolCallLocation]         `json:"locations,omitzero"`
	RawInput     sdk.Patch[json.RawMessage]            `json:"rawInput,omitzero"`
	RawOutput    sdk.Patch[json.RawMessage]            `json:"rawOutput,omitzero"`
	Capabilities sdk.Patch[map[string]json.RawMessage] `json:"capabilities,omitzero"`
	Meta         sdk.Patch[map[string]json.RawMessage] `json:"_meta,omitzero"`
}

type ToolCallLocation struct {
	Path string                     `json:"path"`
	Line *uint32                    `json:"line,omitempty"`
	Meta map[string]json.RawMessage `json:"_meta,omitempty"`
}

type toolSnapshot struct {
	cancel        context.CancelFunc
	userCancelled bool
	owner         string
	fields        map[string]json.RawMessage
	content       []json.RawMessage
}

type historyEntry struct {
	child    *managedSession
	timeline *timelineItem
	message  *messageSnapshot
	tool     *toolSnapshot
	terminal *terminalSnapshot
}

func (entry historyEntry) replayLocked(session *managedSession) error {
	if entry.child != nil {
		return entry.child.replayChildLocked(session)
	}
	if entry.timeline != nil {
		if entry.timeline.update == nil {
			return nil
		}
		return entry.timeline.replayLocked(session)
	}
	if entry.terminal != nil {
		return session.sendLocked(entry.terminal.snapshot())
	}
	if entry.message != nil {
		return entry.message.sendLocked(session, true)
	}
	// _meta is itself a merge patch. Reset first so a receiver retaining an older
	// view cannot keep keys that were deleted while disconnected.
	tool := entry.tool
	if string(tool.fields["_meta"]) != "null" {
		if err := session.sendLocked(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": tool.fields["toolCallId"], "_meta": nil}); err != nil {
			return err
		}
	}
	snapshot := make(map[string]json.RawMessage, len(tool.fields)+1)
	for k, v := range tool.fields {
		snapshot[k] = v
	}
	if !largeBlocks(tool.content) {
		snapshot["content"], _ = json.Marshal(tool.content)
		if toolFieldBytes(snapshot) <= maxBlockBytes {
			return session.sendLocked(snapshot)
		}
	}
	snapshot["content"] = json.RawMessage(`[]`)
	return session.sendToolLocked(snapshot, tool.content)
}

func finalToolStatus(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}
func knownToolStatus(status string) bool {
	return status == "pending" || status == "in_progress" || status == "paused" || finalToolStatus(status)
}

// ToolCall emits a validated upsert and retains it for full session replay.
// Successful tools must explicitly report completed before the handler returns.
// Any unfinished foreground tool is finalized as failed (or cancelled).
func (turn *Turn) ToolCall(update ToolCallUpdate) error {
	raw, err := json.Marshal(update)
	if err != nil {
		return err
	}
	session := turn.session
	session.mu.Lock()
	defer session.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	return turn.toolCallLocked(raw)
}

// CancellableTool advertises cancellation for exactly this operation. The
// callback must signal cancellation without blocking. The handler owns drain
// and reports the final status, which may race the cancellation request.
func (turn *Turn) CancellableTool(update ToolCallUpdate, cancel context.CancelFunc) error {
	if cancel == nil {
		return errors.New("missing cancellation callback")
	}
	raw, err := json.Marshal(update)
	if err != nil {
		return err
	}
	turn.session.mu.Lock()
	defer turn.session.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	return turn.applyToolLocked(raw, cancel)
}

func (turn *Turn) toolCallLocked(raw json.RawMessage) error { return turn.applyToolLocked(raw, nil) }
func (turn *Turn) applyToolLocked(raw json.RawMessage, cancel context.CancelFunc) error {
	var patch map[string]json.RawMessage
	if json.Unmarshal(raw, &patch) != nil || patch == nil {
		return errors.New("tool update must be an object")
	}
	id, ok := requiredString(patch, "toolCallId")
	if !ok {
		return errors.New("toolCallId is required")
	}
	old := turn.session.tools[id]
	if old != nil && old.owner != turn.toolOwner {
		return errors.New("toolCallId belongs to another invocation")
	}
	fields := map[string]json.RawMessage{"sessionUpdate": json.RawMessage(`"tool_call_update"`), "toolCallId": patch["toolCallId"], "name": json.RawMessage(`null`), "title": json.RawMessage(`null`), "kind": json.RawMessage(`"other"`), "status": json.RawMessage(`"pending"`), "locations": json.RawMessage(`[]`), "rawInput": json.RawMessage(`null`), "rawOutput": json.RawMessage(`null`), "capabilities": json.RawMessage(`null`), "_meta": json.RawMessage(`null`)}
	content := []json.RawMessage{}
	if old != nil {
		for k, v := range old.fields {
			fields[k] = v
		}
		content = old.content
	}
	var previous string
	_ = json.Unmarshal(fields["status"], &previous)
	for k, v := range patch {
		switch k {
		case "toolCallId":
		case "name", "title", "kind", "status":
			if string(v) == "null" {
				switch k {
				case "kind":
					v = json.RawMessage(`"other"`)
				case "status":
					v = json.RawMessage(`"pending"`)
				}
			} else {
				var s string
				if json.Unmarshal(v, &s) != nil {
					return errors.New("tool string field is malformed")
				}
			}
			fields[k] = v
		case "content":
			var items []json.RawMessage
			if json.Unmarshal(v, &items) != nil {
				return errors.New("tool content must be an array")
			}
			for _, item := range items {
				if !validToolContent(item) {
					return errors.New("malformed tool content")
				}
			}
			if items == nil {
				items = []json.RawMessage{}
			}
			content = items
		case "locations":
			var locations []ToolCallLocation
			if json.Unmarshal(v, &locations) != nil {
				return errors.New("malformed tool locations")
			}
			for _, loc := range locations {
				if !filepath.IsAbs(loc.Path) || (loc.Line != nil && *loc.Line == 0) {
					return errors.New("tool location requires an absolute path and positive line")
				}
			}
			if string(v) == "null" {
				v = json.RawMessage(`[]`)
			}
			fields[k] = v
		case "rawInput", "rawOutput":
			fields[k] = v
		case "capabilities":
			var caps map[string]json.RawMessage
			if json.Unmarshal(v, &caps) != nil {
				return errors.New("tool capabilities must be an object")
			}
			if presentValue(caps["cancel"]) {
				return errors.New("use CancellableTool to advertise cancellation")
			}
			fields[k] = v
		case "_meta":
			if string(v) == "null" {
				fields[k] = v
				break
			}
			var delta map[string]json.RawMessage
			if json.Unmarshal(v, &delta) != nil || delta == nil {
				return errors.New("tool metadata must be an object")
			}
			meta := map[string]json.RawMessage{}
			_ = json.Unmarshal(fields[k], &meta)
			if meta == nil {
				meta = map[string]json.RawMessage{}
			}
			for key, value := range delta {
				if string(value) == "null" {
					delete(meta, key)
				} else {
					meta[key] = value
				}
			}
			fields[k], _ = json.Marshal(meta)
		default:
			return errors.New("unknown tool update field")
		}
	}
	var status string
	_ = json.Unmarshal(fields["status"], &status)
	if !knownToolStatus(status) {
		return errors.New("invalid tool status")
	}
	if (previous != "pending" && status == "pending") || (finalToolStatus(previous) && status != previous) {
		return errors.New("invalid tool status transition")
	}
	if cancel != nil {
		if finalToolStatus(status) {
			return errors.New("cannot attach cancellation to finished tool")
		}
		caps := decodeObject(fields["capabilities"])
		if caps == nil {
			caps = map[string]json.RawMessage{}
		}
		caps["cancel"] = json.RawMessage(`{}`)
		fields["capabilities"], _ = json.Marshal(caps)
		patch["capabilities"] = fields["capabilities"]
	} else if old != nil && old.cancel != nil && finalToolStatus(status) {
		caps := decodeObject(fields["capabilities"])
		delete(caps, "cancel")
		fields["capabilities"], _ = json.Marshal(caps)
		patch["capabilities"] = fields["capabilities"]
	}
	// Validate the full retained state as well as this patch. Small
	// independent patches can otherwise create an un-replayable snapshot.
	patch["sessionUpdate"] = json.RawMessage(`"tool_call_update"`)
	var chunks []json.RawMessage
	if _, replaces := patch["content"]; replaces && (largeBlocks(content) || toolFieldBytes(patch) > maxBlockBytes) {
		for _, item := range content {
			if !fitsBlock(id, item) {
				return errors.New("tool content exceeds the message limit")
			}
		}
		chunks = content
		patch["content"] = json.RawMessage(`[]`)
	}
	if toolFieldBytes(patch) > maxBlockBytes || toolFieldBytes(fields) > maxBlockBytes {
		return errors.New("tool metadata exceeds the message limit")
	}
	if old == nil {
		old = &toolSnapshot{owner: turn.toolOwner}
		if turn.session.tools == nil {
			turn.session.tools = map[string]*toolSnapshot{}
		}
		turn.session.tools[id] = old
		turn.ownedTools = append(turn.ownedTools, old)
		turn.session.history = append(turn.session.history, historyEntry{tool: old})
	}
	if _, ok := patch["capabilities"]; ok {
		old.cancel = cancel
	}
	old.fields = fields
	old.content = content
	turn.session.info.UpdatedAt = time.Now().UTC()
	return turn.session.sendToolLocked(patch, chunks)
}

// ToolContent appends one content item without replacing earlier items.
func (turn *Turn) ToolContent(id string, content json.RawMessage) error {
	if !fitsBlock(id, content) {
		return errors.New("tool content exceeds the message limit")
	}
	if !validToolContent(content) {
		return errors.New("malformed tool content")
	}
	owned := append(json.RawMessage(nil), content...)
	session := turn.session
	session.mu.Lock()
	defer session.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	tool := session.tools[id]
	if tool == nil {
		raw, _ := json.Marshal(ToolCallUpdate{ToolCallID: id})
		if err := turn.toolCallLocked(raw); err != nil {
			return err
		}
		tool = session.tools[id]
	}
	if tool.owner != turn.toolOwner {
		return errors.New("unknown toolCallId for invocation")
	}
	tool.content = append(tool.content, owned)
	session.info.UpdatedAt = time.Now().UTC()
	return session.sendLocked(map[string]any{"sessionUpdate": "tool_call_content_chunk", "toolCallId": id, "content": owned})
}
func validToolContent(raw json.RawMessage) bool {
	fields, err := requestFields(raw, false)
	if err != nil {
		return false
	}
	kind, ok := requiredString(fields, "type")
	if !ok {
		return false
	}
	switch kind {
	case "content":
		return validOutputContent(fields["content"])
	case "diff":
		var changes []json.RawMessage
		if json.Unmarshal(fields["changes"], &changes) != nil || len(changes) == 0 {
			return false
		}
		for _, raw := range changes {
			change, e := requestFields(raw, false)
			if e != nil {
				return false
			}
			operation, ok := requiredString(change, "operation")
			if !ok {
				return false
			}
			switch operation {
			case "add", "delete", "modify":
				if !absoluteString(change, "path") {
					return false
				}
			case "move", "copy":
				if !absoluteString(change, "oldPath") || !absoluteString(change, "path") {
					return false
				}
			}
		}
		if presentValue(fields["patch"]) {
			patch, e := requestFields(fields["patch"], false)
			if e != nil {
				return false
			}
			_, formatOK := requiredString(patch, "format")
			_, textOK := requiredString(patch, "text")
			if !formatOK || !textOK {
				return false
			}
		}
		return true
	case "session":
		_, ok := requiredString(fields, "sessionId")
		return ok
	case "terminal":
		_, ok := requiredString(fields, "terminalId")
		return ok
	default:
		return true // Preserve future display variants without interpreting them.
	}
}
func (turn *Turn) finalizeToolsLocked(cancelled bool) {
	status := "failed"
	if cancelled {
		status = "cancelled"
	}
	for _, tool := range turn.ownedTools {
		var current string
		_ = json.Unmarshal(tool.fields["status"], &current)
		if finalToolStatus(current) {
			continue
		}
		outcome := status
		if tool.userCancelled {
			outcome = "cancelled"
		}
		tool.finishLocked(turn.session, outcome)
	}
}

func absoluteString(fields map[string]json.RawMessage, key string) bool {
	path, ok := requiredString(fields, key)
	return ok && filepath.IsAbs(path)
}

func validOutputContent(raw json.RawMessage) bool {
	fields, e := requestFields(raw, false)
	if e != nil {
		return false
	}
	kind, ok := requiredString(fields, "type")
	if !ok {
		return false
	}
	switch kind {
	case "text":
		_, ok := requiredString(fields, "text")
		return ok
	case "resource_link":
		_, nameOK := requiredString(fields, "name")
		_, uriOK := requiredString(fields, "uri")
		return nameOK && uriOK
	case "image", "audio":
		_, dataOK := requiredString(fields, "data")
		_, mimeOK := requiredString(fields, "mimeType")
		return dataOK && mimeOK
	case "resource":
		resource, e := requestFields(fields["resource"], false)
		if e != nil {
			return false
		}
		_, uriOK := requiredString(resource, "uri")
		_, textOK := requiredString(resource, "text")
		_, blobOK := requiredString(resource, "blob")
		return uriOK && (textOK || blobOK)
	default:
		return true
	}
}
