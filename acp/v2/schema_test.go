package v2_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
	"github.com/hecatehq/acp-adapter-kit/acptest"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The Linux CI job supplies the upstream schema. Normal Go tests stay offline.
// Compile the concrete method payloads because the envelope alone does not
// associate a result with its originating request.
func publishedSchema(t *testing.T, updates map[string]bool) func(method, part string, value any) {
	t.Helper()
	path := os.Getenv("ACP_V2_SCHEMA")
	if path == "" {
		t.Skip("set ACP_V2_SCHEMA to the pinned beta.9 schema file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// schema-v2.0.0-beta.9, schema/v2/schema.json
	const digest = "3a38d92bc788cf07a8882e2880b5a720ebc836c17c2cb48eea001a6448a7b750"
	if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != digest {
		t.Fatalf("unexpected ACP v2 schema checksum %s", got)
	}
	var spec struct {
		Methods map[string]map[string]map[string]string `json:"x-methods"`
		Defs    map[string]struct {
			AnyOf []struct {
				Properties map[string]struct{ Const string }
			}
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	const uri = "https://example.test/schema.json"
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(uri, document); err != nil {
		t.Fatal(err)
	}
	checks := map[string]*jsonschema.Schema{}
	seen := map[string]bool{}
	for _, methods := range spec.Methods {
		for method, parts := range methods {
			for part, ref := range parts {
				rule, err := compiler.Compile(uri + ref)
				if err != nil {
					t.Fatalf("%s %s: %v", method, part, err)
				}
				checks[method+" "+part] = rule
			}
		}
	}
	if len(checks) == 0 {
		t.Fatal("empty ACP method registry")
	}
	t.Cleanup(func() {
		if t.Failed() {
			return
		}
		var variants int
		for _, variant := range spec.Defs["SessionUpdate"].AnyOf {
			if kind := variant.Properties["sessionUpdate"].Const; kind != "" {
				variants++
				if !updates[kind] {
					t.Errorf("unexercised session/update kind %s", kind)
				}
			}
		}
		if variants == 0 {
			t.Error("empty session/update variant registry")
		}
		t.Logf("checked %d method payload definitions and %d session update variants", len(checks), variants)
		for key := range checks {
			if !seen[key] {
				t.Errorf("unexercised schema entry %s", key)
			}
		}
	})
	return func(method, part string, value any) {
		t.Helper()
		key := method + " " + part
		rule := checks[key]
		if rule == nil {
			t.Fatalf("unrecognized schema entry %s", key)
		}
		wire, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := jsonschema.UnmarshalJSON(bytes.NewReader(wire))
		if err != nil {
			t.Fatal(err)
		}
		if err := rule.Validate(payload); err != nil {
			t.Fatalf("invalid %s %.200s: %v", key, wire, err)
		}
		seen[key] = true
	}
}

// Drive a real stdio connection. All runtime work, credentials, interaction
// and permission decisions in this fixture are synthetic.
func TestPublishedV2Schema(t *testing.T) {
	observed := map[string]bool{}
	check := publishedSchema(t, observed)
	manager := schemaFixture(t)
	server := acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{
		2: func() *acp.Server { return manager.NewImplementation(v2.Implementation{Name: "fixture", Version: "1"}) },
	})
	cwd := t.TempDir()
	var root, stop string
	var replayed, started bool
	client := acptest.NewLiveClient(t, server, acptest.WithLiveResponseHandler(func(c *acptest.LiveClient, r acptest.Response) {
		if r.Method == "" {
			return
		}
		if len(r.ID) == 0 {
			check(r.Method, "notification", r.Params)
			if r.Method == "session/update" {
				var event struct {
					SessionID string
					Update    struct {
						SessionUpdate, StopReason string
						State                     json.RawMessage
					}
				}
				r.ParamsInto(t, &event)
				observed[event.Update.SessionUpdate] = true
				if event.SessionID == root {
					if event.Update.SessionUpdate == "state_update" {
						switch string(event.Update.State) {
						case `"running"`, `"requires_action"`:
							started = true
						case `"idle"`:
							if started {
								stop = event.Update.StopReason
							}
						}
					}
					if event.Update.SessionUpdate == "replay_complete" {
						replayed = true
					}
				}
			}
			return
		}
		check(r.Method, "request", r.Params)
		var p struct{ Mode, Title string }
		r.ParamsInto(t, &p)
		var result map[string]any
		switch r.Method {
		case "session/request_permission":
			if p.Title == "Wait for cancellation" {
				handle := map[string]string{"sessionId": root}
				check("session/cancel", "notification", handle)
				c.Notify("session/cancel", handle)
				return
			}
			result = map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": "allow"}}
		case "elicitation/create":
			result = map[string]any{"action": "accept"}
			if p.Mode == "form" {
				result["content"] = map[string]string{"label": "fixture"}
			}
		default:
			t.Fatalf("unexpected request %q", r.Method)
		}
		check(r.Method, "result", result)
		c.Write(map[string]any{"jsonrpc": "2.0", "id": r.ID, "result": result})
	}))
	var seq int
	request := func(method string, params any) acptest.Response {
		t.Helper()
		check(method, "request", params)
		seq++
		frames := sessionRequest(t, client, fmt.Sprint(seq), method, params)
		response := frames[len(frames)-1]
		check(method, "result", response.Result)
		return response
	}
	empty := map[string]any{}
	request("initialize", map[string]any{
		"protocolVersion": 2,
		"info":            map[string]string{"name": "client", "version": "1"},
		"capabilities":    map[string]any{"elicitation": map[string]any{"form": empty, "url": empty}},
	})
	request("auth/status", empty)
	request("auth/login", map[string]string{"methodId": "fixture"})
	request("session/options", map[string]string{"cwd": cwd})
	var created struct{ SessionID string }
	request("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{map[string]any{
		"type": "stdio", "name": "fixture", "command": filepath.Join(cwd, "fixture"), "args": []string{}, "env": []any{},
	}}}).ResultInto(t, &created)
	root = created.SessionID
	handle := map[string]string{"sessionId": root}
	request("session/set_title", map[string]string{"sessionId": root, "title": "Schema fixture"})
	request("session/list", empty)
	request("session/set_config_option", map[string]any{"sessionId": root, "type": "boolean", "configId": "safe", "value": false})
	prompt := func(text, reason string) {
		t.Helper()
		stop, started = "", false
		request("session/prompt", map[string]any{"sessionId": root, "prompt": []any{map[string]string{"type": "text", "text": text}}})
		// Collect asynchronous frames without changing the session or triggering
		// a resume. LiveClient dispatches callbacks while awaiting each response.
		for deadline := time.Now().Add(5 * time.Second); stop == "" && time.Now().Before(deadline); {
			request("session/list", empty)
			if stop == "" {
				time.Sleep(time.Millisecond)
			}
		}
		if stop != reason {
			t.Fatalf("idle reason %q, want %q", stop, reason)
		}
	}
	prompt(strings.Repeat("x", 130<<10), "end_turn")
	for deadline := time.Now().Add(5 * time.Second); (!observed["terminal_output_chunk"] || !observed["available_commands_update"]) && time.Now().Before(deadline); {
		request("session/list", empty)
		time.Sleep(time.Millisecond)
	}
	request("terminal/cancel", map[string]string{"sessionId": root, "terminalId": "terminal"})
	request("tool_call/cancel", map[string]string{"sessionId": root, "toolCallId": "background"})
	prompt("cancel", "cancelled")
	request("session/close", handle)
	request("session/resume", map[string]any{"sessionId": root, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	if !replayed {
		t.Fatal("missing replay marker")
	}
	request("session/close", handle)
	request("session/delete", handle)
	request("auth/logout", empty)
}

func schemaFixture(t *testing.T) *v2.SessionManager {
	t.Helper()
	var signedIn atomic.Bool
	manager, err := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		choices := []v2.PermissionOption{
			{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
			{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
		}
		if bytes.Contains(p.Content[0], []byte("cancel")) {
			_, _ = turn.RequestPermission(v2.PermissionRequest{Title: "Wait for cancellation", Options: choices})
			return "", nil
		}
		check := func(err error) {
			if err != nil && ctx.Err() == nil {
				t.Error(err)
			}
		}
		check(turn.Thought("thought", "Checking"))
		check(turn.Notice("warning", "Check", "Fixture"))
		check(turn.Plan("items", []v2.PlanEntry{{Content: "Run", Status: "in_progress", Priority: "medium"}}))
		check(turn.MarkdownPlan("md", "### Check", ""))
		check(turn.RemovePlan("items"))
		check(turn.Compaction("c", "in_progress", ""))
		check(turn.CompactionChunk("c", json.RawMessage(`{"type":"text","text":"summary"}`)))
		check(turn.Compaction("c", "completed", ""))
		check(turn.Usage(40, 100))
		check(turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "edit", Title: sdk.PatchSet("Review"), Status: sdk.PatchSet("in_progress")}))
		diff, err := json.Marshal(map[string]any{
			"type":    "diff",
			"changes": []any{map[string]string{"operation": "modify", "path": filepath.Join(p.Cwd, "file")}},
			"patch":   map[string]string{"format": "git_patch", "text": "diff --git a/file b/file"},
		})
		check(err)
		check(turn.ToolContent("edit", diff))
		subject, err := json.Marshal(map[string]string{"type": "command", "command": "echo ok", "toolCallId": "edit", "cwd": p.Cwd})
		check(err)
		decision, err := turn.RequestPermission(v2.PermissionRequest{Title: "Approve", Subject: subject, Options: choices})
		check(err)
		if !decision.Allowed {
			return "", &acp.RPCError{Code: -32603, Message: "expected approval"}
		}
		check(turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "edit", Status: sdk.PatchSet("completed")}))
		_, err = turn.Elicit(v2.Elicitation{
			Message:         "Fill form",
			RequestedSchema: json.RawMessage(`{"type":"object","properties":{"label":{"type":"string"}},"required":["label"]}`),
		})
		check(err)
		_, err = turn.Subagent("Review", strings.Repeat("check ", 23000), func(_ context.Context, s *v2.Turn) error { return s.Text("done") })
		check(err)
		_, err = turn.BackgroundSubagent("Watch", "Report", func(ctx context.Context, _ *v2.Turn) error { <-ctx.Done(); return ctx.Err() })
		check(err)
		check(turn.BackgroundTerminal("terminal", "echo", p.Cwd, func(ctx context.Context, emit func([]byte) error) (*int64, *string) {
			_ = emit([]byte{0, 255})
			<-ctx.Done()
			return nil, nil
		}))
		check(turn.BackgroundTool(v2.ToolCallUpdate{ToolCallID: "background", Title: sdk.PatchSet("Check")}, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }))
		check(turn.Text("answer"))
		return "", nil
	}, v2.SessionOptions{
		Auth: &v2.Authentication{
			Methods: []v2.AuthMethod{{MethodID: "fixture", Name: "Sign in"}},
			Status: func(context.Context) string {
				if signedIn.Load() {
					return "authenticated"
				}
				return "unauthenticated"
			},
			Logout: func(context.Context) error { signedIn.Store(false); return nil },
			LoginWithInteraction: func(ctx context.Context, id string, ask v2.ElicitFunc) error {
				_, err := ask(v2.Elicitation{
					Message: "Check", URL: "https://example.test/fixture",
					Wait: func(context.Context) error { signedIn.Store(true); return nil },
				})
				return err
			},
		},
		DiscoverCommands: func(context.Context, v2.CommandQuery) ([]v2.Command, error) {
			return []v2.Command{{Name: "inspect", Description: "Inspect changes"}}, nil
		},
		Commands:      []v2.Command{{Name: "review", Description: "Review", InputHint: "files"}},
		ConfigOptions: []v2.ConfigOption{{Type: "boolean", ConfigID: "safe", Name: "Safe", CurrentValue: json.RawMessage("true")}},
		MCPStdio:      true, MCPHTTP: true, AdditionalDirectories: true, SystemPrompt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return manager
}
