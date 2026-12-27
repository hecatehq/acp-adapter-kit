package v2_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
)

func TestChildScopesControlsAndReplay(t *testing.T) {
	start := make(chan string, 1)
	m, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		child, err := turn.BackgroundSubagent("Reviewer", "Check tests", func(ctx context.Context, child *v2.Turn) error {
			if err := child.Text("checking"); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		})
		if err != nil {
			t.Error(err)
		}
		start <- child
		return "", nil
	})
	c := sessionClient(t, m)
	cwd := t.TempDir()
	id := newSession(t, c, cwd)
	submit(t, c, "run", id, "go", "")
	child := <-start
	awaitState(t, c, id, cwd, "idle", "end_turn")
	if child == id || child == "" {
		t.Fatal("child ID")
	}
	params := map[string]any{"cwd": cwd, "sessionId": child, "prompt": []any{map[string]string{"type": "text", "text": "no"}}, "title": "bad"}
	for _, method := range []string{"session/prompt", "session/resume", "session/close", "session/delete", "session/set_title"} {
		expectRPC(t, c, method, params, -32602)
	}
	c.Notify("session/cancel", map[string]string{"sessionId": child})
	for i := 0; i < 100; i++ {
		r := sessionRequest(t, c, "check", "session/resume", map[string]any{"sessionId": id, "cwd": cwd})
		var p struct {
			Update struct{ Background []json.RawMessage }
		}
		_ = json.Unmarshal(r[len(r)-2].Params, &p)
		if len(p.Update.Background) == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	sessionRequest(t, c, "close", "session/close", map[string]any{"sessionId": id})
	next := sessionClient(t, m)
	replay := sessionRequest(t, next, "resume", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	announced := false
	markers := map[string]int{}
	message := false
	for _, u := range updates(t, replay) {
		if u.Update.Kind == "subagent_update" && u.SessionID == id {
			announced = true
		}
		if u.SessionID == child {
			if !announced || u.Update.Kind == "user_message" {
				t.Fatalf("unattributed child update: %v", u)
			}
			if u.Update.Kind == "session_message" {
				message = true
			}
		}
		if u.Update.Kind == "replay_complete" {
			markers[u.SessionID]++
		}
	}
	if markers[id] != 1 || markers[child] != 1 || !message {
		t.Fatal(markers)
	}
}

func TestClosingParentDrainsNestedDelegations(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	m, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		_, _ = turn.Subagent("A", "delegate", func(ctx context.Context, a *v2.Turn) error {
			_, err := a.Subagent("B", "inspect", func(ctx context.Context, b *v2.Turn) error {
				close(started)
				<-ctx.Done()
				close(stopped)
				return ctx.Err()
			})
			return err
		})
		return "", nil
	})
	c := sessionClient(t, m)
	id := newSession(t, c, t.TempDir())
	submit(t, c, "run", id, "go", "")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no nested child")
	}
	sessionRequest(t, c, "close", "session/close", map[string]string{"sessionId": id})
	select {
	case <-stopped:
	default:
		t.Fatal("nested child not stopped")
	}
}
