package commandbridge_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	"github.com/hecatehq/acp-adapter-kit/acptest"
	"github.com/hecatehq/acp-adapter-kit/commandbridge"
	pro "github.com/hecatehq/acp-adapter-kit/process"
	"github.com/hecatehq/acp-adapter-kit/runtimeacp"
)

func TestV2CommandCatalogAuthAndEvents(t *testing.T) {
	cwd, extra := t.TempDir(), t.TempDir()
	discovered := make(chan struct{}, 1)
	started := make(chan struct{})
	spec := commandbridge.Spec{
		SystemPrompt: true, Commands: []commandbridge.AvailableCommand{{Name: "before", Description: "Before"}},
		DiscoverCommands: func(ctx context.Context, s commandbridge.CommandDiscoverySession, _ commandbridge.CommandStarter) ([]commandbridge.AvailableCommand, error) {
			if s.CWD != cwd {
				t.Error("wrong discovery workspace")
			}
			return []commandbridge.AvailableCommand{{Name: "after", Description: "After", InputHint: "target"}}, nil
		}, CommandStarter: commandbridge.ProcessRunner{},
		AuthMethods:       []acp.AuthMethod{{ID: "sign", Name: "Sign in"}},
		BuildAuthenticate: func(id string) (pro.Spec, error) { return pro.Spec{Command: "login"}, nil },
		BuildLogout:       func() (pro.Spec, error) { return pro.Spec{Command: "logout"}, nil },
		BuildAuthStatus:   func() (pro.Spec, error) { return pro.Spec{Command: "status"}, nil },
		ParseAuthStatus:   func(result pro.Result, err error) string { return "authenticated" },
		BuildPrompt: func(s commandbridge.Session, p runtimeacp.PromptParams) (pro.Spec, error) {
			close(started)
			if s.SystemPrompt != "secret instruction" || s.SystemPromptMode != "append" || len(s.AdditionalDirectories) != 1 || s.AdditionalDirectories[0] != extra {
				t.Errorf("settings lost")
			}
			return pro.Spec{Command: "prompt", Dir: s.CWD}, nil
		}, NewStreamParser: func(commandbridge.Session, runtimeacp.PromptParams) commandbridge.StreamParser {
			return commandbridge.NewJSONLStreamParser(func(map[string]any) (commandbridge.JSONLMapping, error) {
				return commandbridge.JSONLMapping{Events: []commandbridge.StreamEvent{commandbridge.AgentThoughtChunk("step", "thinking"), commandbridge.UsageUpdate(5, 100), commandbridge.AgentMessageChunk("ok")}}, nil
			})
		}, Runner: commandbridge.RunnerFunc(func(ctx context.Context, s pro.Spec) (pro.Result, error) {
			if s.Command == "login" {
				return pro.Result{Stderr: []byte("token")}, errors.New("secret command failure")
			}
			return pro.Result{Stdout: []byte("{}\n")}, nil
		}),
	}
	c := acptest.NewLiveClient(t, commandbridge.NewProtocolServer(acp.AdapterInfo{Name: "agent", Version: "test", Capabilities: acp.Capabilities{AdditionalDirectories: true}}, spec), acptest.WithLiveResponseHandler(func(_ *acptest.LiveClient, r acptest.Response) {
		if strings.Contains(string(r.Params), "available_commands_update") {
			select {
			case discovered <- struct{}{}:
			default:
			}
		}
	}))
	c.Request("init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "client", "version": "dev"}}, time.Second)
	r := c.Request("fail", "auth/login", map[string]string{"methodId": "sign"}, time.Second)
	if err := r[len(r)-1].Error; err == nil || err.Code != -32000 || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "token") {
		t.Fatalf("login error %v", err)
	}
	r = c.Request("status", "auth/status", map[string]any{}, time.Second)
	var status struct{ State string }
	r[len(r)-1].ResultInto(t, &status)
	if status.State != "authenticated" {
		t.Fatal(status)
	}
	setup := map[string]any{"cwd": cwd, "additionalDirectories": []string{extra}, "systemPrompt": map[string]any{"mode": "append", "content": []any{map[string]string{"type": "text", "text": "secret instruction"}}}}
	r = c.Request("new", "session/new", setup, time.Second)
	var result struct {
		ID       string                  `json:"sessionId"`
		Commands []struct{ Name string } `json:"availableCommands"`
	}
	r[len(r)-1].ResultInto(t, &result)
	if len(result.Commands) != 1 || result.Commands[0].Name != "before" {
		t.Fatal(result)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r = c.Request("sync", "session/list", map[string]any{}, time.Second)
		if len(discovered) > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if len(discovered) == 0 {
		t.Fatal("missing discovery")
	}
	c.Request("p", "session/prompt", map[string]any{"sessionId": result.ID, "prompt": []any{map[string]string{"type": "text", "text": "hi"}}}, time.Second)
	// A resume without roots deliberately clears them for the next invocation.
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("prompt did not start")
	}
	waitV2Idle(t, c, result.ID, cwd)
	r = c.Request("sync2", "session/resume", map[string]any{"sessionId": result.ID, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}}, time.Second)
	r[len(r)-1].ResultInto(t, &result)
	if len(result.Commands) != 1 || result.Commands[0].Name != "after" {
		t.Fatal(result)
	}
	var text strings.Builder
	for _, u := range r {
		text.Write(u.Params)
	}
	for _, expected := range []string{"agent_thought", "thinking", "agent_message", `"used":5`} {
		if !strings.Contains(text.String(), expected) {
			t.Fatal(text.String())
		}
	}
	if strings.Contains(text.String(), "secret instruction") {
		t.Fatal("system prompt leaked")
	}
}

func TestV2ProviderFailureIsNotAnAuthChallenge(t *testing.T) {
	t.Run("unclassified", func(t *testing.T) { testV2ProviderFailure(t, false) })
	t.Run("missing session", func(t *testing.T) { testV2ProviderFailure(t, true) })
}

func testV2ProviderFailure(t *testing.T, classified bool) {
	calls := 0
	spec := commandbridge.Spec{BuildPrompt: func(s commandbridge.Session, p runtimeacp.PromptParams) (pro.Spec, error) {
		return pro.Spec{Command: "agent", Dir: s.CWD}, nil
	}, Runner: commandbridge.RunnerFunc(func(context.Context, pro.Spec) (pro.Result, error) {
		calls++
		if classified {
			return pro.Result{Stderr: []byte("private")}, &pro.ExitError{Code: 1}
		}
		return pro.Result{}, errors.New("private")
	}), ClassifyPromptFailure: func(commandbridge.Session, pro.Spec, pro.Result, error) commandbridge.PromptFailureKind {
		return commandbridge.PromptFailureNativeSessionMissing
	}}
	c := acptest.NewLiveClient(t, commandbridge.NewProtocolServer(acp.AdapterInfo{Name: "agent", Version: "test"}, spec))
	c.Request("init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "client", "version": "dev"}}, time.Second)
	cwd := t.TempDir()
	r := c.Request("new", "session/new", map[string]any{"cwd": cwd}, time.Second)
	var session struct {
		ID string `json:"sessionId"`
	}
	r[len(r)-1].ResultInto(t, &session)
	c.Request("run", "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []any{map[string]string{"type": "text", "text": "hi"}}}, time.Second)
	for i := 0; i < 100; i++ {
		r = c.Request("state", "session/resume", map[string]string{"sessionId": session.ID, "cwd": cwd}, time.Second)
		for _, u := range r {
			var p struct{ Update struct{ Error *acp.RPCError } }
			if json.Unmarshal(u.Params, &p) == nil && p.Update.Error != nil {
				if calls != 1 || p.Update.Error.Code != -32603 || strings.Contains(string(u.Params), "private") || strings.Contains(string(u.Params), "native_session_missing") != classified {
					t.Fatal(p.Update.Error)
				}
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("missing failure")
}

func TestV2ToolSeparatesNarrationAndAnswer(t *testing.T) {
	cwd := t.TempDir()
	spec := commandbridge.Spec{
		BuildPrompt: func(s commandbridge.Session, p runtimeacp.PromptParams) (pro.Spec, error) {
			return pro.Spec{Command: "fixture", Dir: s.CWD}, nil
		},
		NewStreamParser: func(commandbridge.Session, runtimeacp.PromptParams) commandbridge.StreamParser {
			return commandbridge.NewJSONLStreamParser(func(map[string]any) (commandbridge.JSONLMapping, error) {
				return commandbridge.JSONLMapping{Events: []commandbridge.StreamEvent{
					commandbridge.AgentMessageChunk("Checking "), commandbridge.AgentMessageChunk("the file."),
					commandbridge.ToolCallStart("read", "Inspect", "read", "in_progress", nil),
					commandbridge.ToolCallFinish("read", "Inspect", "read", "completed", nil),
					commandbridge.AgentMessageChunk("file "), commandbridge.AgentMessageChunk("content"),
				}}, nil
			})
		},
		Runner: commandbridge.RunnerFunc(func(context.Context, pro.Spec) (pro.Result, error) { return pro.Result{Stdout: []byte("{}\n")}, nil }),
	}
	type message struct {
		ID      string `json:"messageId"`
		Kind    string `json:"sessionUpdate"`
		Content json.RawMessage
	}
	chunks := make(chan message, 8)
	c := acptest.NewLiveClient(t, commandbridge.NewProtocolServer(acp.AdapterInfo{Name: "agent", Version: "test"}, spec), acptest.WithLiveResponseHandler(func(_ *acptest.LiveClient, r acptest.Response) {
		var p struct{ Update message }
		if json.Unmarshal(r.Params, &p) == nil && p.Update.Kind == "agent_message_chunk" {
			chunks <- p.Update
		}
	}))
	c.Request("init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "client", "version": "test"}}, time.Second)
	setup := c.Request("new", "session/new", map[string]any{"cwd": cwd}, time.Second)
	var session struct {
		ID string `json:"sessionId"`
	}
	setup[len(setup)-1].ResultInto(t, &session)
	c.Request("prompt", "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []any{map[string]string{"type": "text", "text": "read"}}}, time.Second)
	waitV2Idle(t, c, session.ID, cwd)
	var ids []string
	for len(chunks) > 0 {
		ids = append(ids, (<-chunks).ID)
	}
	if len(ids) != 4 || ids[0] == "" || ids[0] != ids[1] || ids[1] == ids[2] || ids[2] != ids[3] {
		t.Fatalf("expected two distinct messages, got chunk IDs %v", ids)
	}
	replay := c.Request("replay", "session/resume", map[string]any{"sessionId": session.ID, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}}, time.Second)
	var got []message
	for _, r := range replay {
		var p struct{ Update message }
		if json.Unmarshal(r.Params, &p) == nil && p.Update.Kind == "agent_message" {
			got = append(got, p.Update)
		}
	}
	if len(got) != 2 || got[0].ID != ids[0] || got[1].ID != ids[2] || !strings.Contains(string(got[0].Content), "Checking the file.") || !strings.Contains(string(got[1].Content), "file content") {
		t.Fatal("replay lost the message boundary")
	}
}
