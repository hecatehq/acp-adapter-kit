package v2_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
)

type testBindings struct {
	id, cwd string
	fail    bool
}

func (b *testBindings) Create(cwd string) (string, error) {
	if b.fail {
		return "", errors.New("private create details")
	}
	b.cwd = cwd
	return b.id, nil
}
func (b *testBindings) CanResume(id, cwd string) bool { return id == b.id && b.cwd == cwd }
func (b *testBindings) Forget(id string) error {
	if b.fail {
		return errors.New("private forget details")
	}
	if b.id == id {
		b.cwd = ""
	}
	return nil
}

func TestSessionBindingsRestoreIdentityWithoutReplayingSecrets(t *testing.T) {
	cwd := t.TempDir()
	ids := &testBindings{id: "native"}
	prompts := make(chan v2.Prompt, 2)
	makeManager := func() *v2.SessionManager {
		m, err := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
			prompts <- p
			return "", nil
		}, v2.SessionOptions{Bindings: ids, MCPStdio: true, SystemPrompt: true})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	first := sessionClient(t, makeManager())
	sessionRequest(t, first, "new", "session/new", map[string]any{"cwd": cwd, "systemPrompt": map[string]any{"mode": "append", "content": []any{map[string]string{"type": "text", "text": "private"}}}})
	submit(t, first, "first", "native", "previous prompt", "")
	awaitState(t, first, "native", cwd, "idle", "end_turn")
	if p := <-prompts; p.Restored || p.Settings.SystemPrompt == nil {
		t.Fatal("fresh session marked restored or lost instructions")
	}
	sessionRequest(t, first, "close", "session/close", map[string]string{"sessionId": "native"})

	second := makeManager()
	client, other := sessionClient(t, second), sessionClient(t, second)
	params := map[string]any{"sessionId": "native", "cwd": cwd, "replayFrom": map[string]string{"type": "start"}}
	expectRPC(t, client, "session/resume", map[string]string{"sessionId": "native", "cwd": t.TempDir()}, -32002)
	expectRPC(t, client, "session/resume", map[string]string{"sessionId": "unknown", "cwd": cwd}, -32002)
	expectRPC(t, client, "session/resume", map[string]any{"sessionId": "native", "cwd": cwd, "mcpServers": []any{map[string]string{"name": "bad"}}}, -32602)
	list := sessionRequest(t, client, "list", "session/list", map[string]any{})
	if strings.Contains(string(list[len(list)-1].Result), "native") {
		t.Fatal("failed resume published a session")
	}
	events := updates(t, sessionRequest(t, client, "restore", "session/resume", params))
	if len(events) != 3 || events[0].Update.Kind != "replay_complete" || events[1].Update.Kind != "session_info_update" || events[2].Update.State != "idle" {
		t.Fatalf("unexpected recovery history: %+v", events)
	}
	expectRPC(t, other, "session/resume", params, -32602)
	submit(t, client, "next", "native", "continue", "")
	awaitState(t, client, "native", cwd, "idle", "end_turn")
	if p := <-prompts; !p.Restored || p.SessionID != "native" || p.Settings.SystemPrompt != nil {
		t.Fatal("restored ID or instruction isolation failed")
	}
	ids.fail = true
	expectRPC(t, client, "session/delete", params, -32603)
	sessionRequest(t, client, "still-open", "session/resume", params)
	ids.fail = false
	sessionRequest(t, client, "delete", "session/delete", params)
	expectRPC(t, client, "session/resume", params, -32002)
	expectRPC(t, sessionClient(t, makeManager()), "session/resume", params, -32002)
}

func TestBindingErrorsAndDuplicateIDs(t *testing.T) {
	ids := &testBindings{fail: true}
	m, err := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { return "", nil }, v2.SessionOptions{Bindings: ids})
	if err != nil {
		t.Fatal(err)
	}
	c := sessionClient(t, m)
	cwd := t.TempDir()
	args := map[string]string{"cwd": cwd}
	expectRPC(t, c, "session/new", args, -32603)
	ids.fail = false
	expectRPC(t, c, "session/new", args, -32603)
	ids.id = "bad\xff"
	expectRPC(t, c, "session/new", args, -32603)
	ids.id = "bound"
	if newSession(t, c, cwd) != "bound" {
		t.Fatal("wrong native id")
	}
	expectRPC(t, c, "session/new", args, -32603)
	sessionRequest(t, c, "alive", "session/resume", map[string]string{"cwd": cwd, "sessionId": "bound"})
	sessionRequest(t, sessionClient(t, m), "remove", "session/delete", map[string]string{"sessionId": "bound"})
	ids.cwd = cwd
	sessionRequest(t, c, "forget-after-restart", "session/delete", map[string]string{"sessionId": "bound"})
	if ids.cwd != "" {
		t.Fatal("unloaded binding survived deletion")
	}
}
