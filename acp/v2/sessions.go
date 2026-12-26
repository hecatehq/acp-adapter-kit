package v2

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

// Prompt is an inserted submission. Content belongs to this invocation.
type Prompt struct {
	SessionID string
	Cwd       string
	MessageID string
	Content   []json.RawMessage
	Settings  SessionSettings
	sequence  uint64
}

// PromptHandler runs foreground work after insertion. It must honor ctx and
// finish owned work before returning. An empty stop reason means end_turn.
// The manager owns cancelled and error outcomes.
type PromptHandler func(context.Context, Prompt, *Turn) (string, *acp.RPCError)

type SessionInfo struct {
	SessionID string    `json:"sessionId"`
	Cwd       string    `json:"cwd"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// SessionManager retains sessions, message snapshots, and insertion keys in
// memory for its lifetime. Share it across connection factories to support
// reconnect/resume. A session is active on at most one connection.
type SessionManager struct {
	mu       sync.Mutex
	sessions map[string]*managedSession
	handler  PromptHandler
	options  SessionOptions
}

func NewSessionManager(handler PromptHandler, settings ...SessionOptions) (*SessionManager, error) {
	if handler == nil {
		return nil, errors.New("prompt handler is required")
	}
	options := SessionOptions{}
	if len(settings) > 1 {
		return nil, errors.New("only one session options value is accepted")
	}
	if len(settings) == 1 {
		options = settings[0]
	}
	if err := validateConfig(options.ConfigOptions); err != nil {
		return nil, err
	}
	options.ConfigOptions = cloneSettings(SessionSettings{ConfigOptions: options.ConfigOptions}).ConfigOptions
	return &SessionManager{sessions: map[string]*managedSession{}, handler: handler, options: options}, nil
}

// NewImplementation creates connection-local handlers for NewProtocolRouter.
// It advertises the baseline session capability and baseline prompt content.
func (m *SessionManager) NewImplementation(info Implementation) *acp.Server {
	connection := &sessionConnection{manager: m, active: map[string]*managedSession{}, cancelledThrough: map[string]uint64{}, batches: map[string]*promptBatch{}}
	return NewImplementation(info, func(InitializeRequest) (InitializeOptions, *acp.RPCError) {
		caps := map[string]any{}
		mcp := map[string]any{}
		if m.options.MCPStdio {
			mcp["stdio"] = map[string]any{}
		}
		if m.options.MCPHTTP {
			mcp["http"] = map[string]any{}
		}
		if len(mcp) > 0 {
			caps["mcp"] = mcp
		}
		if len(m.options.ConfigOptions) > 0 {
			caps["options"] = map[string]any{}
		}
		raw, _ := json.Marshal(caps)
		return InitializeOptions{Capabilities: Capabilities{"session": raw}}, nil
	},
		acp.WithMethod("session/new", connection.newSession),
		acp.WithMethod("session/options", connection.sessionOptions),
		acp.WithMethod("session/set_config_option", connection.setConfig),
		acp.WithConcurrentMethod("terminal/cancel", connection.cancelTerminal),
		acp.WithMethod("session/list", connection.listSessions),
		acp.WithMethod("session/resume", connection.resumeSession),
		acp.WithMethod("session/close", connection.closeSession),
		acp.WithRequestReceived("session/close", connection.closeReceived),
		acp.WithMethod("session/prompt", connection.prompt),
		acp.WithSequencedNotification("session/cancel", connection.cancelSession),
		acp.WithConnectionCleanup(connection.shutdown),
	)
}

type sessionConnection struct {
	cancelledThrough map[string]uint64
	batches          map[string]*promptBatch
	manager          *SessionManager
	mu               sync.Mutex
	active           map[string]*managedSession
	ended            bool
	ctx              context.Context
	cancel           context.CancelFunc
	notify           func(any) error
	request          func(context.Context, string, any) (json.RawMessage, *acp.RPCError, error)
}

type managedSession struct {
	mu        sync.Mutex
	info      SessionInfo
	owner     *sessionConnection
	closing   bool
	closeDone chan struct{}
	history   []historyEntry
	tools     map[string]*toolSnapshot
	terminals map[string]*terminalSnapshot
	settings  SessionSettings
	keys      map[string]string
	state     foregroundState
	batch     *promptBatch
	next      []Prompt
}

type messageSnapshot struct {
	text          *strings.Builder
	SessionUpdate string            `json:"sessionUpdate"`
	MessageID     string            `json:"messageId"`
	Content       []json.RawMessage `json:"content"`
}

type foregroundState struct {
	SessionUpdate string            `json:"sessionUpdate"`
	State         string            `json:"state"`
	StopReason    string            `json:"stopReason,omitempty"`
	Error         json.RawMessage   `json:"error,omitempty"`
	Background    []json.RawMessage `json:"background"`
}

type promptBatch struct {
	ctx    context.Context
	cancel context.CancelFunc
	queue  []Prompt
}

func idleState(reason string, failure json.RawMessage) foregroundState {
	return foregroundState{SessionUpdate: "state_update", State: "idle", StopReason: reason, Error: failure, Background: []json.RawMessage{}}
}

func (m *SessionManager) lookup(id string) *managedSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[id]
}

func (c *sessionConnection) bind(ctx *acp.MethodContext) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended || ctx.ConnectionContext().Err() != nil {
		return false
	}
	if c.ctx == nil {
		c.ctx, c.cancel = context.WithCancel(ctx.ConnectionContext())
		c.notify = func(params any) error { return ctx.Notify("session/update", params) }
		c.request = ctx.RequestContext
	}
	return c.ctx.Err() == nil
}

func (c *sessionConnection) attachLocked(session *managedSession) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended || c.ctx.Err() != nil {
		return false
	}
	c.active[session.info.SessionID] = session
	session.owner = c
	session.closing = false
	session.closeDone = make(chan struct{})
	return true
}

func (c *sessionConnection) shutdown() {
	c.mu.Lock()
	c.ended = true
	if c.cancel != nil {
		c.cancel()
	}
	sessions := make([]*managedSession, 0, len(c.active))
	for _, session := range c.active {
		sessions = append(sessions, session)
	}
	c.mu.Unlock()
	for _, session := range sessions {
		session.mu.Lock()
		var done <-chan struct{}
		if session.owner == c {
			done = session.closeLocked()
		}
		session.mu.Unlock()
		if done != nil {
			<-done
		}
	}
}

func (session *managedSession) sendLocked(update any) error {
	owner := session.owner
	if owner == nil || owner.ctx.Err() != nil {
		return context.Canceled
	}
	err := owner.notify(struct {
		SessionID string `json:"sessionId"`
		Update    any    `json:"update"`
	}{session.info.SessionID, update})
	if err != nil {
		owner.cancel()
	}
	return err
}

func (session *managedSession) closeLocked() <-chan struct{} {
	if !session.closing {
		session.closing = true
		session.next = nil
		if session.batch != nil {
			session.batch.cancel()
		} else {
			session.finishCloseLocked()
		}
	}
	return session.closeDone
}

func (session *managedSession) finishCloseLocked() {
	owner := session.owner
	if owner == nil {
		return
	}
	owner.mu.Lock()
	delete(owner.active, session.info.SessionID)
	delete(owner.batches, session.info.SessionID)
	owner.mu.Unlock()
	session.owner = nil
	close(session.closeDone)
}

func (c *sessionConnection) newSession(ctx *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	fields, rpcErr := sessionSetupFields(raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cwd, _ := requiredString(fields, "cwd")
	if ctx.Context().Err() != nil || !c.bind(ctx) {
		return nil, requestCancelled()
	}
	settings, setupErr := c.manager.setupSettings(fields, SessionSettings{ConfigOptions: c.manager.options.ConfigOptions})
	if setupErr != nil {
		return nil, setupErr
	}
	session := &managedSession{
		settings: settings,
		info:     SessionInfo{Cwd: filepath.Clean(cwd), UpdatedAt: time.Now().UTC()},
		keys:     map[string]string{}, state: idleState("", nil),
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	c.manager.mu.Lock()
	defer c.manager.mu.Unlock()
	for {
		session.info.SessionID = newMessageID()
		if c.manager.sessions[session.info.SessionID] == nil {
			break
		}
	}
	if !c.attachLocked(session) {
		return nil, requestCancelled()
	}
	c.manager.sessions[session.info.SessionID] = session
	return map[string]any{"sessionId": session.info.SessionID, "configOptions": nonNilConfig(session.settings.ConfigOptions)}, nil
}

func (c *sessionConnection) listSessions(_ *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	fields, rpcErr := requestFields(raw, true)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cwd := ""
	if presentValue(fields["cwd"]) {
		var valid bool
		cwd, valid = requiredString(fields, "cwd")
		if !valid || !filepath.IsAbs(cwd) {
			return nil, invalidParams("cwd must be an absolute path")
		}
		cwd = filepath.Clean(cwd)
	}
	if presentValue(fields["cursor"]) {
		return nil, invalidParams("unknown session-list cursor")
	}
	c.manager.mu.Lock()
	sessions := make([]*managedSession, 0, len(c.manager.sessions))
	for _, session := range c.manager.sessions {
		sessions = append(sessions, session)
	}
	c.manager.mu.Unlock()
	infos := make([]SessionInfo, 0, len(sessions))
	for _, session := range sessions {
		session.mu.Lock()
		info := session.info
		session.mu.Unlock()
		if cwd == "" || cwd == info.Cwd {
			infos = append(infos, info)
		}
	}
	sort.Slice(infos, func(i, j int) bool {
		if infos[i].UpdatedAt.Equal(infos[j].UpdatedAt) {
			return infos[i].SessionID < infos[j].SessionID
		}
		return infos[i].UpdatedAt.After(infos[j].UpdatedAt)
	})
	return struct {
		Sessions []SessionInfo `json:"sessions"`
	}{infos}, nil
}

func (c *sessionConnection) resumeSession(ctx *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	fields, rpcErr := sessionSetupFields(raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	id, valid := requiredString(fields, "sessionId")
	if !valid {
		return nil, invalidParams("sessionId is required")
	}
	replay := false
	if presentValue(fields["replayFrom"]) {
		cursor, err := requestFields(fields["replayFrom"], false)
		if err != nil {
			return nil, invalidParams("unsupported replay cursor")
		}
		kind, ok := requiredString(cursor, "type")
		if !ok || kind != "start" {
			return nil, invalidParams("unsupported replay cursor")
		}
		replay = true
	}
	session := c.manager.lookup(id)
	if session == nil {
		return nil, unknownSession(id)
	}
	if ctx.Context().Err() != nil || !c.bind(ctx) {
		return nil, requestCancelled()
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	cwd, _ := requiredString(fields, "cwd")
	if filepath.Clean(cwd) != session.info.Cwd {
		return nil, invalidParams("cwd does not match the session")
	}
	if session.owner != nil && session.owner != c {
		return nil, invalidParams("session is active on another connection")
	}
	if session.closing && session.owner != nil {
		return nil, unknownSession(id)
	}
	settings, setupErr := c.manager.setupSettings(fields, session.settings)
	if setupErr != nil {
		return nil, setupErr
	}
	if session.owner == nil && !c.attachLocked(session) {
		return nil, requestCancelled()
	}
	session.settings = settings
	if replay {
		for _, entry := range session.history {
			if err := entry.replayLocked(session); err != nil {
				return nil, syncFailure()
			}
		}
		if err := session.sendLocked(map[string]any{"sessionUpdate": "replay_complete"}); err != nil {
			return nil, syncFailure()
		}
	}
	if err := session.sendLocked(session.state); err != nil {
		return nil, syncFailure()
	}
	return map[string]any{"configOptions": nonNilConfig(session.settings.ConfigOptions)}, nil
}

func (c *sessionConnection) closeSession(ctx *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	id, rpcErr := sessionID(raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	session := c.manager.lookup(id)
	if session == nil {
		return struct{}{}, nil
	}
	session.mu.Lock()
	var done <-chan struct{}
	if session.owner == c {
		done = session.closeLocked()
	}
	session.mu.Unlock()
	if done == nil {
		return struct{}{}, nil
	}
	select {
	case <-done:
		return struct{}{}, nil
	case <-ctx.Context().Done():
		return nil, requestCancelled()
	}
}

func (c *sessionConnection) cancelSession(sequence uint64, raw json.RawMessage) error {
	id, rpcErr := sessionID(raw)
	if rpcErr == nil {
		c.cancelThrough(sequence, id, true)
	}
	return nil
}

func (c *sessionConnection) closeReceived(sequence uint64, raw json.RawMessage) {
	id, rpcErr := sessionID(raw)
	if rpcErr == nil && c.manager.lookup(id) != nil {
		c.cancelThrough(sequence, id, false)
	}
}

func (c *sessionConnection) cancelThrough(sequence uint64, id string, requireActive bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if requireActive && c.active[id] == nil {
		return
	}
	c.cancelledThrough[id] = max(c.cancelledThrough[id], sequence)
	if batch := c.batches[id]; batch != nil {
		batch.cancel()
	}
}

func newMessageID() string { return rand.Text() }

func (message messageSnapshot) replaySnapshot() messageSnapshot {
	if message.text != nil {
		content, _ := json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{"text", message.text.String()})
		message.Content = []json.RawMessage{content}
	}
	return message
}

func nonNilConfig(options []ConfigOption) []ConfigOption {
	if options == nil {
		return []ConfigOption{}
	}
	return options
}
