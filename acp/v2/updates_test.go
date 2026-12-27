package v2_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
)

func TestLongMessagesReplayWithResetAndBoundedChunks(t *testing.T) {
	text := strings.Repeat("✓<&", 40000)
	m, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		if err := turn.Text(text); err != nil {
			t.Error(err)
		}
		return "", nil
	})
	c := sessionClient(t, m)
	cwd := t.TempDir()
	id := newSession(t, c, cwd)
	submit(t, c, "run", id, "go", "")
	awaitState(t, c, id, cwd, "idle", "end_turn")
	r := sessionRequest(t, c, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	var full strings.Builder
	reset := false
	for _, u := range updates(t, r) {
		if u.Update.Kind == "agent_message" && string(u.Update.Content) == "[]" {
			reset = true
		}
		if u.Update.Kind == "agent_message_chunk" {
			if !reset || len(u.Update.Content) >= 1<<20 {
				t.Fatal("unbounded chunk or no reset")
			}
			var block struct{ Text string }
			if json.Unmarshal(u.Update.Content, &block) != nil {
				t.Fatal("invalid chunk")
			}
			full.WriteString(block.Text)
		}
	}
	if full.String() != text {
		t.Fatal("replay changed text")
	}
}

func TestTimelineReplaysSnapshotsWithoutOldCountersAndNotices(t *testing.T) {
	m, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		must := func(err error) {
			if err != nil {
				t.Error(err)
			}
		}
		must(turn.Thought("step", "checking "))
		must(turn.Thought("step", "files"))
		must(turn.MarkdownPlan("draft", "remove me", ""))
		must(turn.RemovePlan("draft"))
		must(turn.MarkdownPlan("work", "earlier", ""))
		must(turn.Plan("work", []v2.PlanEntry{{Content: "Build", Priority: "medium", Status: "completed"}}))
		must(turn.Notice("info", "live only", ""))
		must(turn.Usage(2, 10))
		must(turn.Usage(4, 10))
		must(turn.Compaction("compact", "in_progress", ""))
		must(turn.CompactionChunk("compact", json.RawMessage(`{"type":"text","text":"summary"}`)))
		must(turn.Compaction("compact", "completed", ""))
		return "", nil
	})
	c := sessionClient(t, m)
	cwd := t.TempDir()
	id := newSession(t, c, cwd)
	submit(t, c, "run", id, "go", "")
	awaitState(t, c, id, cwd, "idle", "end_turn")
	r := sessionRequest(t, c, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	var all strings.Builder
	for _, u := range r {
		all.Write(u.Params)
	}
	text := all.String()
	for _, want := range []string{"checking files", "agent_thought", "Build", "summary", `"used":4`, "replay_complete"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s: %s", want, text)
		}
	}
	for _, old := range []string{"remove me", "earlier", "live only", `"used":2`, "in_progress"} {
		if strings.Contains(text, old) {
			t.Fatalf("stale %s: %s", old, text)
		}
	}
	if strings.Index(text, "replay_complete") > strings.Index(text, "usage_update") {
		t.Fatal("usage in history")
	}
}
