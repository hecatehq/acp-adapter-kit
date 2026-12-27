package v2

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

func (tool *toolSnapshot) finishLocked(s *managedSession, status string) {
	tool.cancel = nil
	tool.fields["status"], _ = json.Marshal(status)
	caps := decodeObject(tool.fields["capabilities"])
	delete(caps, "cancel")
	tool.fields["capabilities"], _ = json.Marshal(caps)
	_ = s.sendLocked(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": tool.fields["toolCallId"], "status": status, "capabilities": caps})
}

func (c *sessionConnection) cancelTool(_ *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	f := decodeObject(raw)
	id, ok := requiredString(f, "sessionId")
	toolID, valid := requiredString(f, "toolCallId")
	if !ok || !valid {
		return nil, invalidParams("sessionId and toolCallId are required")
	}
	s := c.manager.lookup(id)
	if s == nil {
		return nil, unknownSession(id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner != c || s.closing {
		return nil, unknownSession(id)
	}
	tool := s.tools[toolID]
	if tool == nil || tool.cancel == nil {
		return nil, invalidParams("tool is unknown, finished, or not cancellable")
	}
	tool.userCancelled = true
	tool.cancel()
	return struct{}{}, nil
}

type backgroundWork struct {
	reference json.RawMessage
	entry     historyEntry
	cancel    context.CancelFunc
}

func (s *managedSession) listLocked(work *backgroundWork) error {
	s.background = append(s.background, work)
	if err := s.sendLocked(s.state); err != nil {
		work.removeLocked(s)
		return err
	}
	return nil
}

func (work *backgroundWork) removeLocked(s *managedSession) {
	work.cancel()
	i := slices.Index(s.background, work)
	s.background = slices.Delete(s.background, i, i+1)
	_ = s.sendLocked(s.state)
	if s.closing {
		s.finishCloseLocked()
	}
}

// BackgroundTool starts independent non-process work. The callback must
// honor cancellation and finish cleanup before returning. Foreground stop
// leaves it running; tool cancellation, close and disconnect stop it.
func (turn *Turn) BackgroundTool(update ToolCallUpdate, run func(context.Context) error) error {
	if run == nil {
		return errors.New("missing background tool handler")
	}
	raw, err := json.Marshal(update)
	if err != nil {
		return err
	}
	s := turn.session
	if s.parent != nil {
		return errors.New("background work must be owned by a root session")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	if s.tools[update.ToolCallID] != nil {
		return errors.New("background tool ID in use")
	}
	ctx, cancel := context.WithCancel(s.owner.ctx)
	// A separate owner prevents later foreground upserts and finalization.
	detached := &Turn{session: s, toolOwner: newMessageID()}
	if err := detached.applyToolLocked(raw, cancel); err != nil {
		cancel()
		return err
	}
	tool := s.tools[update.ToolCallID]
	ref, _ := json.Marshal(map[string]string{"type": "tool_call", "toolCallId": update.ToolCallID})
	work := &backgroundWork{reference: ref, cancel: cancel, entry: historyEntry{tool: tool}}
	if err := s.listLocked(work); err != nil {
		tool.finishLocked(s, "failed")
		return err
	}
	go func() {
		status := "failed"
		defer func() {
			if recover() != nil {
				status = "failed"
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if ctx.Err() != nil {
				status = "cancelled"
			}
			tool.finishLocked(s, status)
			work.removeLocked(s)
		}()
		if run(ctx) == nil {
			status = "completed"
		}
	}()
	return nil
}

// BackgroundTerminal lists a session-owned process once, as a terminal. The
// runner must stop on cancellation and return only after draining its children.
func (turn *Turn) BackgroundTerminal(id, command, cwd string, run func(context.Context, func([]byte) error) (*int64, *string)) error {
	if run == nil || !filepath.IsAbs(cwd) {
		return errors.New("terminal requires a runner and absolute cwd")
	}
	s := turn.session
	if s.parent != nil {
		return errors.New("background work must be owned by a root session")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	if s.terminals[id] != nil {
		return errors.New("terminal ID in use")
	}
	if s.terminals == nil {
		s.terminals = map[string]*terminalSnapshot{}
	}
	ctx, cancel := context.WithCancel(s.owner.ctx)
	term := &terminalSnapshot{owner: newMessageID(), id: id, command: command, cwd: cwd, cancel: cancel}
	if err := term.checkSize(); err != nil {
		cancel()
		return err
	}
	s.terminals[id] = term
	ref, _ := json.Marshal(map[string]string{"type": "terminal", "terminalId": id})
	work := &backgroundWork{reference: ref, cancel: cancel, entry: historyEntry{terminal: term}}
	s.history = append(s.history, work.entry)
	if err := s.sendLocked(term.snapshot()); err != nil {
		cancel()
		_ = term.exitLocked(s, nil, nil)
		return err
	}
	if err := s.listLocked(work); err != nil {
		_ = term.exitLocked(s, nil, nil)
		return err
	}
	go func() {
		var code *int64
		var signal *string
		defer func() {
			if recover() != nil {
				code, signal = nil, nil
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := term.exitLocked(s, code, signal); err != nil && term.exit == nil {
				// An unrepresentable signal must not leave the terminal live.
				_ = term.exitLocked(s, code, nil)
			}
			work.removeLocked(s)
		}()
		code, signal = run(ctx, func(data []byte) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return term.outputLocked(s, data)
		})
	}()
	return nil
}
