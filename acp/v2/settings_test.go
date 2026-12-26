package v2_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
)

func TestSessionMCPAndConfiguration(t *testing.T) {
	seen := make(chan v2.SessionSettings, 1)
	manager, err := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		seen <- p.Settings
		return "", nil
	}, v2.SessionOptions{MCPHTTP: true, ConfigOptions: []v2.ConfigOption{{ConfigID: "model", Name: "Model", Type: "select", CurrentValue: json.RawMessage(`"a"`), Options: []v2.ConfigValue{{Value: "a", Name: "A"}, {Value: "b", Name: "B"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	c := sessionClient(t, manager)
	cwd := t.TempDir()
	replies := sessionRequest(t, c, "new", "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{map[string]any{"type": "http", "name": "tools", "url": "https://example.test/mcp"}}, "configOptions": []any{map[string]any{"configId": "model", "type": "id", "value": "b"}}})
	var response struct {
		ID      string            `json:"sessionId"`
		Options []v2.ConfigOption `json:"configOptions"`
	}
	replies[len(replies)-1].ResultInto(t, &response)
	if len(response.Options) != 1 || string(response.Options[0].CurrentValue) != `"b"` {
		t.Fatal("initial values not applied")
	}
	sessionRequest(t, c, "set", "session/set_config_option", map[string]any{"sessionId": response.ID, "configId": "model", "type": "id", "value": "a"})
	submit(t, c, "prompt", response.ID, "hello", "")
	settings := <-seen
	awaitState(t, c, response.ID, cwd, "idle", "end_turn")
	if len(settings.MCPServers) != 1 || string(settings.ConfigOptions[0].CurrentValue) != `"a"` {
		t.Fatalf("settings=%+v", settings)
	}
	// Resume replaces the entire client-provided MCP set, including omission.
	sessionRequest(t, c, "resume", "session/resume", map[string]any{"cwd": cwd, "sessionId": response.ID})
	submit(t, c, "prompt2", response.ID, "hello", "")
	awaitState(t, c, response.ID, cwd, "idle", "end_turn")
	if len((<-seen).MCPServers) != 0 {
		t.Fatal("stale MCP configuration retained")
	}
}

func TestSetupRejectsMalformedMCPAndDuplicateInitialConfig(t *testing.T) {
	manager, _ := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { return "", nil }, v2.SessionOptions{MCPStdio: true, MCPHTTP: true})
	c := sessionClient(t, manager)
	for _, servers := range []any{
		[]any{map[string]any{"type": "stdio", "name": "relative", "command": "server"}},
		[]any{map[string]any{"type": "sse", "name": "old", "url": "https://example.test"}},
		[]any{map[string]any{"type": "http", "name": "same", "url": "https://example.test"}, map[string]any{"type": "http", "name": "same", "url": "https://example.test"}},
	} {
		replies := c.Request("bad", "session/new", map[string]any{"cwd": t.TempDir(), "mcpServers": servers}, time.Second)
		if replies[len(replies)-1].Error == nil {
			t.Fatal("malformed MCP accepted")
		}
	}
	replies := c.Request("duplicate", "session/new", map[string]any{"cwd": t.TempDir(), "configOptions": []any{map[string]any{"configId": "unknown", "type": "id", "value": "a"}, map[string]any{"configId": "unknown", "type": "id", "value": "b"}}}, time.Second)
	if replies[len(replies)-1].Error == nil {
		t.Fatal("duplicate initial values accepted")
	}
}

func TestMCPRejectsNullRequiredValuesBeforeCreatingSession(t *testing.T) {
	manager, _ := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { return "", nil }, v2.SessionOptions{MCPStdio: true, MCPHTTP: true})
	c := sessionClient(t, manager)
	for _, raw := range []string{`{"type":"stdio","name":"x","command":"/server","args":[null]}`, `{"type":"stdio","name":"x","command":"/server","env":[{}]}`, `{"type":"http","name":"x","url":"https://example.test","headers":[{"name":"Authorization","value":null}]}`} {
		replies := c.Request("bad", "session/new", map[string]any{"cwd": t.TempDir(), "mcpServers": []json.RawMessage{json.RawMessage(raw)}}, time.Second)
		if replies[len(replies)-1].Error == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	replies := sessionRequest(t, c, "list", "session/list", map[string]any{})
	var list struct {
		Sessions []any `json:"sessions"`
	}
	replies[len(replies)-1].ResultInto(t, &list)
	if len(list.Sessions) != 0 {
		t.Fatal("invalid setup created sessions")
	}
}
