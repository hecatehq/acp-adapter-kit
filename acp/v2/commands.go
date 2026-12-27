package v2

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

// Command is a slash command. InputHint describes a text argument.
type Command struct{ Name, Description, InputHint string }

func (cmd Command) MarshalJSON() ([]byte, error) {
	fields := map[string]any{"type": "command", "name": cmd.Name, "description": cmd.Description}
	if cmd.InputHint != "" {
		fields["input"] = map[string]string{"type": "text", "hint": cmd.InputHint}
	}
	return json.Marshal(fields)
}

func validCommands(commands []Command) bool {
	seen := map[string]bool{}
	for _, cmd := range commands {
		if cmd.Name == "" || strings.IndexFunc(cmd.Name, unicode.IsSpace) != -1 || seen[cmd.Name] {
			return false
		}
		seen[cmd.Name] = true
	}
	return true
}

func setupResult(config []ConfigOption, commands []Command) map[string]any {
	if commands == nil {
		commands = []Command{}
	}
	return map[string]any{"configOptions": nonNilConfig(cloneSettings(SessionSettings{ConfigOptions: config}).ConfigOptions), "availableCommands": commands}
}

// CommandQuery intentionally excludes MCP secrets, system instructions and
// conversation history. The discoverer must stop and drain on cancellation.
type CommandQuery struct {
	SessionID, Cwd        string
	AdditionalDirectories []string
	ConfigOptions         []ConfigOption
}
type CommandDiscoverer func(context.Context, CommandQuery) ([]Command, error)
type discoveryRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *managedSession) discoverAfterResponse(ctx *acp.MethodContext) {
	owner := s.owner
	if owner.manager.options.DiscoverCommands == nil {
		return
	}
	ctx.AfterResponse(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.owner == owner {
			s.refreshCommandsLocked()
		}
	})
}

func (s *managedSession) stopDiscoveryLocked() {
	if run := s.discovery; run != nil {
		run.cancel()
		// The provider closes done before acquiring the session lock to publish.
		<-run.done
		s.discovery = nil
	}
}

func (s *managedSession) refreshCommandsLocked() {
	if s.owner == nil || s.closing || s.owner.ctx.Err() != nil {
		return
	}
	discover := s.owner.manager.options.DiscoverCommands
	if discover == nil {
		return
	}
	s.stopDiscoveryLocked()
	q := CommandQuery{SessionID: s.info.SessionID, Cwd: s.info.Cwd, AdditionalDirectories: append([]string(nil), s.settings.AdditionalDirectories...), ConfigOptions: cloneSettings(SessionSettings{ConfigOptions: s.settings.ConfigOptions}).ConfigOptions}
	ctx, cancel := context.WithTimeout(s.owner.ctx, time.Minute)
	run := &discoveryRun{cancel: cancel, done: make(chan struct{})}
	s.discovery = run
	go func() {
		defer cancel()
		commands, err := discoverSafely(ctx, discover, q)
		close(run.done)
		s.mu.Lock()
		defer s.mu.Unlock()
		if run != s.discovery {
			return
		}
		s.discovery = nil
		if ctx.Err() != nil || err != nil || !validCommands(commands) || s.owner == nil || s.closing {
			return
		}
		s.commands = append([]Command{}, commands...)
		_ = s.sendLocked(map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": s.commands})
	}()
}

func discoverSafely(ctx context.Context, discover CommandDiscoverer, q CommandQuery) (commands []Command, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("command discovery failed")
		}
	}()
	return discover(ctx, q)
}

func (c *sessionConnection) refreshCommands() {
	c.mu.Lock()
	sessions := make([]*managedSession, 0, len(c.active))
	for _, s := range c.active {
		sessions = append(sessions, s)
	}
	c.mu.Unlock()
	for _, s := range sessions {
		s.mu.Lock()
		if s.owner == c {
			s.refreshCommandsLocked()
		}
		s.mu.Unlock()
	}
}
