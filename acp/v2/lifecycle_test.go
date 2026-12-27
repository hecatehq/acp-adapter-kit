package v2_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
	"github.com/hecatehq/acp-adapter-kit/acptest"
)

func expectRPC(t *testing.T, client *acptest.LiveClient, method string, params any, code int) {
	t.Helper()
	r := client.Request("bad", method, params, time.Second)
	if e := r[len(r)-1].Error; e == nil || e.Code != code {
		t.Fatalf("%s error=%v want %d", method, e, code)
	}
}

func TestSessionTitleAndCrossConnectionDeletion(t *testing.T) {
	started, drained := make(chan struct{}), make(chan struct{})
	removed := make(chan string, 1)
	manager, err := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		close(started)
		<-ctx.Done()
		close(drained)
		return "", nil
	}, v2.SessionOptions{OnDelete: func(id string) { removed <- id }})
	if err != nil {
		t.Fatal(err)
	}
	first, other := sessionClient(t, manager), sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, first, cwd)
	args := map[string]any{"sessionId": id, "title": "  New\n title "}
	r := sessionRequest(t, other, "title", "session/set_title", args)
	var stored struct{ Title string }
	r[len(r)-1].ResultInto(t, &stored)
	if stored.Title != "New title" {
		t.Fatal(stored.Title)
	}
	r = sessionRequest(t, first, "list", "session/list", map[string]any{})
	var listed struct{ Sessions []v2.SessionInfo }
	r[len(r)-1].ResultInto(t, &listed)
	if len(listed.Sessions) != 1 || listed.Sessions[0].Title != "New title" || !strings.Contains(string(r[0].Params), "session_info_update") {
		t.Fatalf("missing title %v", r)
	}
	expectRPC(t, other, "session/set_title", map[string]any{"sessionId": id, "title": "  "}, -32602)
	submit(t, first, "run", id, "go", "")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no handler")
	}
	sessionRequest(t, other, "del", "session/delete", args)
	select {
	case <-drained:
	default:
		t.Fatal("deletion did not drain")
	}
	select {
	case got := <-removed:
		if got != id {
			t.Fatal(got)
		}
	default:
		t.Fatal("missing cleanup")
	}
	sessionRequest(t, other, "retry", "session/delete", args)
	args["cwd"] = cwd
	expectRPC(t, first, "session/resume", args, -32002)
	expectRPC(t, other, "session/set_title", args, -32002)
	expectRPC(t, first, "session/options", args, -32601)
	r = sessionRequest(t, other, "empty", "session/list", map[string]any{})
	r[len(r)-1].ResultInto(t, &listed)
	if len(listed.Sessions) != 0 {
		t.Fatal("session retained")
	}
}

func TestGroupedConfigOptions(t *testing.T) {
	handler := func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { return "", nil }
	groups := []v2.ConfigGroup{{GroupID: "fast", Name: "Fast", Options: []v2.ConfigValue{{Value: "one", Name: "One"}}}, {GroupID: "full", Name: "Full", Options: []v2.ConfigValue{{Value: "two", Name: "Two"}}}}
	options := v2.SessionOptions{ConfigOptions: []v2.ConfigOption{{ConfigID: "model", Name: "Model", Type: "select", Groups: groups, CurrentValue: json.RawMessage(`"one"`)}}}
	m, err := v2.NewSessionManager(handler, options)
	if err != nil {
		t.Fatal(err)
	}
	groups[1].GroupID = "fast"
	if _, err := v2.NewSessionManager(handler, options); err == nil {
		t.Fatal("duplicate group accepted")
	}
	c := sessionClient(t, m)
	id := newSession(t, c, t.TempDir())
	r := sessionRequest(t, c, "choice", "session/set_config_option", map[string]string{"sessionId": id, "configId": "model", "type": "id", "value": "two"})
	var reply struct{ ConfigOptions []v2.ConfigOption }
	r[len(r)-1].ResultInto(t, &reply)
	if len(reply.ConfigOptions) != 1 || len(reply.ConfigOptions[0].Groups) != 2 || reply.ConfigOptions[0].Groups[1].GroupID != "full" || string(reply.ConfigOptions[0].CurrentValue) != `"two"` {
		t.Fatal(reply)
	}
}

func TestSessionEnvironmentAndRichContent(t *testing.T) {
	seen := make(chan v2.Prompt, 2)
	manager, err := v2.NewSessionManager(func(_ context.Context, p v2.Prompt, _ *v2.Turn) (string, *acp.RPCError) {
		seen <- p
		return "", nil
	}, v2.SessionOptions{AdditionalDirectories: true, SystemPrompt: true, Image: true, Audio: true, EmbeddedContext: true, Commands: []v2.Command{{Name: "help", Description: "Help", InputHint: "topic"}}})
	if err != nil {
		t.Fatal(err)
	}
	c := sessionClient(t, manager)
	cwd, extra := t.TempDir(), t.TempDir()
	params := map[string]any{"cwd": cwd, "additionalDirectories": []string{"relative"}}
	expectRPC(t, c, "session/new", params, -32602)
	params["additionalDirectories"] = []string{extra}
	prompt := map[string]any{"mode": "override", "content": []any{map[string]any{"type": "text", "text": "private system"}}}
	params["systemPrompt"] = prompt
	expectRPC(t, c, "session/new", params, -32602)
	prompt["mode"] = "append"
	for _, method := range []string{"session/options", "session/new"} {
		r := sessionRequest(t, c, method, method, params)
		var setup struct {
			ID       string `json:"sessionId"`
			Commands []struct {
				Type, Name string
				Input      struct{ Type, Hint string }
			} `json:"availableCommands"`
		}
		r[len(r)-1].ResultInto(t, &setup)
		if len(setup.Commands) != 1 || setup.Commands[0].Type != "command" || setup.Commands[0].Input.Type != "text" {
			t.Fatal(setup)
		}
		if method == "session/new" {
			params["sessionId"] = setup.ID
		}
	}
	id := params["sessionId"].(string)
	for _, block := range []string{`{"type":"audio","data":"!","mimeType":"audio/wav"}`, `{"type":"resource","resource":{"uri":"file:///x","text":"x","blob":"eA=="}}`, `{"type":"image","data":"eA=="}`} {
		expectRPC(t, c, "session/prompt", map[string]any{"sessionId": id, "prompt": []json.RawMessage{json.RawMessage(block)}}, -32602)
	}
	sessionRequest(t, c, "run", "session/prompt", map[string]any{"sessionId": id, "prompt": json.RawMessage(`[{"type":"audio","data":"eA==","mimeType":"audio/wav"},{"type":"image","data":"eA==","mimeType":"image/png"},{"type":"resource","resource":{"uri":"urn:note","text":"hello"}}]`)})
	p := <-seen
	if len(p.Content) != 3 || len(p.Settings.AdditionalDirectories) != 1 || p.Settings.AdditionalDirectories[0] != extra || p.Settings.SystemPrompt.Text != "private system" {
		t.Fatal(p)
	}
	awaitState(t, c, id, cwd, "idle", "end_turn")
	submit(t, c, "again", id, "go", "")
	if p = <-seen; len(p.Settings.AdditionalDirectories) != 0 || p.Settings.SystemPrompt.Text != "private system" {
		t.Fatal(p)
	}
}
