package v2_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
	"github.com/hecatehq/acp-adapter-kit/acptest"
)

func TestLongInputAndChildInstructionStreamLiveAndReplay(t *testing.T) {
	// Split in the middle of a multibyte character. JSON escaping would turn
	// the child instruction into a single frame well over the transport cap.
	input := strings.Repeat("a✓x", 35000)
	instruction := strings.Repeat("<✓&", 90000)
	child := make(chan string, 1)
	manager, err := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		var original struct{ Text string }
		if len(p.Content) != 2 || json.Unmarshal(p.Content[0], &original) != nil || original.Text != input {
			t.Error("original invocation changed")
		}
		id, err := turn.Subagent("Review", instruction, func(context.Context, *v2.Turn) error { return nil })
		if err != nil {
			t.Error(err)
		}
		child <- id
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := sessionClient(t, manager)
	cwd := t.TempDir()
	root := newSession(t, c, cwd)
	first := sessionRequest(t, c, "prompt", "session/prompt", map[string]any{
		"sessionId": root, "prompt": []any{map[string]any{"type": "text", "text": input, "_meta": map[string]string{"label": "keep"}}, map[string]string{"type": "text", "text": "tail"}},
	})
	var inserted struct{ MessageID string }
	first[len(first)-1].ResultInto(t, &inserted)
	live := append(first, awaitState(t, c, root, cwd, "idle", "end_turn")...)
	id := <-child
	replay := sessionRequest(t, c, "replay", "session/resume", map[string]any{"sessionId": root, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	childMessage := ""
	for _, tc := range []struct {
		name   string
		frames []acptest.Response
	}{{"live", live}, {"replay", replay}} {
		var user, directed strings.Builder
		userReset, participants := false, false
		for _, frame := range tc.frames {
			if frame.Method != "session/update" {
				continue
			}
			if len(frame.Params) >= (1<<20)-64 {
				t.Fatalf("%s oversized session update: %d bytes", tc.name, len(frame.Params))
			}
			var e struct {
				SessionID string
				Update    struct {
					SessionUpdate, MessageID, SenderSessionID, RecipientSessionID string
					Content                                                       json.RawMessage
				}
			}
			frame.ParamsInto(t, &e)
			u := e.Update
			switch u.SessionUpdate {
			case "user_message":
				if u.MessageID != inserted.MessageID || user.Len() != 0 || string(u.Content) != "[]" {
					t.Fatalf("%s missing user reset", tc.name)
				}
				userReset = true
			case "session_message":
				if childMessage == "" {
					childMessage = u.MessageID
				}
				participants = e.SessionID == id && u.SenderSessionID == root && u.RecipientSessionID == id && u.MessageID == childMessage && string(u.Content) == "[]"
			case "user_message_chunk", "session_message_chunk":
				var b struct {
					Text string
					Meta map[string]string `json:"_meta"`
				}
				if json.Unmarshal(u.Content, &b) != nil {
					t.Fatal("invalid block")
				}
				if u.SessionUpdate == "session_message_chunk" {
					if !participants || u.MessageID != childMessage || e.SessionID != id {
						t.Fatal("lost child message association")
					}
					directed.WriteString(b.Text)
				} else {
					if u.MessageID != inserted.MessageID || e.SessionID != root || (b.Text != "tail" && b.Meta["label"] != "keep") {
						t.Fatal("lost input identity or metadata")
					}
					user.WriteString(b.Text)
				}
			}
		}
		if tc.name == "replay" && !userReset {
			t.Fatal("replay did not reset the user message")
		}
		if user.String() != input+"tail" || directed.String() != instruction {
			t.Fatalf("%s chunk payloads changed (%d, %d)", tc.name, user.Len(), directed.Len())
		}
	}
}

func TestBoundedToolAndCompactionReplay(t *testing.T) {
	text := strings.Repeat("x", 70000)
	block, _ := json.Marshal(map[string]string{"type": "text", "text": text})
	item, _ := json.Marshal(map[string]any{"type": "content", "content": json.RawMessage(block)})
	manager, err := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		if err := turn.Compaction("too-large", "failed", strings.Repeat("<", 180000)); err == nil {
			t.Error("oversized compaction error accepted")
		}
		if err := turn.Compaction("c", "in_progress", ""); err != nil {
			t.Error(err)
		}
		for i := 0; i < 16; i++ {
			if err := turn.ToolContent("t", item); err != nil {
				t.Error(err)
			}
			if err := turn.CompactionChunk("c", block); err != nil {
				t.Error(err)
			}
		}
		if err := turn.Compaction("c", "completed", ""); err != nil {
			t.Error(err)
		}
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, c, cwd)
	_, first := submit(t, c, "input", id, "go", "")
	live := append(first, awaitState(t, c, id, cwd, "idle", "end_turn")...)
	replay := sessionRequest(t, c, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	for _, tc := range []struct {
		name   string
		frames []acptest.Response
	}{{"live", live}, {"replay", replay}} {
		var tools, summary int
		var toolReset, summaryReset bool
		for _, r := range tc.frames {
			if r.Method != "session/update" {
				continue
			}
			if len(r.Params) >= (1<<20)-64 {
				t.Fatalf("%s update was %d bytes", tc.name, len(r.Params))
			}
			var p struct {
				Update struct {
					SessionUpdate    string
					Content, Summary json.RawMessage
				}
			}
			r.ParamsInto(t, &p)
			u := p.Update
			switch u.SessionUpdate {
			case "tool_call_update":
				if string(u.Content) == "[]" {
					tools = 0
					toolReset = true
				}
			case "compaction_update":
				if string(u.Summary) == "[]" {
					summary = 0
					summaryReset = true
				}
			case "tool_call_content_chunk":
				tools++
			case "compaction_summary_chunk":
				summary++
			}
		}
		if tools != 16 || summary != 16 || tc.name == "replay" && (!toolReset || !summaryReset) {
			t.Fatalf("%s tool=%d summary=%d resets %v/%v", tc.name, tools, summary, toolReset, summaryReset)
		}
	}
}

func TestStreamedReplacementAndIndivisibleBlocks(t *testing.T) {
	text := strings.Repeat("x", 70000)
	block := func(text string) json.RawMessage {
		raw, _ := json.Marshal(map[string]string{"type": "text", "text": text})
		return raw
	}
	item := func(text string) json.RawMessage {
		raw, _ := json.Marshal(map[string]any{"type": "content", "content": block(text)})
		return raw
	}
	large := strings.Repeat("<", 180000)
	manager, err := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		if err := turn.ToolContent("bad", item(large)); err == nil {
			t.Error("oversized indivisible tool item accepted")
		}
		if err := turn.Compaction("c", "in_progress", ""); err != nil {
			t.Error(err)
		}
		if err := turn.CompactionChunk("c", block(large)); err == nil {
			t.Error("oversized compaction block accepted")
		}
		if err := turn.Compaction("c", "completed", ""); err != nil {
			t.Error(err)
		}
		items := make([]json.RawMessage, 16)
		for i := range items {
			items[i] = item(text)
		}
		if err := turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "t", Content: sdk.PatchSet(items)}); err != nil {
			t.Error(err)
		}
		raw, _ := json.Marshal(strings.Repeat("x", 560000))
		if err := turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "metadata", RawInput: sdk.PatchSet(json.RawMessage(raw))}); err != nil {
			t.Error(err)
		}
		if err := turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "metadata", RawOutput: sdk.PatchSet(json.RawMessage(raw))}); err == nil {
			t.Error("unsendable merged tool state retained")
		}
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, c, cwd)
	_, first := submit(t, c, "input", id, "go", "")
	live := append(first, awaitState(t, c, id, cwd, "idle", "end_turn")...)
	replay := sessionRequest(t, c, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	for _, frames := range [][]acptest.Response{live, replay} {
		var count int
		cleared := false
		for _, r := range frames {
			if r.Method != "session/update" {
				continue
			}
			if len(r.Params) >= (1<<20)-64 {
				t.Fatalf("oversized update with %d bytes", len(r.Params))
			}
			var event struct {
				Update struct {
					SessionUpdate, ToolCallID string
					Content                   json.RawMessage
				}
			}
			r.ParamsInto(t, &event)
			u := event.Update
			if u.ToolCallID == "bad" {
				t.Fatal("rejected item created an implicit tool")
			}
			if u.ToolCallID != "t" {
				continue
			}
			if u.SessionUpdate == "tool_call_update" && string(u.Content) == "[]" {
				cleared = true
			}
			if u.SessionUpdate == "tool_call_content_chunk" {
				if !cleared {
					t.Fatal("chunk before reset")
				}
				count++
			}
		}
		if count != 16 {
			t.Fatalf("got %d items", count)
		}
	}
}

// JSON escaping expands this value beyond the wire limit. Rejection must
// happen before an ID is published, a callback starts or a snapshot changes.
func TestOversizedUpdatesDoNotStartWorkOrPoisonReplay(t *testing.T) {
	large := strings.Repeat("<", 180000)
	var invoked atomic.Bool
	child := func(context.Context, *v2.Turn) error { invoked.Store(true); return nil }
	manager, err := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		if id, err := turn.Subagent(large, "check", child); err == nil || id != "" {
			t.Error("oversized child registered")
		}
		if id, err := turn.BackgroundSubagent(large, "check", child); err == nil || id != "" {
			t.Error("oversized background child registered")
		}
		if err := turn.MarkdownPlan("plan", "original", ""); err != nil {
			t.Error(err)
		}
		if err := turn.MarkdownPlan("plan", large, ""); err == nil {
			t.Error("oversized plan replaced the current plan")
		}
		if err := turn.Notice("warning", "Check", large); err == nil {
			t.Error("oversized notice accepted")
		}
		if err := turn.StartTerminal("bad", large, p.Cwd, nil); err == nil {
			t.Error("oversized terminal registered")
		}
		if err := turn.BackgroundTerminal("bad-bg", large, p.Cwd, func(context.Context, func([]byte) error) (*int64, *string) { invoked.Store(true); return nil, nil }); err == nil {
			t.Error("oversized background terminal started")
		}
		if err := turn.StartTerminal("ok", "check", p.Cwd, nil); err != nil {
			t.Error(err)
		}
		if err := turn.ExitTerminal("ok", nil, &large); err == nil {
			t.Error("oversized exit signal accepted")
		}
		if err := turn.ExitTerminal("ok", nil, nil); err != nil {
			t.Error(err)
		}
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, c, cwd)
	_, first := submit(t, c, "input", id, "go", "")
	live := append(first, awaitState(t, c, id, cwd, "idle", "end_turn")...)
	replay := sessionRequest(t, c, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	if invoked.Load() {
		t.Fatal("rejected child or terminal callback ran")
	}
	for _, frames := range [][]acptest.Response{live, replay} {
		var original bool
		for _, r := range frames {
			if len(r.Params) >= acp.MaxMessageBytes-64 {
				t.Fatal("oversized update")
			}
			if r.Method != "session/update" {
				continue
			}
			var p struct {
				Update struct {
					SessionUpdate, TerminalID string
					Plan                      struct{ Content string }
				}
			}
			r.ParamsInto(t, &p)
			switch p.Update.SessionUpdate {
			case "subagent_update", "session_message", "notice":
				t.Fatalf("unexpected %s", p.Update.SessionUpdate)
			case "terminal_update":
				if p.Update.TerminalID != "ok" {
					t.Fatalf("retained terminal %s", p.Update.TerminalID)
				}
			case "plan_update":
				original = p.Update.Plan.Content == "original"
			}
		}
		if !original {
			t.Fatal("lost original plan")
		}
	}
}
