package v2

import (
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

type MCPServer struct {
	Type    string                     `json:"type"`
	Name    string                     `json:"name"`
	Command string                     `json:"command,omitempty"`
	Args    []string                   `json:"args,omitempty"`
	Env     []NameValue                `json:"env,omitempty"`
	URL     string                     `json:"url,omitempty"`
	Headers []NameValue                `json:"headers,omitempty"`
	Meta    map[string]json.RawMessage `json:"_meta,omitempty"`
}
type NameValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}
type ConfigValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}
type ConfigGroup struct {
	GroupID string        `json:"groupId"`
	Name    string        `json:"name"`
	Options []ConfigValue `json:"options"`
}

type ConfigOption struct {
	Groups       []ConfigGroup   `json:"-"`
	ConfigID     string          `json:"configId"`
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	Category     string          `json:"category,omitempty"`
	Type         string          `json:"type"`
	CurrentValue json.RawMessage `json:"currentValue"`
	Options      []ConfigValue   `json:"options,omitempty"`
}

// On the wire options is a union of homogeneous flat or grouped arrays.
type configOptionFields ConfigOption

func (o ConfigOption) MarshalJSON() ([]byte, error) {
	if len(o.Groups) == 0 {
		return json.Marshal(configOptionFields(o))
	}
	return json.Marshal(struct {
		configOptionFields
		Options []ConfigGroup `json:"options"`
	}{configOptionFields(o), o.Groups})
}
func (o *ConfigOption) UnmarshalJSON(raw []byte) error {
	var fields struct {
		configOptionFields
		Options []json.RawMessage `json:"options"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	*o = ConfigOption(fields.configOptionFields)
	for _, entry := range fields.Options {
		if _, ok := decodeObject(entry)["groupId"]; ok {
			var group ConfigGroup
			if err := json.Unmarshal(entry, &group); err != nil {
				return err
			}
			o.Groups = append(o.Groups, group)
		} else {
			var value ConfigValue
			if err := json.Unmarshal(entry, &value); err != nil {
				return err
			}
			o.Options = append(o.Options, value)
		}
	}
	if len(o.Groups) > 0 && len(o.Options) > 0 {
		return errors.New("mixed grouped and flat options")
	}
	return nil
}
func (o ConfigOption) choices() []ConfigValue {
	if len(o.Groups) == 0 {
		return o.Options
	}
	var values []ConfigValue
	for _, group := range o.Groups {
		values = append(values, group.Options...)
	}
	return values
}

// SystemPrompt contains validated text instructions separate from user content.
type SystemPrompt struct{ Mode, Text string }

type SessionSettings struct {
	AdditionalDirectories []string
	SystemPrompt          *SystemPrompt
	MCPServers            []MCPServer
	ConfigOptions         []ConfigOption
}

// SessionBindings lets a host retain root session identities outside the
// in-memory replay log. Create must reserve a fresh opaque ID. CanResume
// must check both the ID and workspace against the host's authority. Forget
// must be idempotent and prevent later adoption, even for an unloaded session.
// Operations are serialized by the manager and must not call back into it.
// No instructions, credentials, history or insertion keys are persisted here.
type SessionBindings interface {
	Create(cwd string) (string, error)
	CanResume(id, cwd string) bool
	Forget(id string) error
}

type SessionOptions struct {
	// Bindings is optional. The default manager only resumes sessions it owns.
	Bindings SessionBindings
	// PrivateAttachments omits attachment bodies and ephemeral file paths from
	// acknowledgments and retained history without changing the execution input.
	PrivateAttachments bool
	// CheckReady runs during initialization, before advertising a session.
	CheckReady func() *acp.RPCError
	// OnDelete releases host-owned session metadata after all work has drained.
	OnDelete                                                  func(string)
	AdditionalDirectories, SystemPrompt, SystemPromptOverride bool
	Image, Audio, EmbeddedContext                             bool
	Commands                                                  []Command
	DiscoverCommands                                          CommandDiscoverer
	Auth                                                      *Authentication
	MCPStdio                                                  bool
	MCPHTTP                                                   bool
	ConfigOptions                                             []ConfigOption
}

func cloneSettings(s SessionSettings) SessionSettings {
	raw, _ := json.Marshal(s)
	var out SessionSettings
	_ = json.Unmarshal(raw, &out)
	return out
}
func validateConfig(options []ConfigOption) error {
	seen := map[string]bool{}
	for _, option := range options {
		if seen[option.ConfigID] {
			return errors.New("duplicate configId")
		}
		seen[option.ConfigID] = true
		if option.Type == "select" {
			if (len(option.Options) == 0) == (len(option.Groups) == 0) {
				return errors.New("select option requires choices")
			}
			groups := map[string]bool{}
			for _, group := range option.Groups {
				if groups[group.GroupID] || len(group.Options) == 0 {
					return errors.New("duplicate group or empty choices")
				}
				groups[group.GroupID] = true
			}
			values := map[string]bool{}
			for _, v := range option.choices() {
				if values[v.Value] {
					return errors.New("duplicate select value")
				}
				values[v.Value] = true
			}
			var current string
			if !presentValue(option.CurrentValue) || json.Unmarshal(option.CurrentValue, &current) != nil || !values[current] {
				return errors.New("invalid select default")
			}
		} else if option.Type == "boolean" {
			var value bool
			if !presentValue(option.CurrentValue) || json.Unmarshal(option.CurrentValue, &value) != nil {
				return errors.New("invalid boolean default")
			}
		} else {
			return errors.New("unsupported configuration type")
		}
	}
	return nil
}
func (m *SessionManager) setupSettings(fields map[string]json.RawMessage, base SessionSettings) (SessionSettings, *acp.RPCError) {
	out := cloneSettings(base)
	dirs, dirErr := m.directories(fields)
	if dirErr != nil {
		return out, dirErr
	}
	out.AdditionalDirectories = dirs
	if presentValue(fields["systemPrompt"]) {
		system, err := m.systemPrompt(fields["systemPrompt"])
		if err != nil {
			return out, err
		}
		out.SystemPrompt = system
	}
	out.MCPServers = nil
	var entries []json.RawMessage
	if presentValue(fields["mcpServers"]) {
		if json.Unmarshal(fields["mcpServers"], &entries) != nil {
			return out, invalidParams("mcpServers must be an array")
		}
	}
	names := map[string]bool{}
	for _, raw := range entries {
		f, e := requestFields(raw, false)
		if e != nil {
			return out, invalidParams("malformed MCP server")
		}
		kind, ok := requiredString(f, "type")
		name, nok := requiredString(f, "name")
		if !ok || !nok || names[name] {
			return out, invalidParams("MCP names must be unique and transports explicit")
		}
		names[name] = true
		// Decode exact keys only. A case variant is an unknown extension and
		// cannot override the name or transport that passed validation.
		known := map[string]json.RawMessage{}
		for _, k := range []string{"name", "type", "command", "args", "env", "url", "headers", "_meta"} {
			if v, ok := f[k]; ok {
				known[k] = v
			}
		}
		selected, _ := json.Marshal(known)
		var server MCPServer
		if json.Unmarshal(selected, &server) != nil {
			return out, invalidParams("malformed MCP server")
		}
		switch kind {
		case "stdio":
			if !m.options.MCPStdio || !filepath.IsAbs(server.Command) || strings.ContainsRune(server.Command, 0) {
				return out, invalidParams("unsupported stdio MCP server or nonabsolute executable")
			}
		case "http":
			u, err := url.Parse(server.URL)
			if !m.options.MCPHTTP || err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				return out, invalidParams("unsupported HTTP MCP server or invalid URL")
			}
		default:
			return out, invalidParams("unsupported MCP transport")
		}
		if kind == "stdio" {
			server.URL = ""
			server.Headers = nil
		} else {
			server.Command = ""
			server.Args = nil
			server.Env = nil
		}
		var rawArgs []json.RawMessage
		if presentValue(f["args"]) {
			if json.Unmarshal(f["args"], &rawArgs) != nil {
				return out, invalidParams("MCP args must be an array")
			}
			for _, arg := range rawArgs {
				var value string
				if !presentValue(arg) || json.Unmarshal(arg, &value) != nil {
					return out, invalidParams("MCP args must contain strings")
				}
			}
		}
		for _, arg := range server.Args {
			if strings.ContainsRune(arg, 0) {
				return out, invalidParams("invalid MCP argument")
			}
		}
		for _, key := range []string{"env", "headers"} {
			if !presentValue(f[key]) {
				continue
			}
			var values []json.RawMessage
			if json.Unmarshal(f[key], &values) != nil {
				return out, invalidParams("MCP env and headers must be arrays")
			}
			for index, rawValue := range values {
				entry, e := requestFields(rawValue, false)
				if e != nil {
					return out, invalidParams("malformed MCP name/value")
				}
				name, nameOK := requiredString(entry, "name")
				value, valueOK := requiredString(entry, "value")
				if !nameOK || !valueOK || strings.ContainsRune(name, 0) || strings.ContainsRune(value, 0) || (key == "headers" && (strings.ContainsAny(name, "\r\n") || strings.ContainsAny(value, "\r\n"))) {
					return out, invalidParams("malformed MCP name/value")
				}
				if kind == "stdio" && key == "env" {
					server.Env[index] = NameValue{Name: name, Value: value}
				}
				if kind == "http" && key == "headers" {
					server.Headers[index] = NameValue{Name: name, Value: value}
				}
			}
		}
		out.MCPServers = append(out.MCPServers, server)
	}
	var initial []json.RawMessage
	if presentValue(fields["configOptions"]) {
		_ = json.Unmarshal(fields["configOptions"], &initial)
	}
	for _, raw := range initial {
		var f map[string]json.RawMessage
		_ = json.Unmarshal(raw, &f)
		id, _ := requiredString(f, "configId")
		kind, _ := requiredString(f, "type")
		for i := range out.ConfigOptions {
			option := &out.ConfigOptions[i]
			if option.ConfigID == id && validConfigValue(*option, kind, f["value"]) {
				option.CurrentValue = append(json.RawMessage(nil), f["value"]...)
			}
		}
	}
	return out, nil
}
func validConfigValue(option ConfigOption, kind string, value json.RawMessage) bool {
	if option.Type == "boolean" && kind == "boolean" {
		var v bool
		return presentValue(value) && json.Unmarshal(value, &v) == nil
	}
	if option.Type == "select" && kind == "id" {
		var v string
		if !presentValue(value) || json.Unmarshal(value, &v) != nil {
			return false
		}
		for _, choice := range option.choices() {
			if choice.Value == v {
				return true
			}
		}
	}
	return false
}
func (c *sessionConnection) sessionOptions(_ *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	fields, e := sessionSetupFields(raw)
	if e != nil {
		return nil, e
	}
	if _, e := c.manager.directories(fields); e != nil {
		return nil, e
	}
	commands := c.manager.options.Commands
	options := c.manager.options.ConfigOptions
	if presentValue(fields["sessionId"]) {
		id, ok := requiredString(fields, "sessionId")
		if !ok {
			return nil, invalidParams("sessionId must be a string")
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
		commands = s.commands
		cwd, _ := requiredString(fields, "cwd")
		if filepath.Clean(cwd) != s.info.Cwd {
			return nil, invalidParams("cwd does not match the session")
		}
		options = cloneSettings(s.settings).ConfigOptions
	}
	return setupResult(options, commands), nil
}
func (c *sessionConnection) setConfig(ctx *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	fields, e := requestFields(raw, false)
	if e != nil {
		return nil, e
	}
	id, ok := requiredString(fields, "sessionId")
	if !ok {
		return nil, invalidParams("sessionId is required")
	}
	configID, ok := requiredString(fields, "configId")
	if !ok {
		return nil, invalidParams("configId is required")
	}
	kind, ok := requiredString(fields, "type")
	if !ok {
		return nil, invalidParams("config value type is required")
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
	if s.owner != c || s.closing {
		return nil, unknownSession(id)
	}
	if ctx.Context().Err() != nil {
		return nil, requestCancelled()
	}
	found := -1
	for i, option := range s.settings.ConfigOptions {
		if option.ConfigID == configID && validConfigValue(option, kind, fields["value"]) {
			found = i
			break
		}
	}
	if found < 0 {
		return nil, invalidParams("unknown configuration or invalid value")
	}
	s.settings.ConfigOptions[found].CurrentValue = append(json.RawMessage(nil), fields["value"]...)
	if err := s.sendLocked(map[string]any{"sessionUpdate": "config_option_update", "configOptions": s.settings.ConfigOptions}); err != nil {
		return nil, syncFailure()
	}
	s.refreshCommandsLocked()
	return map[string]any{"configOptions": cloneSettings(s.settings).ConfigOptions}, nil
}
