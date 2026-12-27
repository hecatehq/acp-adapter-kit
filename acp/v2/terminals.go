package v2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

// TerminalOutputLimit bounds each retained terminal and each replacement
// snapshot well below the transport's 1 MiB message limit.
const TerminalOutputLimit = 64 * 1024

type terminalSnapshot struct {
	size    map[string]uint32
	owner   string
	id      string
	command string
	cwd     string
	output  []byte
	exit    map[string]any
	cancel  context.CancelFunc
}

// StartTerminal announces an agent-owned display stream. cancel must be a
// nonblocking context cancellation function for this terminal's process only.
// Terminals are foreground-owned; the handler must drain their work before it
// returns. IDs cannot be reused within the session.
func (turn *Turn) StartTerminal(id, command, cwd string, cancel context.CancelFunc) error {
	if !filepath.IsAbs(cwd) {
		return errors.New("terminal cwd must be absolute")
	}
	s := turn.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	if s.terminals == nil {
		s.terminals = map[string]*terminalSnapshot{}
	}
	if s.terminals[id] != nil {
		return errors.New("terminal ID is already in use")
	}
	terminal := &terminalSnapshot{owner: turn.toolOwner, id: id, command: command, cwd: cwd, cancel: cancel}
	if err := terminal.checkSize(); err != nil {
		return err
	}
	s.terminals[id] = terminal
	turn.ownedTerminals = append(turn.ownedTerminals, terminal)
	s.history = append(s.history, historyEntry{terminal: terminal})
	return s.sendLocked(terminal.snapshot())
}
func (t *terminalSnapshot) checkSize() error {
	return checkUpdateSize(t.snapshot(), base64.StdEncoding.EncodedLen(TerminalOutputLimit))
}

func (t *terminalSnapshot) snapshot() map[string]any {
	caps := map[string]any{}
	if t.cancel != nil && t.exit == nil {
		caps["cancel"] = map[string]any{}
	}
	return map[string]any{"sessionUpdate": "terminal_update", "terminalId": t.id, "command": t.command, "cwd": t.cwd, "size": t.size, "output": map[string]any{"data": base64.StdEncoding.EncodeToString(t.output)}, "exitStatus": t.exit, "capabilities": caps}
}

// TerminalSize reports an observed size in character cells. It does not
// authorize a client to control the process.
func (turn *Turn) TerminalSize(id string, cols, rows uint32) error {
	if cols == 0 || rows == 0 || cols > 65535 || rows > 65535 {
		return errors.New("terminal dimensions must be between 1 and 65535")
	}
	return turn.publish(func(s *managedSession) (map[string]any, error) {
		t := s.terminals[id]
		if t == nil || t.owner != turn.toolOwner || t.exit != nil {
			return nil, errors.New("unknown or exited terminal")
		}
		t.size = map[string]uint32{"cols": cols, "rows": rows}
		return map[string]any{"sessionUpdate": "terminal_update", "terminalId": id, "size": t.size}, nil
	})
}

// TerminalOutput appends bytes. On retention overflow a bounded replacement
// snapshot makes the receiver's retained bytes match the replay snapshot.
func (turn *Turn) TerminalOutput(id string, data []byte) error {
	s := turn.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	terminal := s.terminals[id]
	if terminal == nil || terminal.owner != turn.toolOwner {
		return errors.New("unknown terminal for invocation")
	}
	return terminal.outputLocked(s, data)
}

func (terminal *terminalSnapshot) outputLocked(s *managedSession, data []byte) error {
	id := terminal.id
	if terminal.exit != nil {
		return errors.New("terminal has already exited")
	}
	overflow := len(data) > TerminalOutputLimit-len(terminal.output)
	if len(data) >= TerminalOutputLimit {
		terminal.output = append([]byte(nil), data[len(data)-TerminalOutputLimit:]...)
	} else {
		if overflow {
			drop := len(terminal.output) - (TerminalOutputLimit - len(data))
			terminal.output = append([]byte(nil), terminal.output[drop:]...)
		}
		terminal.output = append(terminal.output, data...)
	}
	if overflow {
		return s.sendLocked(map[string]any{"sessionUpdate": "terminal_update", "terminalId": id, "output": map[string]any{"data": base64.StdEncoding.EncodeToString(terminal.output)}})
	}
	return s.sendLocked(map[string]any{"sessionUpdate": "terminal_output_chunk", "terminalId": id, "data": base64.StdEncoding.EncodeToString(data)})
}

// ExitTerminal reports exit independently from the referring tool's outcome.
// A nil code and signal still report that the process has exited.
func (turn *Turn) ExitTerminal(id string, code *int64, signal *string) error {
	s := turn.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if !turn.active || s.batch != turn.batch {
		return errors.New("prompt invocation has finished")
	}
	terminal := s.terminals[id]
	if terminal == nil || terminal.owner != turn.toolOwner {
		return errors.New("unknown terminal for invocation")
	}
	return terminal.exitLocked(s, code, signal)
}
func (terminal *terminalSnapshot) exitLocked(s *managedSession, code *int64, signal *string) error {
	id := terminal.id
	if terminal.exit != nil {
		return errors.New("terminal has already exited")
	}
	exit := map[string]any{}
	if code != nil {
		exit["exitCode"] = *code
	}
	if signal != nil {
		exit["signal"] = *signal
		candidate := *terminal
		candidate.exit = exit
		if err := checkUpdateSize(candidate.snapshot(), 0); err != nil {
			return err
		}
	}
	terminal.exit = exit
	terminal.cancel = nil
	return s.sendLocked(map[string]any{"sessionUpdate": "terminal_update", "terminalId": id, "exitStatus": terminal.exit, "capabilities": map[string]any{}})
}
func (turn *Turn) finalizeTerminalsLocked() {
	for _, t := range turn.ownedTerminals {
		if t.exit != nil {
			continue
		}
		if t.cancel != nil {
			t.cancel()
			t.cancel = nil
		}
		t.exit = map[string]any{}
		_ = turn.session.sendLocked(map[string]any{"sessionUpdate": "terminal_update", "terminalId": t.id, "exitStatus": t.exit, "capabilities": map[string]any{}})
	}
}
func (c *sessionConnection) cancelTerminal(_ *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	fields, e := requestFields(raw, false)
	if e != nil {
		return nil, e
	}
	id, ok := requiredString(fields, "sessionId")
	if !ok {
		return nil, invalidParams("sessionId is required")
	}
	terminalID, ok := requiredString(fields, "terminalId")
	if !ok {
		return nil, invalidParams("terminalId is required")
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
	terminal := s.terminals[terminalID]
	if terminal == nil || terminal.exit != nil || terminal.cancel == nil {
		return nil, invalidParams("terminal is unknown, exited, or not cancellable")
	}
	terminal.cancel()
	return struct{}{}, nil
}
