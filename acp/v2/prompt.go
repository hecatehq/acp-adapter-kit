package v2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

func (c *sessionConnection) prompt(ctx *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	fields, rpcErr := requestFields(raw, false)
	if rpcErr != nil {
		return nil, rpcErr
	}
	id, valid := requiredString(fields, "sessionId")
	if !valid {
		return nil, invalidParams("sessionId is required")
	}
	var content []json.RawMessage
	if json.Unmarshal(fields["prompt"], &content) != nil || len(content) == 0 {
		return nil, invalidParams("prompt must contain content")
	}
	for _, block := range content {
		if !c.manager.options.validPromptContent(block) {
			return nil, invalidParams("unsupported or malformed prompt content")
		}
	}
	key := ""
	if presentValue(fields["idempotencyKey"]) {
		key, valid = requiredString(fields, "idempotencyKey")
		if !valid || utf8.RuneCountInString(key) < 1 || utf8.RuneCountInString(key) > 255 {
			return nil, invalidParams("idempotencyKey must contain 1 to 255 characters")
		}
	}
	session := c.manager.lookup(id)
	if session == nil {
		return nil, unknownSession(id)
	}
	if session.parent != nil {
		return nil, childRestricted()
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.owner != c || session.closing || c.ctx.Err() != nil {
		return nil, unknownSession(id)
	}
	if key != "" {
		if messageID, found := session.keys[key]; found {
			return promptResponse(messageID), nil
		}
	}
	// Prepare the retained echo before committing a key or admitting work.
	// An indivisible block that cannot fit on the connection is invalid.
	messageID := newMessageID()
	echo := cloneContent(content)
	if c.manager.options.PrivateAttachments {
		for i, block := range echo {
			f := decodeObject(block)
			if kind, _ := requiredString(f, "type"); kind != "text" {
				echo[i] = json.RawMessage(`{"type":"text","text":"[attachment]"}`)
			}
		}
	}
	message, err := userMessage(messageID, echo)
	if err != nil {
		return nil, invalidParams("prompt content exceeds the message limit")
	}
	c.mu.Lock()
	if ctx.Sequence() <= c.cancelledThrough[id] {
		c.mu.Unlock()
		return nil, requestCancelled()
	}
	if ctx.Context().Err() != nil {
		c.mu.Unlock()
		return nil, requestCancelled()
	}

	job := Prompt{SessionID: id, Restored: session.restored, Cwd: session.info.Cwd, MessageID: messageID, Content: cloneContent(content), sequence: ctx.Sequence()}
	// Commit the insertion and its key together before echoing or executing work.
	session.history = append(session.history, historyEntry{message: message})
	if key != "" {
		session.keys[key] = messageID
	}
	session.info.UpdatedAt = time.Now().UTC()
	c.mu.Unlock()
	_ = message.sendLocked(session, false)
	switch {
	case session.batch == nil:
		c.manager.startBatchLocked(session, []Prompt{job})
	case session.batch.ctx.Err() != nil:
		session.next = append(session.next, job)
	default:
		session.batch.queue = append(session.batch.queue, job)
	}
	return promptResponse(messageID), nil
}

func promptResponse(id string) any {
	return struct {
		MessageID string `json:"messageId"`
	}{id}
}

func (o SessionOptions) validPromptContent(raw json.RawMessage) bool {
	fields, rpcErr := requestFields(raw, false)
	if rpcErr != nil {
		return false
	}
	kind, valid := requiredString(fields, "type")
	if !valid {
		return false
	}
	switch kind {
	case "text":
		_, valid = requiredString(fields, "text")
		return valid
	case "resource_link":
		_, nameValid := requiredString(fields, "name")
		_, uriValid := requiredString(fields, "uri")
		return nameValid && uriValid
	case "image", "audio":
		data, ok := requiredString(fields, "data")
		_, mime := requiredString(fields, "mimeType")
		_, err := base64.StdEncoding.Strict().DecodeString(data)
		return ((kind == "image" && o.Image) || (kind == "audio" && o.Audio)) && ok && mime && err == nil
	case "resource":
		r := decodeObject(fields["resource"])
		_, uri := requiredString(r, "uri")
		_, hasText := requiredString(r, "text")
		blob, hasBlob := requiredString(r, "blob")
		_, err := base64.StdEncoding.Strict().DecodeString(blob)
		return o.EmbeddedContext && uri && hasText != hasBlob && err == nil && !(presentValue(r["text"]) && presentValue(r["blob"]))
	default:
		return false
	}
}

// Turn emits output and waiting states for one invocation. Calls after the
// invocation finishes or its foreground work is cancelled are rejected.
type Turn struct {
	delegations    map[*permissionWait]struct{}
	thoughts       map[string]*messageSnapshot
	ownedTools     []*toolSnapshot
	ownedTerminals []*terminalSnapshot
	session        *managedSession
	batch          *promptBatch
	active         bool
	messageID      string
	text           *strings.Builder
	toolOwner      string
	manualWaiting  bool
	permissions    map[*permissionWait]struct{}
}

func (turn *Turn) checkLocked() error {
	if !turn.active || turn.session.batch != turn.batch {
		return errors.New("prompt invocation has finished")
	}
	return turn.batch.ctx.Err()
}

// EndMessage ends the current assistant message without emitting an empty
// one. The next Text call will start a new message with its own stable ID.
// Previously sent chunks keep their original identity and replay snapshot.
func (turn *Turn) EndMessage() error {
	turn.session.mu.Lock()
	defer turn.session.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	turn.messageID = ""
	turn.text = nil
	return nil
}

// Text appends to this invocation's agent message and retains its full snapshot
// for replay. Chunk delivery and retained snapshots use the same message ID.
func (turn *Turn) Text(text string) error {
	session := turn.session
	session.mu.Lock()
	defer session.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	if turn.messageID == "" {
		turn.messageID = newMessageID()
		turn.text = &strings.Builder{}
		session.history = append(session.history, historyEntry{message: &messageSnapshot{SessionUpdate: "agent_message", MessageID: turn.messageID, text: turn.text}})
	}
	turn.text.WriteString(text)
	session.info.UpdatedAt = time.Now().UTC()
	return session.sendTextLocked("agent_message_chunk", turn.messageID, text)
}

// Leave headroom for the envelope and JSON escaping (up to six bytes for a
// single ASCII control character). Never split a valid UTF-8 code point.
const textChunkLimit = 128 * 1024

func (s *managedSession) sendTextLocked(kind, id, text string) error {
	return splitText(text, func(part string) error {
		return s.sendLocked(map[string]any{"sessionUpdate": kind, "messageId": id, "content": map[string]string{"type": "text", "text": part}})
	})
}

func splitText(text string, emit func(string) error) error {
	for {
		n := min(len(text), textChunkLimit)
		for n > 0 && n < len(text) && !utf8.RuneStart(text[n]) {
			n--
		}
		if n == 0 && len(text) > 0 {
			return errors.New("invalid UTF-8 stream")
		}
		if err := emit(text[:n]); err != nil {
			return err
		}
		if n == len(text) {
			return nil
		}
		text = text[n:]
	}
}

// SetState reports running or requires_action. The manager reports idle after
// the handler and any cancellation cleanup have finished.
func (turn *Turn) SetState(state string) error {
	if state != "running" && state != "requires_action" {
		return errors.New("foreground state must be running or requires_action")
	}
	session := turn.session
	session.mu.Lock()
	defer session.mu.Unlock()
	if err := turn.checkLocked(); err != nil {
		return err
	}
	turn.manualWaiting = state == "requires_action"
	return turn.waitingStateLocked()
}

func (m *SessionManager) startBatchLocked(session *managedSession, jobs []Prompt) {
	owner := session.owner
	owner.mu.Lock()
	watermark := owner.cancelledThrough[session.info.SessionID]
	accepted := make([]Prompt, 0, len(jobs))
	for _, job := range jobs {
		if job.sequence > watermark {
			accepted = append(accepted, job)
		}
	}
	if len(accepted) == 0 {
		owner.mu.Unlock()
		session.state = idleState("cancelled", nil)
		_ = session.sendLocked(session.state)
		return
	}
	runCtx, cancel := context.WithCancel(owner.ctx)
	batch := &promptBatch{ctx: runCtx, cancel: cancel, queue: accepted}
	owner.batches[session.info.SessionID] = batch
	owner.mu.Unlock()
	session.batch = batch
	session.state = foregroundState{SessionUpdate: "state_update", State: "running", Background: []json.RawMessage{}}
	_ = session.sendLocked(session.state)
	go m.runBatch(session, batch)
}

func (m *SessionManager) runBatch(session *managedSession, batch *promptBatch) {
	defer batch.cancel()
	for {
		session.mu.Lock()
		if batch.ctx.Err() != nil {
			m.finishBatchLocked(session, batch, "cancelled", nil)
			session.mu.Unlock()
			return
		}
		if len(batch.queue) == 0 {
			m.finishBatchLocked(session, batch, "end_turn", nil)
			session.mu.Unlock()
			return
		}
		job := batch.queue[0]
		job.Settings = cloneSettings(session.settings)
		batch.queue[0] = Prompt{}
		batch.queue = batch.queue[1:]
		turn := &Turn{session: session, batch: batch, active: true, toolOwner: newMessageID()}
		session.mu.Unlock()

		reason, rpcErr := m.invoke(batch.ctx, job, turn)
		turn.drain()
		session.mu.Lock()
		operationCancelled := reason == "cancelled" && rpcErr == nil
		turn.finalizeTerminalsLocked()
		turn.finalizeToolsLocked(batch.ctx.Err() != nil || operationCancelled)
		if batch.ctx.Err() != nil {
			m.finishBatchLocked(session, batch, "cancelled", nil)
			session.mu.Unlock()
			return
		}
		if operationCancelled {
			// A scoped stop ends this invocation, not other accepted inputs.
			session.next = append(batch.queue, session.next...)
			batch.queue = nil
			m.finishBatchLocked(session, batch, "cancelled", nil)
			session.mu.Unlock()
			return
		}
		if rpcErr != nil || reason == "error" {
			if rpcErr == nil {
				rpcErr = &acp.RPCError{Code: -32603, Message: "Prompt handler reported an invalid or failed outcome"}
			}
			failure, err := json.Marshal(rpcErr)
			if err != nil {
				failure = json.RawMessage(`{"code":-32603,"message":"Invalid prompt failure details"}`)
			}
			m.finishBatchLocked(session, batch, "error", failure)
			session.mu.Unlock()
			return
		}
		if reason != "" && reason != "end_turn" {
			m.finishBatchLocked(session, batch, reason, nil)
			session.mu.Unlock()
			return
		}
		if len(batch.queue) > 0 && session.state.State != "running" {
			session.state = foregroundState{SessionUpdate: "state_update", State: "running", Background: []json.RawMessage{}}
			_ = session.sendLocked(session.state)
		}
		session.mu.Unlock()
	}
}

func (m *SessionManager) invoke(ctx context.Context, prompt Prompt, turn *Turn) (reason string, rpcErr *acp.RPCError) {
	defer func() {
		if recover() != nil {
			reason = "error"
			rpcErr = &acp.RPCError{Code: -32603, Message: "Prompt handler panicked"}
		}
	}()
	if ctx.Err() != nil {
		return "", nil
	}
	return m.handler(ctx, prompt, turn)
}

func (m *SessionManager) finishBatchLocked(session *managedSession, batch *promptBatch, reason string, failure json.RawMessage) {
	session.state = idleState(reason, failure)
	session.info.UpdatedAt = time.Now().UTC()
	_ = session.sendLocked(session.state)
	session.batch = nil
	if reason == "end_turn" {
		session.refreshCommandsLocked()
	}
	if session.owner != nil {
		session.owner.mu.Lock()
		if session.owner.batches[session.info.SessionID] == batch {
			delete(session.owner.batches, session.info.SessionID)
		}
		session.owner.mu.Unlock()
	}
	pending := session.next
	session.next = nil
	if reason != "cancelled" {
		pending = append(batch.queue, pending...)
	}
	if session.closing {
		session.finishCloseLocked()
	} else if len(pending) > 0 && session.owner != nil && session.owner.ctx.Err() == nil {
		m.startBatchLocked(session, pending)
	}
}
