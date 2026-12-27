package v2

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

func childRestricted() *acp.RPCError {
	return invalidParams("method is not permitted on a child session")
}

func (m *SessionManager) forgetTreeLocked(s *managedSession) {
	for _, child := range s.children {
		m.forgetTreeLocked(child)
	}
	delete(m.sessions, s.info.SessionID)
}

func (s *managedSession) setOwnerLocked(owner *sessionConnection) {
	s.owner = owner
	for _, child := range s.children {
		child.setOwnerLocked(owner)
	}
}

func (s *managedSession) announcementLocked(current bool) map[string]any {
	result := map[string]any{"sessionUpdate": "subagent_update", "sessionId": s.info.SessionID, "title": s.info.Title}
	if current {
		caps := map[string]any{}
		if s.batch != nil {
			caps["cancel"] = struct{}{}
		}
		result["capabilities"] = caps
		state := map[string]any{"state": s.state.State, "background": s.state.Background}
		if s.state.StopReason != "" {
			state["stopReason"] = s.state.StopReason
		}
		if s.state.Error != nil {
			state["error"] = s.state.Error
		}
		result["state"] = state
	}
	return result
}

func (s *managedSession) replayChildLocked(parent *managedSession) error {
	if err := parent.sendLocked(s.announcementLocked(false)); err != nil {
		return err
	}
	for _, entry := range s.history {
		if err := entry.replayLocked(s); err != nil {
			return err
		}
	}
	return s.sendLocked(map[string]string{"sessionUpdate": "replay_complete"})
}

func (s *managedSession) syncChildrenLocked(replay bool) error {
	for _, child := range s.children {
		if !replay && child.batch == nil {
			continue
		}
		if err := s.sendLocked(child.announcementLocked(true)); err != nil {
			return err
		}
		if err := child.syncChildrenLocked(replay); err != nil {
			return err
		}
	}
	return nil
}

// drain closes admission to new waits before cancelling the accepted ones.
// This also fences handlers that return with a concurrent child still running.
func (turn *Turn) drain() {
	s := turn.session
	s.mu.Lock()
	turn.active = false
	var waits []<-chan struct{}
	for _, group := range []map[*permissionWait]struct{}{turn.permissions, turn.delegations} {
		for wait := range group {
			wait.cancel()
			waits = append(waits, wait.done)
		}
	}
	s.mu.Unlock()
	for _, done := range waits {
		<-done
	}
}

// Subagent runs a distinct child in the same workspace under the caller's
// foreground lifetime. The callback owns execution and must honor its context.
// Its session is announced before any delegated message or client request.
func (turn *Turn) Subagent(title, instruction string, run func(context.Context, *Turn) error) (string, error) {
	return turn.delegate(title, instruction, false, run)
}

// BackgroundSubagent starts a detached child. Like other listed background
// work, it belongs to a root session and survives foreground cancellation.
func (turn *Turn) BackgroundSubagent(title, instruction string, run func(context.Context, *Turn) error) (string, error) {
	return turn.delegate(title, instruction, true, run)
}

func (turn *Turn) delegate(title, instruction string, background bool, run func(context.Context, *Turn) error) (string, error) {
	s := turn.session
	if run == nil || background && s.parent != nil {
		return "", errors.New("invalid subagent handler or background owner")
	}
	s.mu.Lock()
	if err := turn.checkLocked(); err != nil {
		s.mu.Unlock()
		return "", err
	}
	c := s.owner
	parent := turn.batch.ctx
	if background {
		parent = c.ctx
	}
	ctx, cancel := context.WithCancel(parent)
	batch := &promptBatch{ctx: ctx, cancel: cancel}
	child := &managedSession{parent: s, mu: s.mu, owner: c, info: SessionInfo{Title: title, Cwd: s.info.Cwd}, batch: batch, state: foregroundState{SessionUpdate: "state_update", State: "running", Background: []json.RawMessage{}}}
	m := c.manager
	m.mu.Lock()
	id := newMessageID()
	for m.sessions[id] != nil {
		id = newMessageID()
	}
	child.info.SessionID = id
	announcement := child.announcementLocked(true)
	if err := checkUpdateSize(announcement, 0); err != nil {
		m.mu.Unlock()
		cancel()
		s.mu.Unlock()
		return "", err
	}
	m.sessions[id] = child
	m.mu.Unlock()
	s.children = append(s.children, child)
	entry := historyEntry{child: child}
	s.history = append(s.history, entry)
	c.mu.Lock()
	c.batches[id] = batch
	c.mu.Unlock()
	err := s.sendLocked(announcement)
	if err == nil {
		err = child.sendLocked(child.state)
	}
	if err == nil {
		message := &messageSnapshot{SessionUpdate: "session_message", MessageID: newMessageID(), SenderSessionID: s.info.SessionID, RecipientSessionID: id, text: &strings.Builder{}}
		message.text.WriteString(instruction)
		child.history = append(child.history, historyEntry{message: message})
		err = message.sendLocked(child, false)
	}
	var work *backgroundWork
	if background && err == nil {
		ref, _ := json.Marshal(map[string]string{"type": "subagent", "sessionId": id})
		work = &backgroundWork{reference: ref, cancel: cancel, entry: entry}
		if err = s.listLocked(work); err != nil {
			work = nil
		}
	}
	if err != nil {
		cancel()
		c.mu.Lock()
		delete(c.batches, id)
		c.mu.Unlock()
		child.batch = nil
		child.state = idleState("cancelled", nil)
		s.mu.Unlock()
		return "", err
	}
	wait := &permissionWait{cancel: cancel, done: make(chan struct{})}
	if !background {
		if turn.delegations == nil {
			turn.delegations = map[*permissionWait]struct{}{}
		}
		turn.delegations[wait] = struct{}{}
	}
	s.mu.Unlock()
	do := func() error {
		defer cancel()
		t := &Turn{session: child, batch: batch, toolOwner: newMessageID(), active: true}
		result := invokeChild(ctx, t, run)
		t.drain()
		s.mu.Lock()
		defer s.mu.Unlock()
		c.mu.Lock()
		delete(c.batches, id)
		c.mu.Unlock()
		t.finalizeTerminalsLocked()
		t.finalizeToolsLocked(ctx.Err() != nil)
		child.batch = nil
		switch {
		case ctx.Err() != nil:
			child.state = idleState("cancelled", nil)
			result = ctx.Err()
		case result != nil:
			child.state = idleState("error", json.RawMessage(`{"code":-32603,"message":"Subagent failed"}`))
		default:
			child.state = idleState("end_turn", nil)
		}
		_ = child.sendLocked(child.state)
		if work != nil {
			work.removeLocked(s)
		}
		delete(turn.delegations, wait)
		close(wait.done)
		return result
	}
	if background {
		go do()
		return id, nil
	}
	return id, do()
}

func invokeChild(ctx context.Context, t *Turn, run func(context.Context, *Turn) error) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("subagent handler panicked")
		}
	}()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return run(ctx, t)
}
