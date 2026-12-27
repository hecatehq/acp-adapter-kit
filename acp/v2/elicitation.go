package v2

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sync"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

// Elicitation is either a non-sensitive form or a secure external URL.
// Never put credentials or personal data in either. For URL interactions
// the host verifies ownership and single-use state out of band in Wait.
// Client acceptance alone does not establish authentication.
type Elicitation struct {
	Message, ToolCallID string
	RequestedSchema     json.RawMessage
	Validate            func(map[string]json.RawMessage) error
	URL                 string
	Wait                func(context.Context) error
}

type ElicitationResult struct {
	Action  string
	Content map[string]json.RawMessage
}
type ElicitFunc func(Elicitation) (ElicitationResult, error)

type interaction struct {
	caps    Capabilities
	request func(context.Context, string, any) (json.RawMessage, *acp.RPCError, error)
	notify  func(string, any) error
}

func (i interaction) ask(ctx context.Context, scope map[string]any, q Elicitation) (ElicitationResult, error) {
	cancel := ElicitationResult{Action: "cancel"}
	mode := "form"
	if q.URL != "" {
		mode = "url"
	}
	if decodeObject(decodeObject(i.caps["elicitation"])[mode]) == nil {
		return cancel, errors.New("elicitation mode not advertised")
	}
	scope["message"] = q.Message
	scope["mode"] = mode
	var form formSchema
	if mode == "url" {
		u, err := url.Parse(q.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || q.Wait == nil || len(q.RequestedSchema) > 0 {
			return cancel, errors.New("expected a safe HTTPS URL and completion verifier")
		}
		scope["url"] = q.URL
		scope["elicitationId"] = newMessageID()
	} else {
		if q.Wait != nil || json.Unmarshal(q.RequestedSchema, &form) != nil || !form.valid() {
			return cancel, errors.New("invalid form schema")
		}
		scope["requestedSchema"] = q.RequestedSchema
	}
	raw, rpcErr, err := i.request(ctx, "elicitation/create", scope)
	if ctx.Err() != nil {
		return cancel, ctx.Err()
	}
	if err != nil || rpcErr != nil {
		return cancel, errors.New("elicitation failed")
	}
	f := decodeObject(raw)
	action, _ := requiredString(f, "action")
	switch action {
	case "decline":
		return ElicitationResult{Action: action}, nil
	case "accept":
		result := ElicitationResult{Action: action}
		if mode == "form" {
			content := decodeObject(f["content"])
			if content == nil && presentValue(f["content"]) {
				return cancel, errors.New("invalid form content")
			}
			if !form.accepts(content) || (q.Validate != nil && q.Validate(content) != nil) {
				return cancel, errors.New("form validation failed")
			}
			result.Content = content
		} else {
			if err := q.Wait(ctx); err != nil {
				return cancel, err
			}
			if ctx.Err() != nil {
				return cancel, ctx.Err()
			}
			if err := i.notify("elicitation/complete", map[string]any{"elicitationId": scope["elicitationId"]}); err != nil {
				return cancel, err
			}
		}
		return result, nil
	default:
		return cancel, nil
	}
}

// Elicit blocks foreground progress with the same aggregate waiting state
// and close/cancellation fence as a permission request. Answers never replay.
func (turn *Turn) Elicit(q Elicitation) (ElicitationResult, error) {
	cancelResult := ElicitationResult{Action: "cancel"}
	s := turn.session
	s.mu.Lock()
	if err := turn.checkLocked(); err != nil {
		s.mu.Unlock()
		return cancelResult, err
	}
	params := map[string]any{"sessionId": s.info.SessionID}
	if q.ToolCallID != "" {
		tool := s.tools[q.ToolCallID]
		if tool == nil || tool.owner != turn.toolOwner {
			s.mu.Unlock()
			return cancelResult, errors.New("unknown elicitation tool")
		}
		params["toolCallId"] = q.ToolCallID
	}
	i := interaction{caps: s.owner.capabilities, request: s.owner.request, notify: s.owner.notifyMethod}
	ctx, cancel := context.WithCancel(turn.batch.ctx)
	wait := &permissionWait{cancel: cancel, done: make(chan struct{})}
	if turn.permissions == nil {
		turn.permissions = map[*permissionWait]struct{}{}
	}
	turn.permissions[wait] = struct{}{}
	_ = turn.waitingStateLocked()
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(turn.permissions, wait)
		close(wait.done)
		if turn.checkLocked() == nil {
			_ = turn.waitingStateLocked()
		}
	}()
	result, err := i.ask(ctx, params, q)
	if ctx.Err() != nil {
		return cancelResult, ctx.Err()
	}
	return result, err
}

// A request-scoped question cannot outlive the inbound request. Take the
// admission lock before adding to pending so finish can safely cancel/drain.
type requestScope struct {
	mu          sync.Mutex
	ctx         context.Context
	cancel      context.CancelFunc
	id          json.RawMessage
	pending     sync.WaitGroup
	interaction interaction
}

func newRequestScope(ctx *acp.MethodContext, caps Capabilities) *requestScope {
	lifetime, cancel := context.WithCancel(ctx.Context())
	return &requestScope{ctx: lifetime, cancel: cancel, id: ctx.RequestID(), interaction: interaction{caps: caps, request: ctx.RequestContext, notify: ctx.Notify}}
}
func (s *requestScope) ask(q Elicitation) (ElicitationResult, error) {
	s.mu.Lock()
	if s.ctx.Err() != nil || q.ToolCallID != "" {
		s.mu.Unlock()
		return ElicitationResult{Action: "cancel"}, errors.New("invalid request scope")
	}
	s.pending.Add(1)
	s.mu.Unlock()
	defer s.pending.Done()
	return s.interaction.ask(s.ctx, map[string]any{"requestId": s.id}, q)
}
func (s *requestScope) finish() {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.pending.Wait()
}
