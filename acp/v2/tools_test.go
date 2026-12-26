package v2_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
	"github.com/hecatehq/acp-adapter-kit/acptest"
)

func TestToolCallPatchesReplayAndFinalization(t *testing.T) {
	manager, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		must := func(err error) {
			if err != nil {
				panic(err)
			}
		}
		must(turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "call", Name: sdk.PatchSet("read"), Status: sdk.PatchSet("in_progress"), RawInput: sdk.PatchSet(json.RawMessage(`{"n":9007199254740993}`)), Meta: sdk.PatchSet(map[string]json.RawMessage{"a": json.RawMessage(`1`), "b": json.RawMessage(`2`)})}))
		must(turn.ToolContent("call", json.RawMessage(`{"type":"content","content":{"type":"text","text":"first"}}`)))
		must(turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "call", Name: sdk.PatchNull[string](), Meta: sdk.PatchSet(map[string]json.RawMessage{"a": json.RawMessage(`null`)})}))
		if turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "call", Status: sdk.PatchSet("pending")}) == nil {
			panic("accepted backwards status")
		}
		must(turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "call", Status: sdk.PatchSet("completed")}))
		if turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "call", Status: sdk.PatchSet("failed")}) == nil {
			panic("changed final status")
		}
		must(turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "unfinished"}))
		return "", nil
	})
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	submit(t, client, "prompt", id, "hello", "")
	awaitState(t, client, id, cwd, "idle", "end_turn")
	replies := sessionRequest(t, client, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]any{"type": "start"}})
	var calls []map[string]json.RawMessage
	for _, r := range replies {
		if r.Method != "session/update" {
			continue
		}
		var p struct {
			Update map[string]json.RawMessage `json:"update"`
		}
		_ = json.Unmarshal(r.Params, &p)
		if string(p.Update["sessionUpdate"]) == `"tool_call_update"` {
			calls = append(calls, p.Update)
		}
	}
	var full map[string]json.RawMessage
	for _, c := range calls {
		if string(c["toolCallId"]) == `"call"` && c["content"] != nil {
			full = c
		}
	}
	if full == nil || string(full["name"]) != "null" || string(full["rawInput"]) != `{"n":9007199254740993}` || string(full["_meta"]) != `{"b":2}` {
		t.Fatalf("snapshot=%s", mustJSON(full))
	}
	if string(full["status"]) != `"completed"` {
		t.Fatal("wrong final status")
	}
	found := false
	for _, c := range calls {
		if string(c["toolCallId"]) == `"unfinished"` && string(c["status"]) == `"failed"` {
			found = true
		}
	}
	if !found {
		t.Fatal("unfinished tool not finalized")
	}
}
func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestPermissionDecisionsFailClosed(t *testing.T) {
	for _, tt := range []struct {
		name, kind, outcome string
		allow               bool
	}{
		{"allow once", "allow_once", `{"outcome":"selected","optionId":"allow"}`, true},
		{"allow always", "allow_always", `{"outcome":"selected","optionId":"allow"}`, true},
		{"reject ID", "reject_once", `{"outcome":"selected","optionId":"allow"}`, false},
		{"cancelled", "allow_once", `{"outcome":"cancelled"}`, false},
		{"unknown option", "allow_once", `{"outcome":"selected","optionId":"other"}`, false},
		{"unknown outcome", "allow_once", `{"outcome":"future"}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := make(chan v2.PermissionDecision, 1)
			manager, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
				d, err := turn.RequestPermission(v2.PermissionRequest{Title: "Run", ToolCall: &v2.ToolCallUpdate{ToolCallID: "call"}, Options: []v2.PermissionOption{{OptionID: "allow", Name: "Choice", Kind: tt.kind}}})
				if err != nil {
					return "", &acp.RPCError{Code: -32000, Message: err.Error()}
				}
				result <- d
				if d.Allowed {
					if err := turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "call", Status: sdk.PatchSet("completed")}); err != nil {
						panic(err)
					}
				}
				return "", nil
			})
			client := sessionClient(t, manager, acptest.WithLiveResponseHandler(func(c *acptest.LiveClient, r acptest.Response) {
				if r.Method == "session/request_permission" {
					c.Write(json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"outcome":%s}}`, r.ID, tt.outcome)))
				}
			}))
			cwd := t.TempDir()
			id := newSession(t, client, cwd)
			submit(t, client, "prompt", id, "hello", "")
			awaitState(t, client, id, cwd, "idle", "end_turn")
			select {
			case d := <-result:
				if d.Allowed != tt.allow {
					t.Fatalf("decision=%+v", d)
				}
			case <-time.After(time.Second):
				t.Fatal("no decision")
			}
		})
	}
}

func TestPendingPermissionCancelledBeforeIdleAndClose(t *testing.T) {
	for _, closeSession := range []bool{false, true} {
		t.Run(fmt.Sprintf("close=%v", closeSession), func(t *testing.T) {
			returned := make(chan v2.PermissionDecision, 1)
			manager, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
				d, _ := turn.RequestPermission(v2.PermissionRequest{Title: "Run", ToolCall: &v2.ToolCallUpdate{ToolCallID: "call"}, Options: []v2.PermissionOption{{OptionID: "yes", Name: "Allow", Kind: "allow_once"}}})
				returned <- d
				return "", nil
			})
			var permissionID json.RawMessage
			client := sessionClient(t, manager, acptest.WithLiveResponseHandler(func(c *acptest.LiveClient, r acptest.Response) {
				if r.Method == "session/request_permission" {
					permissionID = append(json.RawMessage(nil), r.ID...)
				}
			}))
			cwd := t.TempDir()
			id := newSession(t, client, cwd)
			submit(t, client, "prompt", id, "hello", "")
			awaitState(t, client, id, cwd, "requires_action", "")
			if len(permissionID) == 0 {
				t.Fatal("missing permission request")
			}
			var replies []acptest.Response
			if closeSession {
				replies = sessionRequest(t, client, "close", "session/close", map[string]any{"sessionId": id})
			} else {
				client.Notify("session/cancel", map[string]any{"sessionId": id})
				replies = awaitState(t, client, id, cwd, "idle", "cancelled")
			}
			cancelled, toolFinal, idle := -1, -1, -1
			for i, r := range replies {
				if r.Method == "$/cancel_request" {
					cancelled = i
				}
				if r.Method == "session/update" {
					var p struct {
						Update map[string]json.RawMessage `json:"update"`
					}
					_ = json.Unmarshal(r.Params, &p)
					if string(p.Update["status"]) == `"cancelled"` {
						toolFinal = i
					}
					if string(p.Update["state"]) == `"idle"` {
						idle = i
					}
				}
			}
			if cancelled < 0 || toolFinal < 0 || idle < 0 || cancelled > idle || toolFinal > idle {
				t.Fatalf("wrong cancellation order: cancel=%d tool=%d idle=%d", cancelled, toolFinal, idle)
			}
			select {
			case d := <-returned:
				if d.Allowed {
					t.Fatal("cancelled permission approved")
				}
			case <-time.After(time.Second):
				t.Fatal("permission wait did not drain")
			}
			client.Write(json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"outcome":{"outcome":"selected","optionId":"yes"}}}`, permissionID)))
			sessionRequest(t, client, "barrier", "session/list", map[string]any{})
			replay := sessionRequest(t, client, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]any{"type": "start"}})
			for _, r := range replay {
				if r.Method == "session/request_permission" {
					t.Fatal("permission request replayed")
				}
			}
		})
	}
}

func TestConcurrentPermissionsKeepRequiresAction(t *testing.T) {
	results := make(chan error, 2)
	manager, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		for _, id := range []string{"a", "b"} {
			go func(id string) {
				_, err := turn.RequestPermission(v2.PermissionRequest{Title: id, Options: []v2.PermissionOption{{OptionID: "no", Name: "Deny", Kind: "reject_once"}}})
				results <- err
			}(id)
		}
		for i := 0; i < 2; i++ {
			if err := <-results; err != nil {
				return "", &acp.RPCError{Code: -32000, Message: err.Error()}
			}
		}
		return "", nil
	})
	var pending []json.RawMessage
	client := sessionClient(t, manager, acptest.WithLiveResponseHandler(func(c *acptest.LiveClient, r acptest.Response) {
		if r.Method == "session/request_permission" {
			pending = append(pending, append(json.RawMessage(nil), r.ID...))
		}
	}))
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	submit(t, client, "prompt", id, "hello", "")
	for i := 0; i < 100 && len(pending) < 2; i++ {
		sessionRequest(t, client, fmt.Sprint("barrier", i), "session/list", map[string]any{})
		time.Sleep(time.Millisecond)
	}
	if len(pending) != 2 {
		t.Fatalf("pending=%d", len(pending))
	}
	client.Write(json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"outcome":{"outcome":"selected","optionId":"no"}}}`, pending[0])))
	replies := sessionRequest(t, client, "one-left", "session/resume", map[string]any{"sessionId": id, "cwd": cwd})
	for _, u := range updates(t, replies) {
		if u.Update.State == "running" {
			t.Fatal("resumed while another permission is pending")
		}
	}
	client.Write(json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"outcome":{"outcome":"selected","optionId":"no"}}}`, pending[1])))
	awaitState(t, client, id, cwd, "idle", "end_turn")
}

func TestToolContentV2Shapes(t *testing.T) {
	manager, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		path := mustJSON(p.Cwd + "/file")
		oldPath := mustJSON(p.Cwd + "/old")
		valid := []string{
			`{"type":"diff","changes":[{"operation":"modify","path":` + path + `}],"patch":{"format":"git_patch","text":"diff"}}`,
			`{"type":"diff","changes":[{"operation":"move","oldPath":` + oldPath + `,"path":` + path + `}]}`,
			`{"type":"_future","opaque":{"n":9007199254740993}}`,
			`{"type":"content","content":{"type":"text","text":"ok"}}`,
		}
		for _, raw := range valid {
			if err := turn.ToolContent("chunks-first", json.RawMessage(raw)); err != nil {
				return "", &acp.RPCError{Code: -32000, Message: err.Error()}
			}
		}
		for _, raw := range []string{`{"type":"diff","path":` + path + `,"newText":"old-shape"}`, `{"type":"diff","changes":[]}`, `{"type":"content","content":{"type":"text"}}`, `{"type":"content","content":{"type":"image","data":""}}`, `{"type":"session"}`} {
			if turn.ToolContent("chunks-first", json.RawMessage(raw)) == nil {
				return "", &acp.RPCError{Code: -32000, Message: "accepted malformed content " + raw}
			}
		}
		return "", nil
	})
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	submit(t, client, "prompt", id, "hello", "")
	awaitState(t, client, id, cwd, "idle", "end_turn")
}

func TestPermissionHandlerReturnDrainsDetachedWait(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	result := make(chan v2.PermissionDecision, 1)
	manager, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		go func() {
			d, _ := turn.RequestPermission(v2.PermissionRequest{Title: "Detached", ToolCall: &v2.ToolCallUpdate{ToolCallID: "call"}, Options: []v2.PermissionOption{{OptionID: "yes", Name: "Allow", Kind: "allow_once"}}})
			result <- d
		}()
		close(entered)
		<-release
		return "", nil
	})
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	submit(t, client, "prompt", id, "hello", "")
	<-entered
	awaitState(t, client, id, cwd, "requires_action", "")
	close(release)
	awaitState(t, client, id, cwd, "idle", "end_turn")
	select {
	case d := <-result:
		if d.Allowed {
			t.Fatal("ended invocation approved")
		}
	case <-time.After(time.Second):
		t.Fatal("detached permission wait leaked")
	}
}

func TestToolIDsCannotBeReusedAcrossInvocations(t *testing.T) {
	count := 0
	manager, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		count++
		err := turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "same"})
		if count == 1 && err != nil || count > 1 && err == nil {
			return "", &acp.RPCError{Code: -32000, Message: "wrong ownership result"}
		}
		return "", nil
	})
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	for i := 0; i < 2; i++ {
		submit(t, client, fmt.Sprint("prompt", i), id, "hello", "")
		awaitState(t, client, id, cwd, "idle", "end_turn")
	}
}
