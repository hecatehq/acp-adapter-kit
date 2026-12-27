package v2_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
)

func TestCancelToolDrainsOnlyTheTarget(t *testing.T) {
	ready := make(chan struct{})
	m, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		task, stop := context.WithCancel(ctx)
		defer stop()
		if err := turn.CancellableTool(v2.ToolCallUpdate{ToolCallID: "build", Status: sdk.PatchSet("in_progress")}, stop); err != nil {
			t.Error(err)
		}
		close(ready)
		<-task.Done()
		if ctx.Err() != nil {
			t.Error("cancelled entire foreground")
		}
		if err := turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "build", Status: sdk.PatchSet("cancelled")}); err != nil {
			t.Error(err)
		}
		return "", nil
	})
	c := sessionClient(t, m)
	cwd := t.TempDir()
	id := newSession(t, c, cwd)
	submit(t, c, "run", id, "go", "")
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("not ready")
	}
	args := map[string]any{"sessionId": id, "toolCallId": "build"}
	sessionRequest(t, c, "stop", "tool_call/cancel", args)
	awaitState(t, c, id, cwd, "idle", "end_turn")
	expectRPC(t, c, "tool_call/cancel", args, -32602)
	args["sessionId"] = "missing"
	expectRPC(t, c, "tool_call/cancel", args, -32002)
	replay := sessionRequest(t, c, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	for _, r := range replay {
		if strings.Contains(string(r.Params), `"cancel":{}`) {
			t.Fatal("retained cancellation after exit")
		}
	}
}

func TestBackgroundSurvivesForegroundStopAndDrainsAtClose(t *testing.T) {
	ready := make(chan struct{})
	drained := make(chan string, 2)
	m, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		if err := turn.BackgroundTool(v2.ToolCallUpdate{ToolCallID: "task", Status: sdk.PatchSet("paused")}, func(ctx context.Context) error {
			<-ctx.Done()
			drained <- "tool"
			return ctx.Err()
		}); err != nil {
			t.Error(err)
		}
		if err := turn.BackgroundTerminal("term", "serve", p.Cwd, func(ctx context.Context, output func([]byte) error) (*int64, *string) {
			_ = output([]byte("ready"))
			close(ready)
			<-ctx.Done()
			drained <- "terminal"
			return nil, nil
		}); err != nil {
			t.Error(err)
		}
		<-ctx.Done()
		return "", nil
	})
	c := sessionClient(t, m)
	cwd := t.TempDir()
	id := newSession(t, c, cwd)
	submit(t, c, "run", id, "go", "")
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("not ready")
	}
	c.Notify("session/cancel", map[string]any{"sessionId": id})
	awaitState(t, c, id, cwd, "idle", "cancelled")
	replies := sessionRequest(t, c, "resume", "session/resume", map[string]any{"sessionId": id, "cwd": cwd})
	var last struct {
		Update struct {
			State      string
			Background []json.RawMessage
		}
	}
	if len(replies) < 4 || json.Unmarshal(replies[len(replies)-2].Params, &last) != nil || last.Update.State != "idle" || len(last.Update.Background) != 2 {
		t.Fatalf("missing background %v", replies)
	}
	select {
	case <-drained:
		t.Fatal("foreground cancellation stopped background")
	default:
	}
	sessionRequest(t, c, "cancel", "tool_call/cancel", map[string]any{"sessionId": id, "toolCallId": "task"})
	select {
	case kind := <-drained:
		if kind != "tool" {
			t.Fatal(kind)
		}
	case <-time.After(time.Second):
		t.Fatal("tool still active")
	}
	sessionRequest(t, c, "close", "session/close", map[string]any{"sessionId": id})
	select {
	case kind := <-drained:
		if kind != "terminal" {
			t.Fatal(kind)
		}
	default:
		t.Fatal("did not drain terminal")
	}
}
