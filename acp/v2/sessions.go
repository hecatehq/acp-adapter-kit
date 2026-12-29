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
	"unicode/utf8"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

// Prompt is an inserted submission. Content belongs to this invocation.
type Prompt struct {
	// Restored means the host adopted a binding from a previous manager.
	Restored  bool
	SessionID string
	Cwd       string
	MessageID string
	Content   []json.RawMessage
	Settings  SessionSettings
	sequence  uint64
}

// PromptHandler runs foreground work after insertion. It must honor ctx and
// finish owned work before returning. An empty stop reason means end_turn.
// Return "cancelled", nil only when the user stopped this invocation in the
// underlying runtime. Internal failure and timeout require a non-nil RPC error.
// The manager handles session cancellation and preserves other accepted inputs
// after an invocation-scoped user stop.
type PromptHandler func(context.Context, Prompt, *Turn) (string, *acp.RPCError)

type SessionInfo struct {
	Title                 string    `json:"title,omitempty"`
	AdditionalDirectories []string  `json:"additionalDirectories,omitempty"`
	SessionID             string    `json:"sessionId"`
	Cwd                   string    `json:"cwd"`
	UpdatedAt             time.Time `json:"updatedAt"`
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
	if err := options.validate(); err != nil {
		return nil, err
	}
	options.Commands = append([]Command(nil), options.Commands...)
	if err := validateConfig(options.ConfigOptions); err != nil {
		return nil, err
	}
	options.ConfigOptions = cloneSettings(SessionSettings{ConfigOptions: options.ConfigOptions}).ConfigOptions
	return &SessionManager{sessions: map[string]*managedSession{}, handler: handler, options: options}, nil
}

// NewImplementation creates connection-local handlers for NewProtocolRouter.
// Each connection receives only the methods advertised by its configuration.
func (m *SessionManager) NewImplementation(info Implementation) *acp.Server {
	connection := &sessionConnection{manager: m, active: map[string]*managedSession{}, cancelledThrough: map[string]uint64{}, batches: map[string]*promptBatch{}}
	opts := []acp.Option{
		acp.WithMethod("session/delete", connection.deleteSession),
		acp.WithRequestReceived("session/delete", connection.closeReceived),
		acp.WithMethod("session/set_title", connection.setTitle),
		acp.WithMethod("session/new", connection.newSession),
		acp.WithMethod("session/set_config_option", connection.setConfig),
		acp.WithConcurrentMethod("terminal/cancel", connection.cancelTerminal),
		acp.WithConcurrentMethod("tool_call/cancel", connection.cancelTool),
		acp.WithMethod("session/list", connection.listSessions),
		acp.WithMethod("session/resume", connection.resumeSession),
		acp.WithMethod("session/close", connection.closeSession),
		acp.WithRequestReceived("session/close", connection.closeReceived),
		acp.WithMethod("session/prompt", connection.prompt),
		acp.WithSequencedNotification("session/cancel", connection.cancelSession),
		acp.WithConnectionCleanup(connection.shutdown),
	}
	if m.options.hasOptions() {
		opts = append(opts, acp.WithMethod("session/options", connection.sessionOptions))
	}
	opts = append(opts, connection.authHandlers()...)
	return NewImplementation(info, connection.initialize, opts...)
}

type sessionConnection struct {
	notifyMethod     func(string, any) error
	capabilities     Capabilities
	authState        string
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
	restored    bool
	parent      *managedSession
	children    []*managedSession
	usage       map[string]any
	plans       map[string]*timelineItem
	compactions map[string]*timelineItem
	background  []*backgroundWork
	deleting    bool
	deleted     chan struct{}
	commands    []Command
	discovery   *discoveryRun
	mu          *sync.Mutex // one ordering lock for the complete session tree
	info        SessionInfo
	owner       *sessionConnection
	closing     bool
	closeDone   chan struct{}
	history     []historyEntry
	tools       map[string]*toolSnapshot
	terminals   map[string]*terminalSnapshot
	settings    SessionSettings
	keys        map[string]string
	state       foregroundState
	batch       *promptBatch
	next        []Prompt
}

type messageSnapshot struct {
	text               *strings.Builder
	chunked            bool
	SenderSessionID    string            `json:"senderSessionId,omitempty"`
	RecipientSessionID string            `json:"recipientSessionId,omitempty"`
	SessionUpdate      string            `json:"sessionUpdate"`
	MessageID          string            `json:"messageId"`
	Content            []json.RawMessage `json:"content"`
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
		c.notifyMethod = ctx.Notify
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
	session.setOwnerLocked(c)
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
	if state, ok := update.(foregroundState); ok {
		state.Background = make([]json.RawMessage, 0, len(session.background))
		for _, work := range session.background {
			state.Background = append(state.Background, work.reference)
		}
		update = state
	}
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
	} else if _, ok := update.(foregroundState); ok && session.parent != nil {
		err = session.parent.sendLocked(session.announcementLocked(true))
	}
	return err
}

func (session *managedSession) closeLocked() <-chan struct{} {
	if !session.closing {
		session.closing = true
		session.stopDiscoveryLocked()
		session.next = nil
		for _, work := range session.background {
			work.cancel()
		}
		if session.batch != nil {
			session.batch.cancel()
		} else {
			session.finishCloseLocked()
		}
	}
	return session.closeDone
}

func (session *managedSession) finishCloseLocked() {
	if len(session.background) > 0 || session.batch != nil {
		return
	}
	owner := session.owner
	if owner == nil {
		return
	}
	owner.mu.Lock()
	delete(owner.active, session.info.SessionID)
	delete(owner.batches, session.info.SessionID)
	owner.mu.Unlock()
	session.setOwnerLocked(nil)
	session.settings.MCPServers = nil
	session.settings.AdditionalDirectories = nil
	close(session.closeDone)
}

func (m *SessionManager) rootSession(cwd string, settings SessionSettings) *managedSession {
	return &managedSession{
		mu: new(sync.Mutex), settings: settings, commands: m.options.Commands,
		info: SessionInfo{Cwd: filepath.Clean(cwd), UpdatedAt: time.Now().UTC(), AdditionalDirectories: settings.AdditionalDirectories},
		keys: map[string]string{}, state: idleState("", nil),
	}
}

func validBindingID(id string) bool {
	return id != "" && len(id) <= 1024 && utf8.ValidString(id) && strings.TrimSpace(id) == id && !strings.ContainsRune(id, 0)
}

func bindingFailure() *acp.RPCError {
	return &acp.RPCError{Code: -32603, Message: "Session binding unavailable"}
}

// The candidate is private and locked. Validate settings before publishing
// it, then check host authority under the same lock used for deletion.
func (c *sessionConnection) restoreLocked(session *managedSession) *acp.RPCError {
	m := c.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	id := session.info.SessionID
	if m.sessions[id] != nil {
		return invalidParams("session is active on another connection")
	}
	if !m.options.Bindings.CanResume(id, session.info.Cwd) {
		return unknownSession(id)
	}
	if !c.attachLocked(session) {
		return requestCancelled()
	}
	m.sessions[id] = session
	return nil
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
	session := c.manager.rootSession(cwd, settings)
	session.mu.Lock()
	defer session.mu.Unlock()
	c.manager.mu.Lock()
	defer c.manager.mu.Unlock()
	bindings := c.manager.options.Bindings
	if bindings != nil {
		id, err := bindings.Create(session.info.Cwd)
		if err != nil || !validBindingID(id) || c.manager.sessions[id] != nil {
			return nil, bindingFailure()
		}
		session.info.SessionID = id
	} else {
		for {
			session.info.SessionID = newMessageID()
			if c.manager.sessions[session.info.SessionID] == nil {
				break
			}
		}
	}
	if !c.attachLocked(session) {
		if bindings != nil {
			_ = bindings.Forget(session.info.SessionID)
		}
		return nil, requestCancelled()
	}
	c.manager.sessions[session.info.SessionID] = session
	result := setupResult(session.settings.ConfigOptions, session.commands)
	result["sessionId"] = session.info.SessionID
	session.discoverAfterResponse(ctx)
	return result, nil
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
		if session.parent != nil {
			continue
		}
		sessions = append(sessions, session)
	}
	c.manager.mu.Unlock()
	infos := make([]SessionInfo, 0, len(sessions))
	for _, session := range sessions {
		session.mu.Lock()
		info := session.info
		deleting := session.deleting
		session.mu.Unlock()
		if !deleting && (cwd == "" || cwd == info.Cwd) {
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
	if ctx.Context().Err() != nil || !c.bind(ctx) {
		return nil, requestCancelled()
	}
	cwd, _ := requiredString(fields, "cwd")
	session := c.manager.lookup(id)
	restoring := session == nil
	if restoring {
		if c.manager.options.Bindings == nil || !validBindingID(id) {
			return nil, unknownSession(id)
		}
		session = c.manager.rootSession(cwd, SessionSettings{ConfigOptions: c.manager.options.ConfigOptions})
		session.info.SessionID = id
		session.restored = true
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.parent != nil {
		return nil, childRestricted()
	}
	if session.deleting {
		return nil, unknownSession(id)
	}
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
	if restoring {
		if err := c.restoreLocked(session); err != nil {
			return nil, err
		}
	} else if session.owner == nil && !c.attachLocked(session) {
		return nil, requestCancelled()
	}
	session.settings = settings
	session.info.AdditionalDirectories = settings.AdditionalDirectories
	session.stopDiscoveryLocked()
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
	// Synchronize current metadata after history even for untitled sessions.
	info := map[string]any{"sessionUpdate": "session_info_update", "updatedAt": session.info.UpdatedAt}
	if session.info.Title != "" {
		info["title"] = session.info.Title
	}
	if err := session.sendLocked(info); err != nil {
		return nil, syncFailure()
	}
	if session.usage != nil {
		if err := session.sendLocked(session.usage); err != nil {
			return nil, syncFailure()
		}
	}
	if err := session.syncChildrenLocked(replay); err != nil {
		return nil, syncFailure()
	}
	if !replay {
		for _, work := range session.background {
			if work.entry.child != nil {
				continue
			}
			if err := work.entry.replayLocked(session); err != nil {
				return nil, syncFailure()
			}
		}
	}
	if err := session.sendLocked(session.state); err != nil {
		return nil, syncFailure()
	}
	session.discoverAfterResponse(ctx)
	return setupResult(session.settings.ConfigOptions, session.commands), nil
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
	if session.parent != nil {
		return nil, childRestricted()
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
	if s := c.manager.lookup(id); rpcErr == nil && s != nil && s.parent == nil {
		c.cancelThrough(sequence, id, false)
	}
}

func (c *sessionConnection) cancelThrough(sequence uint64, id string, requireActive bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if requireActive && c.active[id] == nil {
		if child := c.batches[id]; child != nil {
			child.cancel()
		}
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
