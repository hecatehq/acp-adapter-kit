package v2_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
)

func TestTerminalCancelBoundedReplayAndExit(t *testing.T) {
	announced := make(chan struct{})
	finished := make(chan bool, 1)
	manager, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		child, stop := context.WithCancel(ctx)
		defer stop()
		if err := turn.StartTerminal("term", "fixture", p.Cwd, stop); err != nil {
			panic(err)
		}
		for _, invalid := range [][2]uint32{{0, 1}, {1, 0}, {1 << 16, 1}, {1, 1 << 16}} {
			if err := turn.TerminalSize("term", invalid[0], invalid[1]); err == nil {
				t.Errorf("accepted out-of-schema size %v", invalid)
			}
		}
		if err := turn.TerminalSize("term", 65535, 65535); err != nil {
			t.Error(err)
		}
		if err := turn.TerminalSize("term", 80, 24); err != nil {
			panic(err)
		}
		if err := turn.TerminalOutput("term", bytes.Repeat([]byte{0xff}, v2.TerminalOutputLimit+1)); err != nil {
			panic(err)
		}
		close(announced)
		<-child.Done()
		finished <- ctx.Err() == nil
		if err := turn.ExitTerminal("term", nil, nil); err != nil {
			panic(err)
		}
		return "", nil
	})
	c := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, c, cwd)
	submit(t, c, "prompt", id, "hello", "")
	<-announced
	sessionRequest(t, c, "cancel-term", "terminal/cancel", map[string]any{"sessionId": id, "terminalId": "term"})
	if !<-finished {
		t.Fatal("terminal cancel cancelled session foreground")
	}
	awaitState(t, c, id, cwd, "idle", "end_turn")
	bad := c.Request("retry", "terminal/cancel", map[string]any{"sessionId": id, "terminalId": "term"}, time.Second)
	if bad[len(bad)-1].Error == nil || bad[len(bad)-1].Error.Code != -32602 {
		t.Fatal("exited terminal cancel accepted")
	}
	replies := sessionRequest(t, c, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]any{"type": "start"}})
	found := false
	for _, r := range replies {
		if r.Method != "session/update" {
			continue
		}
		var p struct {
			Update struct {
				Kind   string `json:"sessionUpdate"`
				Output struct {
					Data string `json:"data"`
				} `json:"output"`
				Size struct{ Cols, Rows uint32 }
				Exit json.RawMessage `json:"exitStatus"`
				Caps map[string]any  `json:"capabilities"`
			} `json:"update"`
		}
		_ = json.Unmarshal(r.Params, &p)
		if p.Update.Kind != "terminal_update" {
			continue
		}
		found = true
		raw, err := base64.StdEncoding.DecodeString(p.Update.Output.Data)
		if err != nil || len(raw) != v2.TerminalOutputLimit || !bytes.Equal(raw, bytes.Repeat([]byte{0xff}, v2.TerminalOutputLimit)) {
			t.Fatal("terminal snapshot not bounded or byte-preserving")
		}
		if p.Update.Size.Cols != 80 || p.Update.Size.Rows != 24 {
			t.Fatal("terminal size lost")
		}
		if string(p.Update.Exit) != "{}" || len(p.Update.Caps) != 0 {
			t.Fatal("terminal exit/capabilities not retained")
		}
	}
	if !found {
		t.Fatal("terminal missing from replay")
	}
}
