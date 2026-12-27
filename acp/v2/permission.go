package v2

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

type PermissionOption struct {
	OptionID string                     `json:"optionId"`
	Name     string                     `json:"name"`
	Kind     string                     `json:"kind"`
	Meta     map[string]json.RawMessage `json:"_meta,omitempty"`
}

// PermissionRequest describes an approval scoped by the caller. ToolCall and
// Subject are mutually exclusive. Subject preserves command or future subjects.
// Callers offering *_always must remember and enforce the decision's scope;
// the manager never infers a scope or grants subsequent requests automatically.
type PermissionRequest struct {
	Title       string
	Description *string
	Options     []PermissionOption
	ToolCall    *ToolCallUpdate
	Subject     json.RawMessage
	Meta        map[string]json.RawMessage
}

type PermissionDecision struct {
	Allowed  bool
	OptionID string
	Kind     string
}

type permissionWait struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// RequestPermission blocks this invocation until the client responds or work is
// cancelled. Only a selected, offered allow kind approves. RPC failures and
// malformed, cancelled, or future outcomes never authorize work.
func (turn *Turn) RequestPermission(request PermissionRequest) (PermissionDecision, error) {
	return turn.RequestPermissionContext(turn.batch.ctx, request)
}

// RequestPermissionContext also abandons an outstanding request when its
// operation is stopped independently of the rest of the foreground work.
func (turn *Turn) RequestPermissionContext(ctx context.Context, request PermissionRequest) (decision PermissionDecision, err error) {
	if ctx.Err() != nil {
		return decision, ctx.Err()
	}
	// Marshal before taking ownership, so caller mutations after return cannot
	// alter replay or the offered choices used to interpret the response.
	if len(request.Options) == 0 {
		return decision, errors.New("permission requires options")
	}
	options := append([]PermissionOption(nil), request.Options...)
	offered := map[string]PermissionOption{}
	for _, option := range options {
		switch option.Kind {
		case "allow_once", "allow_always", "reject_once", "reject_always":
		default:
			return decision, errors.New("invalid permission option kind")
		}
		if _, duplicate := offered[option.OptionID]; duplicate {
			return decision, errors.New("duplicate permission option ID")
		}
		offered[option.OptionID] = option
	}
	if request.ToolCall != nil && len(request.Subject) != 0 {
		return decision, errors.New("permission subjects are mutually exclusive")
	}
	subject := append(json.RawMessage(nil), request.Subject...)
	if string(subject) == "null" {
		subject = nil
	}
	if request.ToolCall != nil {
		subject, err = json.Marshal(struct {
			Type     string          `json:"type"`
			ToolCall *ToolCallUpdate `json:"toolCall"`
		}{"tool_call", request.ToolCall})
		if err != nil {
			return decision, err
		}
	}
	var toolID string
	var toolPatch json.RawMessage
	if len(subject) != 0 {
		fields, e := requestFields(subject, false)
		if e != nil {
			return decision, errors.New("permission subject must be an object")
		}
		kind, ok := requiredString(fields, "type")
		if !ok {
			return decision, errors.New("permission subject requires type")
		}
		switch kind {
		case "tool_call":
			toolPatch = fields["toolCall"]
			var call map[string]json.RawMessage
			if json.Unmarshal(toolPatch, &call) != nil {
				return decision, errors.New("permission toolCall must be an object")
			}
			toolID, ok = requiredString(call, "toolCallId")
			if !ok {
				return decision, errors.New("permission toolCallId is required")
			}
		case "command":
			_, commandOK := requiredString(fields, "command")
			cwd, cwdOK := requiredString(fields, "cwd")
			if !commandOK || !cwdOK || !filepath.IsAbs(cwd) {
				return decision, errors.New("command subject requires command and absolute cwd")
			}
			if presentValue(fields["toolCallId"]) {
				toolID, ok = requiredString(fields, "toolCallId")
				if !ok {
					return decision, errors.New("malformed command toolCallId")
				}
			}
		}
	}
	params := map[string]any{"sessionId": turn.session.info.SessionID, "title": request.Title, "options": options}
	if request.Meta != nil {
		params["_meta"] = request.Meta
	}
	if request.Description != nil {
		params["description"] = *request.Description
	}
	if len(subject) != 0 {
		params["subject"] = subject
	}
	// Freeze the complete request before releasing the session lock.
	payload, err := json.Marshal(params)
	if err != nil {
		return decision, err
	}
	session := turn.session
	session.mu.Lock()
	if err = turn.checkLocked(); err != nil {
		session.mu.Unlock()
		return decision, err
	}
	if len(toolPatch) != 0 {
		if err = turn.toolCallLocked(toolPatch); err != nil {
			session.mu.Unlock()
			return decision, err
		}
	} else if toolID != "" {
		tool := session.tools[toolID]
		if tool == nil || tool.owner != turn.toolOwner {
			session.mu.Unlock()
			return decision, errors.New("permission tool belongs to another invocation")
		}
	}
	waitCtx, cancel := context.WithCancel(turn.batch.ctx)
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	wait := &permissionWait{cancel: cancel, done: make(chan struct{})}
	if turn.permissions == nil {
		turn.permissions = map[*permissionWait]struct{}{}
	}
	turn.permissions[wait] = struct{}{}
	requestFn := session.owner.request
	_ = turn.waitingStateLocked()
	session.mu.Unlock()
	raw, rpcErr, transportErr := requestFn(waitCtx, "session/request_permission", json.RawMessage(payload))
	cancel()
	session.mu.Lock()
	defer session.mu.Unlock()
	defer close(wait.done)
	delete(turn.permissions, wait)
	if turn.checkLocked() != nil {
		return PermissionDecision{}, context.Canceled
	}
	if ctx.Err() != nil {
		transportErr = context.Canceled
	}
	if transportErr != nil {
		err = transportErr
	} else if rpcErr != nil {
		err = errors.New("permission request failed: " + rpcErr.Message)
	} else {
		// Use required exact JSON strings; null or invalid envelopes fail closed.
		fields, e := requestFields(raw, false)
		if e == nil {
			outcome, e := requestFields(fields["outcome"], false)
			if e == nil {
				kind, valid := requiredString(outcome, "outcome")
				if valid && kind == "selected" {
					id, valid := requiredString(outcome, "optionId")
					option, found := offered[id]
					if valid && found {
						decision = PermissionDecision{Allowed: acp.PermissionKindAllows(option.Kind), OptionID: id, Kind: option.Kind}
					}
				}
			}
		}
	}
	if !decision.Allowed && toolID != "" {
		tool := session.tools[toolID]
		var status string
		_ = json.Unmarshal(tool.fields["status"], &status)
		if !finalToolStatus(status) {
			tool.finishLocked(session, "cancelled")
		}
	}
	_ = turn.waitingStateLocked()
	return decision, err
}

func (turn *Turn) waitingStateLocked() error {
	state := "running"
	if turn.manualWaiting || len(turn.permissions) > 0 {
		state = "requires_action"
	}
	if turn.session.state.State == state {
		return nil
	}
	turn.session.state = foregroundState{SessionUpdate: "state_update", State: state, Background: []json.RawMessage{}}
	return turn.session.sendLocked(turn.session.state)
}
