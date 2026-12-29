package commandbridge_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	"github.com/hecatehq/acp-adapter-kit/acptest"
	"github.com/hecatehq/acp-adapter-kit/commandbridge"
	adapterprocess "github.com/hecatehq/acp-adapter-kit/process"
	"github.com/hecatehq/acp-adapter-kit/runtimeacp"
)

func TestV2CommandServerRunsAndRetainsTranscript(t *testing.T) {
	calls := 0
	spec := commandbridge.Spec{NewID: func() string { return "550e8400-e29b-41d4-a716-446655440000" }, IncludeTranscript: true, BuildPrompt: func(s commandbridge.Session, p runtimeacp.PromptParams) (adapterprocess.Spec, error) {
		calls++
		if s.ID != "550e8400-e29b-41d4-a716-446655440000" {
			t.Error("native ID factory bypassed")
		}
		text, err := commandbridge.RequirePromptText(p)
		if calls == 2 && !contains(text, "answer") {
			t.Error("missing transcript")
		}
		return adapterprocess.Spec{Command: "fixture", Dir: s.CWD}, err
	}, Runner: commandbridge.RunnerFunc(func(context.Context, adapterprocess.Spec) (adapterprocess.Result, error) {
		return adapterprocess.Result{Stdout: []byte("answer")}, nil
	})}
	server := commandbridge.NewProtocolServer(acp.AdapterInfo{Name: "fixture", Version: "test"}, spec)
	client := acptest.NewLiveClient(t, server)
	init := client.Request("init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]any{"name": "client", "version": "test"}}, time.Second)
	var resp struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	init[len(init)-1].ResultInto(t, &resp)
	if resp.ProtocolVersion != 2 {
		t.Fatal("v2 not negotiated")
	}
	cwd := t.TempDir()
	replies := client.Request("new", "session/new", map[string]any{"cwd": cwd}, time.Second)
	var session struct {
		ID string `json:"sessionId"`
	}
	replies[len(replies)-1].ResultInto(t, &session)
	for i := 0; i < 2; i++ {
		client.Request(fmt.Sprint(i), "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []any{map[string]any{"type": "text", "text": "hello"}}}, time.Second)
		waitV2Idle(t, client, session.ID, cwd)
	}
	client.Request("close", "session/close", map[string]any{"sessionId": session.ID}, time.Second)
}
func contains(s, part string) bool { return strings.Contains(s, part) }
func waitV2Idle(t *testing.T, c *acptest.LiveClient, id, cwd string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		replies := c.Request("state", "session/resume", map[string]any{"sessionId": id, "cwd": cwd}, time.Second)
		for _, r := range replies {
			if r.Error != nil {
				t.Fatal(r.Error)
			}
			if r.Method == "session/update" {
				var p struct {
					Update struct {
						State      string `json:"state"`
						StopReason string `json:"stopReason"`
					} `json:"update"`
				}
				_ = json.Unmarshal(r.Params, &p)
				if p.Update.State == "idle" {
					if p.Update.StopReason != "end_turn" {
						t.Fatalf("stop=%s", p.Update.StopReason)
					}
					return
				}
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no idle")
}

func TestV2CommandServerPermissionDenialStopsStream(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprint(allow), func(t *testing.T) {
			ranAfterPermission := false
			spec := commandbridge.Spec{BuildPrompt: func(s commandbridge.Session, p runtimeacp.PromptParams) (adapterprocess.Spec, error) {
				return adapterprocess.Spec{Command: "fixture", Dir: s.CWD}, nil
			}, NewStreamParser: func(commandbridge.Session, runtimeacp.PromptParams) commandbridge.StreamParser {
				return commandbridge.NewJSONLStreamParser(func(map[string]any) (commandbridge.JSONLMapping, error) {
					return commandbridge.JSONLMapping{Events: []commandbridge.StreamEvent{commandbridge.ToolCallPermissionRequest("call", "Run", "execute", nil, []commandbridge.PermissionOption{{OptionID: "allow_once", Name: "Allow forever", Kind: "allow_always"}, {OptionID: "reject_once", Name: "Reject forever", Kind: "reject_always"}})}}, nil
				})
			}, Runner: streamingRunnerFunc(func(ctx context.Context, s adapterprocess.Spec, onChunk func([]byte) error) (adapterprocess.Result, error) {
				if err := onChunk([]byte("{}\n")); err != nil {
					return adapterprocess.Result{}, err
				}
				ranAfterPermission = true
				return adapterprocess.Result{}, nil
			})}
			c := acptest.NewLiveClient(t, commandbridge.NewProtocolServer(acp.AdapterInfo{Name: "fixture", Version: "test"}, spec), acptest.WithLiveResponseHandler(func(c *acptest.LiveClient, r acptest.Response) {
				if r.Method == "session/request_permission" {
					var permission struct {
						Options []struct {
							Kind string `json:"kind"`
						} `json:"options"`
					}
					_ = json.Unmarshal(r.Params, &permission)
					if len(permission.Options) != 2 || permission.Options[0].Kind != "allow_once" || permission.Options[1].Kind != "reject_once" {
						t.Errorf("unscoped persistent option offered: %s", r.Params)
					}
					choice := "reject_once"
					if allow {
						choice = "allow_once"
					}
					c.Write(json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"outcome":{"outcome":"selected","optionId":%q}}}`, r.ID, choice)))
				}
			}))
			c.Request("init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]any{"name": "client", "version": "test"}}, time.Second)
			cwd := t.TempDir()
			replies := c.Request("new", "session/new", map[string]any{"cwd": cwd}, time.Second)
			var session struct {
				ID string `json:"sessionId"`
			}
			replies[len(replies)-1].ResultInto(t, &session)
			c.Request("prompt", "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []any{map[string]any{"type": "text", "text": "hello"}}}, time.Second)
			done := false
			for i := 0; i < 100 && !done; i++ {
				replies := c.Request("state", "session/resume", map[string]any{"sessionId": session.ID, "cwd": cwd}, time.Second)
				for _, r := range replies {
					if r.Method == "session/update" {
						var p struct {
							Update struct {
								State      string `json:"state"`
								StopReason string `json:"stopReason"`
							} `json:"update"`
						}
						_ = json.Unmarshal(r.Params, &p)
						if p.Update.State == "idle" {
							want := "error"
							if allow {
								want = "end_turn"
							}
							if p.Update.StopReason != want {
								t.Fatalf("stop=%s", p.Update.StopReason)
							}
							done = true
						}
					}
				}
				time.Sleep(time.Millisecond)
			}
			if !done || ranAfterPermission != allow {
				t.Fatalf("done=%v continued=%v", done, ranAfterPermission)
			}
		})
	}
}

func TestV2CommandServerConvertsLegacyDiff(t *testing.T) {
	spec := commandbridge.Spec{BuildPrompt: func(s commandbridge.Session, p runtimeacp.PromptParams) (adapterprocess.Spec, error) {
		return adapterprocess.Spec{Command: "fixture", Dir: s.CWD}, nil
	}, NewStreamParser: func(s commandbridge.Session, p runtimeacp.PromptParams) commandbridge.StreamParser {
		return commandbridge.NewJSONLStreamParser(func(map[string]any) (commandbridge.JSONLMapping, error) {
			event := commandbridge.ToolCallFinish("edit", "Edit", "edit", "completed", nil)
			event.Update["content"] = []any{map[string]any{"type": "diff", "path": s.CWD + "/file", "oldText": "before", "newText": "after"}}
			return commandbridge.JSONLMapping{Events: []commandbridge.StreamEvent{event}}, nil
		})
	}, Runner: commandbridge.RunnerFunc(func(context.Context, adapterprocess.Spec) (adapterprocess.Result, error) {
		return adapterprocess.Result{Stdout: []byte("{}\n")}, nil
	})}
	c := acptest.NewLiveClient(t, commandbridge.NewProtocolServer(acp.AdapterInfo{Name: "fixture", Version: "test"}, spec))
	c.Request("init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]any{"name": "client", "version": "test"}}, time.Second)
	cwd := t.TempDir()
	replies := c.Request("new", "session/new", map[string]any{"cwd": cwd}, time.Second)
	var session struct {
		ID string `json:"sessionId"`
	}
	replies[len(replies)-1].ResultInto(t, &session)
	c.Request("prompt", "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []any{map[string]any{"type": "text", "text": "hello"}}}, time.Second)
	waitV2Idle(t, c, session.ID, cwd)
}

func TestV2ProviderTerminalCancelReportsCancelled(t *testing.T) {
	started := make(chan struct{})
	spec := commandbridge.Spec{BuildPrompt: func(s commandbridge.Session, p runtimeacp.PromptParams) (adapterprocess.Spec, error) {
		return adapterprocess.Spec{Command: "fixture", Dir: s.CWD}, nil
	}, Runner: commandbridge.RunnerFunc(func(ctx context.Context, s adapterprocess.Spec) (adapterprocess.Result, error) {
		close(started)
		<-ctx.Done()
		return adapterprocess.Result{}, ctx.Err()
	})}
	c := acptest.NewLiveClient(t, commandbridge.NewProtocolServer(acp.AdapterInfo{Name: "fixture", Version: "test"}, spec))
	c.Request("init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]any{"name": "client", "version": "test"}}, time.Second)
	cwd := t.TempDir()
	replies := c.Request("new", "session/new", map[string]any{"cwd": cwd}, time.Second)
	var session struct {
		ID string `json:"sessionId"`
	}
	replies[len(replies)-1].ResultInto(t, &session)
	replies = c.Request("prompt", "session/prompt", map[string]any{"sessionId": session.ID, "prompt": []any{map[string]any{"type": "text", "text": "hello"}}}, time.Second)
	var inserted struct {
		ID string `json:"messageId"`
	}
	replies[len(replies)-1].ResultInto(t, &inserted)
	<-started
	c.Request("cancel", "terminal/cancel", map[string]any{"sessionId": session.ID, "terminalId": inserted.ID + "/terminal"}, time.Second)
	found := false
	for i := 0; i < 100 && !found; i++ {
		replies = c.Request("state", "session/resume", map[string]any{"sessionId": session.ID, "cwd": cwd}, time.Second)
		for _, r := range replies {
			if r.Method != "session/update" {
				continue
			}
			var p struct {
				Update struct {
					State  string `json:"state"`
					Reason string `json:"stopReason"`
				} `json:"update"`
			}
			_ = json.Unmarshal(r.Params, &p)
			if p.Update.State == "idle" {
				if p.Update.Reason != "cancelled" {
					t.Fatalf("reason=%s", p.Update.Reason)
				}
				found = true
			}
		}
		time.Sleep(time.Millisecond)
	}
	if !found {
		t.Fatal("no cancelled idle")
	}
	replies = c.Request("replay", "session/resume", map[string]any{"sessionId": session.ID, "cwd": cwd, "replayFrom": map[string]any{"type": "start"}}, time.Second)
	found = false
	for _, r := range replies {
		if strings.Contains(string(r.Params), `"status":"cancelled"`) {
			found = true
		}
	}
	if !found {
		t.Fatal("wrapper not cancelled")
	}
}

type providerBindings struct {
	id, cwd string
}

func (s *providerBindings) Create(cwd string) (string, error) { s.cwd = cwd; return s.id, nil }
func (s *providerBindings) CanResume(id, cwd string) bool     { return s.id == id && s.cwd == cwd }
func (s *providerBindings) Forget(string) error               { s.cwd = ""; return nil }

func TestV2ProviderBindingsCarryNativeIdentityAcrossServers(t *testing.T) {
	bindings := &providerBindings{id: "durable"}
	cwd := t.TempDir()
	calls := make(chan commandbridge.Session, 2)
	spec := commandbridge.Spec{
		V2Bindings:        bindings,
		NewID:             func() string { return "ephemeral" },
		IncludeTranscript: true,
		BuildPrompt: func(s commandbridge.Session, params runtimeacp.PromptParams) (adapterprocess.Spec, error) {
			calls <- s
			if text, err := commandbridge.RequirePromptText(params); err != nil || text != "hello" {
				t.Errorf("unexpected prompt %q: %v", text, err)
			}
			return adapterprocess.Spec{Command: "fixture", Dir: s.CWD}, nil
		},
		Runner: commandbridge.RunnerFunc(func(context.Context, adapterprocess.Spec) (adapterprocess.Result, error) {
			return adapterprocess.Result{Stdout: []byte("answer")}, nil
		}),
	}
	for i, method := range []string{"session/new", "session/resume"} {
		c := acptest.NewLiveClient(t, commandbridge.NewProtocolServer(acp.AdapterInfo{Name: "fixture", Version: "test"}, spec))
		c.Request("init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "client", "version": "test"}}, time.Second)
		args := map[string]any{"cwd": cwd}
		if i > 0 {
			args["sessionId"] = bindings.id
		}
		r := c.Request("open", method, args, time.Second)
		var opened struct {
			ID string `json:"sessionId"`
		}
		r[len(r)-1].ResultInto(t, &opened)
		if i == 0 && opened.ID != bindings.id {
			t.Fatalf("new id = %q", opened.ID)
		}
		c.Request("prompt", "session/prompt", map[string]any{"sessionId": bindings.id, "prompt": []any{map[string]string{"type": "text", "text": "hello"}}}, time.Second)
		waitV2Idle(t, c, bindings.id, cwd)
		select {
		case s := <-calls:
			if s.ID != bindings.id || s.CWD != cwd || s.Adopted != (i > 0) || s.PromptCount != 0 {
				t.Fatalf("wrong provider identity: %+v", s)
			}
		default:
			t.Fatal("provider was not called")
		}
		c.Request("close", "session/close", map[string]string{"sessionId": bindings.id}, time.Second)
	}
}
