package v2

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

type AuthMethod struct{ MethodID, Name, Description string }

// Authentication uses agent-handled sign-in. Status returns a coarse state,
// never account identifiers, tokens, command output or diagnostic strings.
type Authentication struct {
	LoginWithInteraction func(context.Context, string, ElicitFunc) error
	Methods              []AuthMethod
	Login                func(context.Context, string) error
	Logout               func(context.Context) error
	Status               func(context.Context) string
}

func (o *SessionOptions) validateAuth() error {
	if o.Auth == nil {
		return nil
	}
	a := *o.Auth
	a.Methods = append([]AuthMethod(nil), a.Methods...)
	if len(a.Methods) > 0 && ((a.Login == nil && a.LoginWithInteraction == nil) || a.Logout == nil) {
		return errors.New("authentication requires both login and logout")
	}
	seen := map[string]bool{}
	for _, method := range a.Methods {
		if method.MethodID == "" || method.Name == "" || seen[method.MethodID] {
			return errors.New("missing or duplicate authentication method")
		}
		seen[method.MethodID] = true
	}
	o.Auth = &a
	return nil
}

func (c *sessionConnection) authHandlers() []acp.Option {
	var opts []acp.Option
	if a := c.manager.options.Auth; a != nil {
		if len(a.Methods) > 0 {
			opts = append(opts, acp.WithMethod("auth/login", c.login), acp.WithMethod("auth/logout", c.logout))
		}
		if a.Status != nil {
			opts = append(opts, acp.WithMethod("auth/status", c.status))
		}
	}
	return opts
}

func (c *sessionConnection) currentAuth(ctx context.Context) string {
	state := c.manager.options.Auth.Status(ctx)
	switch state {
	case "authenticated", "unauthenticated", "not_required":
		return state
	}
	return "unknown"
}

// The status callback knows only whether the default credential is active.
// A fixed display label keeps provider identity and diagnostics off the wire.
func authSnapshot(state string) map[string]any {
	snapshot := map[string]any{"state": state}
	if state == "authenticated" {
		snapshot["accounts"] = []map[string]any{{"label": "Default credential", "active": true}}
	}
	return snapshot
}

func (c *sessionConnection) status(ctx *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	if _, e := requestFields(raw, true); e != nil {
		return nil, e
	}
	state := c.currentAuth(ctx.Context())
	if ctx.Context().Err() != nil {
		return nil, requestCancelled()
	}
	c.authState = state
	return authSnapshot(state), nil
}

func (c *sessionConnection) login(ctx *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	id, ok := requiredString(decodeObject(raw), "methodId")
	a := c.manager.options.Auth
	for _, method := range a.Methods {
		if ok && method.MethodID == id {
			if ctx.Context().Err() != nil {
				return nil, requestCancelled()
			}
			if a.LoginWithInteraction != nil {
				scope := newRequestScope(ctx, c.capabilities)
				err := a.LoginWithInteraction(ctx.Context(), id, scope.ask)
				scope.finish()
				return c.authResult(ctx, err, true)
			}
			return c.authResult(ctx, a.Login(ctx.Context(), id), true)
		}
	}
	return nil, invalidParams("unknown agent login method")
}

func (c *sessionConnection) logout(ctx *acp.MethodContext, raw json.RawMessage) (any, *acp.RPCError) {
	if _, e := requestFields(raw, true); e != nil {
		return nil, e
	}
	if ctx.Context().Err() != nil {
		return nil, requestCancelled()
	}
	return c.authResult(ctx, c.manager.options.Auth.Logout(ctx.Context()), false)
}

func (c *sessionConnection) authResult(ctx *acp.MethodContext, err error, login bool) (any, *acp.RPCError) {
	if ctx.Context().Err() != nil {
		return nil, requestCancelled()
	}
	if err != nil {
		if login {
			return nil, &acp.RPCError{Code: -32000, Message: "Authentication required"}
		}
		return nil, &acp.RPCError{Code: -32603, Message: "Sign out failed"}
	}
	if c.manager.options.Auth.Status != nil {
		state := c.currentAuth(ctx.Context())
		if state != c.authState && ctx.Context().Err() == nil {
			c.authState = state
			_ = ctx.Notify("auth/status_update", authSnapshot(state))
		}
	}
	ctx.AfterResponse(c.refreshCommands)
	return struct{}{}, nil
}
