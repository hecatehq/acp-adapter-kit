package commandbridge

import (
	"context"
	"encoding/json"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
)

func commandsV2(commands []AvailableCommand) []v2.Command {
	out := make([]v2.Command, 0, len(commands))
	for _, cmd := range commands {
		out = append(out, v2.Command(cmd))
	}
	return out
}

func (b *Bridge) sessionOptionsV2(info acp.AdapterInfo, config []v2.ConfigOption) v2.SessionOptions {
	capabilities := info.Capabilities
	opts := v2.SessionOptions{
		Bindings: b.spec.V2Bindings,
		MCPStdio: true, MCPHTTP: capabilities.MCPHTTP, ConfigOptions: config,
		PrivateAttachments: true, Image: capabilities.Images, Audio: capabilities.Audio, EmbeddedContext: capabilities.EmbeddedContext,
		AdditionalDirectories: capabilities.AdditionalDirectories,
		SystemPrompt:          b.spec.SystemPrompt, SystemPromptOverride: b.spec.SystemPromptOverride,
		Auth: b.authV2(), Commands: commandsV2(b.spec.Commands),
		OnDelete: func(id string) {
			b.mu.Lock()
			delete(b.sessions, id)
			b.mu.Unlock()
		},
	}
	if b.spec.DiscoverCommands != nil && b.spec.CommandStarter != nil {
		opts.DiscoverCommands = func(ctx context.Context, q v2.CommandQuery) ([]v2.Command, error) {
			ctx, cancel := context.WithTimeout(ctx, b.commandDiscoveryTimeout())
			defer cancel()
			session := CommandDiscoverySession{ID: q.SessionID, CWD: q.Cwd, AdditionalDirectories: q.AdditionalDirectories, Config: map[string]string{}}
			for _, option := range q.ConfigOptions {
				var value string
				if json.Unmarshal(option.CurrentValue, &value) == nil {
					session.Config[option.ConfigID] = value
				}
			}
			commands, err := b.spec.DiscoverCommands(ctx, session, b.spec.CommandStarter)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return commandsV2(commands), err
		}
	}
	return opts
}

func (b *Bridge) authV2() *v2.Authentication {
	a := &v2.Authentication{}
	if b.spec.BuildAuthenticate != nil && b.spec.BuildLogout != nil {
		for _, method := range b.spec.AuthMethods {
			if method.Type == "" || method.Type == "agent" {
				a.Methods = append(a.Methods, v2.AuthMethod{MethodID: method.ID, Name: method.Name, Description: method.Description})
			}
		}
		a.Login = func(ctx context.Context, id string) error {
			command, err := b.spec.BuildAuthenticate(id)
			if err != nil {
				return err
			}
			_, err = b.spec.Runner.Run(ctx, command)
			return err
		}
		a.Logout = func(ctx context.Context) error {
			command, err := b.spec.BuildLogout()
			if err != nil {
				return err
			}
			_, err = b.spec.Runner.Run(ctx, command)
			return err
		}
	}
	if b.spec.BuildAuthStatus != nil && b.spec.ParseAuthStatus != nil {
		a.Status = func(ctx context.Context) string {
			command, err := b.spec.BuildAuthStatus()
			if err != nil {
				return "unknown"
			}
			return b.spec.ParseAuthStatus(b.spec.Runner.Run(ctx, command))
		}
	}
	return a
}
