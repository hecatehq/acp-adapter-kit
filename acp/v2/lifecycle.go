package v2

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

func (o *SessionOptions) validate() error {
	if o.SystemPromptOverride && !o.SystemPrompt {
		return errors.New("override requires system prompt support")
	}
	if !validCommands(o.Commands) {
		return errors.New("invalid or duplicate command name")
	}
	return o.validateAuth()
}

func (o SessionOptions) hasOptions() bool {
	return len(o.ConfigOptions) > 0 || len(o.Commands) > 0 || o.DiscoverCommands != nil
}

func (c *sessionConnection) initialize(req InitializeRequest) (InitializeOptions, *acp.RPCError) {
	o := c.manager.options
	if o.CheckReady != nil {
		if err := o.CheckReady(); err != nil {
			return InitializeOptions{}, err
		}
	}
	c.capabilities = req.Capabilities
	marker := struct{}{}
	session := map[string]any{"delete": marker, "title": marker}
	if o.hasOptions() {
		session["options"] = marker
	}
	if o.AdditionalDirectories {
		session["additionalDirectories"] = marker
	}
	if o.SystemPrompt {
		modes := map[string]any{}
		if o.SystemPromptOverride {
			modes["override"] = marker
		}
		session["systemPrompt"] = map[string]any{"mode": modes}
	}
	for key, features := range map[string]map[string]bool{
		"mcp":    {"stdio": o.MCPStdio, "http": o.MCPHTTP},
		"prompt": {"audio": o.Audio, "image": o.Image, "embeddedContext": o.EmbeddedContext},
	} {
		enabled := map[string]any{}
		for feature, supported := range features {
			if supported {
				enabled[feature] = marker
			}
		}
		if len(enabled) > 0 {
			session[key] = enabled
		}
	}
	raw, _ := json.Marshal(session)
	result := InitializeOptions{Capabilities: Capabilities{"session": raw}}
	if a := o.Auth; a != nil {
		for _, method := range a.Methods {
			raw, _ := json.Marshal(map[string]string{"type": "agent", "methodId": method.MethodID, "name": method.Name, "description": method.Description})
			result.AuthMethods = append(result.AuthMethods, raw)
		}
		if a.Status != nil {
			result.Capabilities["auth"] = json.RawMessage(`{"status":{}}`)
		}
	}
	return result, nil
}

func (m *SessionManager) directories(fields map[string]json.RawMessage) ([]string, *acp.RPCError) {
	var dirs []string
	if !m.options.AdditionalDirectories || !presentValue(fields["additionalDirectories"]) {
		return nil, nil
	}
	if json.Unmarshal(fields["additionalDirectories"], &dirs) != nil {
		return nil, invalidParams("additionalDirectories must contain absolute paths")
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) {
			return nil, invalidParams("additionalDirectories must contain absolute paths")
		}
	}
	return dirs, nil
}

func (m *SessionManager) systemPrompt(raw json.RawMessage) (*SystemPrompt, *acp.RPCError) {
	f := decodeObject(raw)
	mode, _ := requiredString(f, "mode")
	if !m.options.SystemPrompt || (mode != "append" && !(mode == "override" && m.options.SystemPromptOverride)) {
		return nil, invalidParams("unsupported system prompt mode")
	}
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(f["content"], &blocks) != nil || len(blocks) == 0 {
		return nil, invalidParams("system prompt content is required")
	}
	var lines []string
	for _, b := range blocks {
		kind, _ := requiredString(b, "type")
		text, ok := requiredString(b, "text")
		if kind != "text" || !ok || strings.ContainsRune(text, 0) {
			return nil, invalidParams("system prompt requires text blocks")
		}
		lines = append(lines, text)
	}
	text := strings.Join(lines, "\n")
	if len(text) > 64*1024 {
		return nil, invalidParams("system prompt exceeds 64 KiB")
	}
	return &SystemPrompt{Mode: mode, Text: text}, nil
}

func (c *sessionConnection) setTitle(ctx *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	f := decodeObject(raw)
	id, ok := requiredString(f, "sessionId")
	if !ok {
		return nil, invalidParams("sessionId is required")
	}
	title, _ := requiredString(f, "title")
	title = strings.Join(strings.Fields(title), " ")
	if title == "" || strings.ContainsRune(title, 0) || len(title) > 4096 {
		return nil, &acp.RPCError{Code: -32602, Message: "Session title must contain 1 to 4096 bytes of plain text"}
	}
	s := c.manager.lookup(id)
	if s == nil {
		return nil, unknownSession(id)
	}
	if s.parent != nil {
		return nil, childRestricted()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleting {
		return nil, unknownSession(id)
	}
	if ctx.Context().Err() != nil {
		return nil, requestCancelled()
	}
	s.info.Title = title
	s.info.UpdatedAt = time.Now().UTC()
	if s.owner != nil && !s.closing {
		_ = s.sendLocked(map[string]any{"sessionUpdate": "session_info_update", "title": title, "updatedAt": s.info.UpdatedAt})
	}
	return map[string]string{"title": title}, nil
}

func (c *sessionConnection) deleteSession(ctx *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	id, e := sessionID(raw)
	if e != nil {
		return nil, e
	}
	m := c.manager
	if ctx.Context().Err() != nil {
		return nil, requestCancelled()
	}
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil {
		defer m.mu.Unlock()
		if b := m.options.Bindings; b != nil && validBindingID(id) && b.Forget(id) != nil {
			return nil, bindingFailure()
		}
		return struct{}{}, nil
	}
	m.mu.Unlock()
	if s.parent != nil {
		return nil, childRestricted()
	}
	s.mu.Lock()
	if s.deleting {
		done := s.deleted
		s.mu.Unlock()
		<-done
		return struct{}{}, nil
	}
	if ctx.Context().Err() != nil {
		s.mu.Unlock()
		return nil, requestCancelled()
	}
	// Do not acknowledge deletion or detach an active session when the host
	// cannot forget its binding. A failed operation can be safely retried.
	if b := m.options.Bindings; b != nil {
		m.mu.Lock()
		err := b.Forget(id)
		m.mu.Unlock()
		if err != nil {
			s.mu.Unlock()
			return nil, bindingFailure()
		}
	}
	// Commit to draining even if the caller disconnects during cleanup. No
	// concurrent resume may attach between the old owner's close and removal.
	s.deleting = true
	s.deleted = make(chan struct{})
	var done <-chan struct{}
	if s.owner != nil {
		done = s.closeLocked()
	}
	s.mu.Unlock()
	if done != nil {
		<-done
	}
	if m.options.OnDelete != nil {
		m.options.OnDelete(id)
	}
	m.mu.Lock()
	m.forgetTreeLocked(s)
	close(s.deleted)
	m.mu.Unlock()
	return struct{}{}, nil
}
