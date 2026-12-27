package v2_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
	"github.com/hecatehq/acp-adapter-kit/acptest"
)

func TestAuthenticationNegotiationAndStatus(t *testing.T) {
	state := "unauthenticated"
	auth := &v2.Authentication{Methods: []v2.AuthMethod{{MethodID: "agent-login", Name: "Sign in"}}, Login: func(ctx context.Context, id string) error {
		if id != "agent-login" {
			return errors.New("secret handler diagnostic")
		}
		state = "authenticated"
		return nil
	}, Logout: func(ctx context.Context) error { state = "unauthenticated"; return nil }, Status: func(context.Context) string { return state }}
	handler := func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { return "", nil }
	m, err := v2.NewSessionManager(handler, v2.SessionOptions{Auth: auth})
	if err != nil {
		t.Fatal(err)
	}
	c := sessionClient(t, m)
	init := sessionRequest(t, c, "again", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "client", "version": "dev"}})
	var reply v2.InitializeResponse
	init[0].ResultInto(t, &reply)
	if len(reply.AuthMethods) != 1 || !strings.Contains(string(reply.AuthMethods[0]), `"methodId":"agent-login"`) || !strings.Contains(string(reply.Capabilities["auth"]), "status") {
		t.Fatalf("missing auth %+v", reply)
	}
	expectRPC(t, c, "auth/login", map[string]any{"methodId": "unknown"}, -32602)
	check := func(replies []acptest.Response, want string) {
		t.Helper()
		if len(replies) != 2 || replies[0].Method != "auth/status_update" {
			t.Fatalf("missing update %v", replies)
		}
		var status struct{ State string }
		if json.Unmarshal(replies[0].Params, &status) != nil || status.State != want {
			t.Fatal(status)
		}
	}
	sessionRequest(t, c, "s", "auth/status", map[string]any{})
	check(sessionRequest(t, c, "in", "auth/login", map[string]any{"methodId": "agent-login"}), "authenticated")
	check(sessionRequest(t, c, "out", "auth/logout", map[string]any{}), "unauthenticated")
	if len(sessionRequest(t, c, "out2", "auth/logout", map[string]any{})) != 1 {
		t.Fatal("duplicate status")
	}
	unauth, _ := v2.NewSessionManager(handler)
	other := sessionClient(t, unauth)
	for _, method := range []string{"auth/login", "auth/logout", "auth/status"} {
		expectRPC(t, other, method, map[string]any{}, -32601)
	}
	auth.Logout = nil
	if _, err := v2.NewSessionManager(handler, v2.SessionOptions{Auth: auth}); err == nil {
		t.Fatal("auth advertised without logout")
	}
}
