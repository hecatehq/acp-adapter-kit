package v2_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
	"github.com/hecatehq/acp-adapter-kit/acptest"
)

func sessionClient(t *testing.T, manager *v2.SessionManager, opts ...acptest.LiveClientOption) *acptest.LiveClient {
	t.Helper()
	client := acptest.NewLiveClient(t, acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{
		2: func() *acp.Server {
			return manager.NewImplementation(v2.Implementation{Name: "fixture", Version: "test"})
		},
	}), opts...)
	sessionRequest(t, client, "init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]any{"name": "client", "version": "test"}})
	return client
}

func sessionRequest(t *testing.T, client *acptest.LiveClient, id, method string, params any) []acptest.Response {
	t.Helper()
	replies := client.Request(id, method, params, 3*time.Second)
	if len(replies) == 0 || replies[len(replies)-1].Error != nil {
		t.Fatalf("%s replies = %#v", method, replies)
	}
	return replies
}

func newSession(t *testing.T, client *acptest.LiveClient, cwd string) string {
	t.Helper()
	replies := sessionRequest(t, client, "new", "session/new", map[string]any{"cwd": cwd})
	var result struct {
		SessionID string `json:"sessionId"`
	}
	replies[len(replies)-1].ResultInto(t, &result)
	if result.SessionID == "" {
		t.Fatal("empty session ID")
	}
	return result.SessionID
}

func TestPromptAcknowledgesInsertionBeforeForegroundCompletion(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var runContext context.Context
	manager, err := v2.NewSessionManager(func(ctx context.Context, prompt v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		runContext = ctx
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return "", nil
		}
		if err := turn.Text("answer"); err != nil {
			return "", &acp.RPCError{Code: -32000, Message: err.Error()}
		}
		return "end_turn", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	sessionID := newSession(t, client, cwd)
	replies := sessionRequest(t, client, "prompt", "session/prompt", map[string]any{"sessionId": sessionID, "prompt": []any{map[string]any{"type": "text", "text": "hello"}}})
	var accepted struct {
		MessageID string `json:"messageId"`
	}
	replies[len(replies)-1].ResultInto(t, &accepted)
	if accepted.MessageID == "" {
		t.Fatal("prompt was not accepted")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("foreground handler did not start")
	}
	for _, reply := range replies {
		if reply.Method == "session/update" {
			var params struct {
				Update struct {
					State string `json:"state"`
				} `json:"update"`
			}
			if err := json.Unmarshal(reply.Params, &params); err != nil {
				t.Fatal(err)
			}
			if params.Update.State == "idle" {
				t.Fatal("reported completion before handler returned")
			}
		}
	}
	client.Notify("$/cancel_request", map[string]any{"requestId": "prompt"})
	sessionRequest(t, client, "barrier", "session/list", map[string]any{})
	if runContext.Err() != nil {
		t.Fatal("request completion/cancellation stopped accepted foreground work")
	}
	close(release)
	awaitState(t, client, sessionID, cwd, "idle", "end_turn")
	sessionRequest(t, client, "close", "session/close", map[string]any{"sessionId": sessionID})
}

func TestSessionSetupRejectsRelativeCWD(t *testing.T) {
	manager, err := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager)
	replies := client.Request("bad", "session/new", map[string]any{"cwd": "relative"}, time.Second)
	if replies[len(replies)-1].Error == nil || replies[len(replies)-1].Error.Code != -32602 {
		t.Fatalf("relative cwd = %#v", replies)
	}
}

type observedUpdate struct {
	SessionID string `json:"sessionId"`
	Update    struct {
		Kind       string          `json:"sessionUpdate"`
		MessageID  string          `json:"messageId"`
		Content    json.RawMessage `json:"content"`
		State      string          `json:"state"`
		StopReason string          `json:"stopReason"`
		Error      *acp.RPCError   `json:"error"`
	} `json:"update"`
}

func updates(t *testing.T, replies []acptest.Response) []observedUpdate {
	t.Helper()
	var result []observedUpdate
	for _, reply := range replies {
		if reply.Method != "session/update" {
			continue
		}
		var update observedUpdate
		var header struct {
			SessionID string
			Update    struct {
				Kind string `json:"sessionUpdate"`
			}
		}
		if err := json.Unmarshal(reply.Params, &header); err != nil {
			t.Fatal(err)
		}
		// Child associations mirror a nested state object rather than a string.
		if header.Update.Kind == "subagent_update" {
			update.SessionID = header.SessionID
			update.Update.Kind = header.Update.Kind
			result = append(result, update)
			continue
		}
		if err := json.Unmarshal(reply.Params, &update); err != nil {
			t.Fatal(err)
		}
		result = append(result, update)
	}
	return result
}

func awaitState(t *testing.T, client *acptest.LiveClient, sessionID, cwd, state, reason string) []acptest.Response {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var all []acptest.Response
	for i := 0; time.Now().Before(deadline); i++ {
		replies := sessionRequest(t, client, fmt.Sprintf("state-%d", i), "session/resume", map[string]any{"sessionId": sessionID, "cwd": cwd})
		all = append(all, replies...)
		observed := updates(t, replies)
		for j := len(observed) - 1; j >= 0; j-- {
			current := observed[j]
			if current.SessionID == sessionID && current.Update.Kind == "state_update" {
				if current.Update.State == state && current.Update.StopReason == reason {
					return all
				}
				break
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("did not reach %s(%s)", state, reason)
	return nil
}

func submit(t *testing.T, client *acptest.LiveClient, id, sessionID, text, key string) (string, []acptest.Response) {
	t.Helper()
	params := map[string]any{"sessionId": sessionID, "prompt": []any{map[string]any{"type": "text", "text": text}}}
	if key != "" {
		params["idempotencyKey"] = key
	}
	replies := sessionRequest(t, client, id, "session/prompt", params)
	var response struct {
		MessageID string `json:"messageId"`
	}
	replies[len(replies)-1].ResultInto(t, &response)
	if response.MessageID == "" {
		t.Fatal("empty accepted message ID")
	}
	return response.MessageID, replies
}

func TestPromptCompletionAndReplaySnapshots(t *testing.T) {
	manager, err := v2.NewSessionManager(func(ctx context.Context, prompt v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		if err := turn.Text("one"); err != nil {
			return "", &acp.RPCError{Code: -32000, Message: err.Error()}
		}
		_ = turn.Text("two")
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	userID, _ := submit(t, client, "prompt", id, "hello", "")
	awaitState(t, client, id, cwd, "idle", "end_turn")
	sessionRequest(t, client, "close", "session/close", map[string]any{"sessionId": id})
	replay := sessionRequest(t, client, "resume", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]any{"type": "start"}})
	observed := updates(t, replay)
	if len(observed) != 5 {
		t.Fatalf("replay updates = %#v", observed)
	}
	if observed[0].Update.Kind != "user_message" || observed[0].Update.MessageID != userID {
		t.Fatal("user insertion ID changed on replay")
	}
	if observed[1].Update.Kind != "agent_message" || !strings.Contains(string(observed[1].Update.Content), "onetwo") {
		t.Fatalf("agent snapshot = %#v", observed[1])
	}
	if observed[2].Update.Kind != "replay_complete" || observed[3].Update.Kind != "session_info_update" || observed[4].Update.Kind != "state_update" || observed[4].Update.State != "idle" {
		t.Fatal("replay/current-state order is wrong")
	}
	noReplay := sessionRequest(t, client, "resume-again", "session/resume", map[string]any{"sessionId": id, "cwd": cwd})
	if got := updates(t, noReplay); len(got) != 2 || got[0].Update.Kind != "session_info_update" || got[1].Update.Kind != "state_update" {
		t.Fatalf("unrequested history = %#v", got)
	}
}

func TestPromptIdempotencySurvivesReconnectWithoutEchoingKeys(t *testing.T) {
	var calls atomic.Int32
	manager, err := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { calls.Add(1); return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	var sessionID, messageID string
	key := "private-insertion-key"
	observe := acptest.WithLiveResponseHandler(func(_ *acptest.LiveClient, reply acptest.Response) {
		if reply.Method == "session/update" && strings.Contains(string(reply.Params), key) {
			t.Error("insertion key leaked into update")
		}
	})
	t.Run("first connection", func(t *testing.T) {
		client := sessionClient(t, manager, observe)
		sessionID = newSession(t, client, cwd)
		messageID, _ = submit(t, client, "first", sessionID, "hello", key)
		awaitState(t, client, sessionID, cwd, "idle", "end_turn")
		duplicate, _ := submit(t, client, "retry", sessionID, "hello", key)
		if duplicate != messageID {
			t.Fatal("retry inserted another message")
		}
	})
	client := sessionClient(t, manager, observe)
	sessionRequest(t, client, "resume", "session/resume", map[string]any{"sessionId": sessionID, "cwd": cwd, "replayFrom": map[string]any{"type": "start"}})
	duplicate, _ := submit(t, client, "reconnected-retry", sessionID, "hello", key)
	if duplicate != messageID || calls.Load() != 1 {
		t.Fatalf("retry after reconnect = %s, executions = %d", duplicate, calls.Load())
	}
}

func TestForegroundFailureRemainsSuccessfulInsertion(t *testing.T) {
	manager, err := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) {
		return "", &acp.RPCError{Code: -32000, Message: "fixture failure"}
	})
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	accepted, _ := submit(t, client, "prompt", id, "hello", "")
	if accepted == "" {
		t.Fatal("missing insertion")
	}
	observed := updates(t, awaitState(t, client, id, cwd, "idle", "error"))
	last := observed[len(observed)-1]
	if last.Update.Error == nil || last.Update.Error.Code != -32000 {
		t.Fatalf("failure details = %#v", last)
	}
}

func TestCancellationDropsEarlierWorkAndStartsLaterInputAfterIdle(t *testing.T) {
	firstStarted := make(chan struct{})
	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseCleanup) })
	defer release()
	var calls atomic.Int32
	var lateAccepted atomic.Bool
	var observed []observedUpdate
	manager, err := v2.NewSessionManager(func(ctx context.Context, prompt v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		if calls.Add(1) == 1 {
			close(firstStarted)
			<-ctx.Done()
			close(cleanupStarted)
			<-releaseCleanup
			if err := turn.Text("late"); err == nil {
				lateAccepted.Store(true)
				return "", &acp.RPCError{Code: -32603, Message: "post-cancel output was accepted"}
			}
			return "", &acp.RPCError{Code: -32000, Message: "cleanup failure"}
		}
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager, acptest.WithLiveResponseHandler(func(_ *acptest.LiveClient, reply acptest.Response) {
		observed = append(observed, updates(t, []acptest.Response{reply})...)
	}))
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	submit(t, client, "first", id, "A", "")
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	submit(t, client, "earlier", id, "B", "")
	client.Notify("session/cancel", map[string]any{"sessionId": id})
	submit(t, client, "later", id, "C", "")
	select {
	case <-cleanupStarted:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not reach handler")
	}
	if calls.Load() != 1 {
		t.Fatal("later work began before cleanup")
	}
	release()
	awaitState(t, client, id, cwd, "idle", "end_turn")
	if lateAccepted.Load() {
		t.Fatal("post-cancel output was accepted")
	}
	if calls.Load() != 2 {
		t.Fatalf("executed %d jobs, want first and later input", calls.Load())
	}
	cancelledIndex := -1
	nextRunning := -1
	for i, event := range observed {
		if event.Update.StopReason == "cancelled" {
			cancelledIndex = i
		}
		if cancelledIndex >= 0 && event.Update.State == "running" {
			nextRunning = i
			break
		}
	}
	if cancelledIndex < 0 || nextRunning <= cancelledIndex {
		t.Fatalf("missing cancellation boundary: %#v", observed)
	}
}

func TestCloseWaitsForCleanupAndPreventsLateOutput(t *testing.T) {
	started := make(chan struct{})
	cleanupStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseCleanup) })
	defer release()
	var saved *v2.Turn
	manager, err := v2.NewSessionManager(func(ctx context.Context, _ v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		saved = turn
		close(started)
		<-ctx.Done()
		close(cleanupStarted)
		<-releaseCleanup
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager)
	id := newSession(t, client, t.TempDir())
	submit(t, client, "prompt", id, "hello", "")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	client.Write(map[string]any{"jsonrpc": "2.0", "id": "close", "method": "session/close", "params": map[string]any{"sessionId": id}})
	select {
	case <-cleanupStarted:
	case <-time.After(time.Second):
		t.Fatal("close did not cancel foreground")
	}
	client.AssertNoLateResponse("close", 20*time.Millisecond)
	release()
	replies := client.CollectUntilResponse("close", time.Second)
	var idle bool
	for _, event := range updates(t, replies) {
		idle = idle || (event.Update.State == "idle" && event.Update.StopReason == "cancelled")
	}
	if !idle {
		t.Fatal("close response preceded final cancelled state")
	}
	if saved.Text("late") == nil {
		t.Fatal("closed turn accepted late output")
	}
	sessionRequest(t, client, "close-again", "session/close", map[string]any{"sessionId": id})
}

func TestSessionSetupAndActiveOwnership(t *testing.T) {
	manager, err := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	first := sessionClient(t, manager)
	id := newSession(t, first, cwd)
	second := sessionClient(t, manager)
	expectCode := func(client *acptest.LiveClient, requestID, method string, params any, code int) acptest.Response {
		replies := client.Request(requestID, method, params, time.Second)
		reply := replies[len(replies)-1]
		if reply.Error == nil || reply.Error.Code != code {
			t.Fatalf("%s = %#v, want %d", method, reply, code)
		}
		return reply
	}
	expectCode(second, "owned", "session/resume", map[string]any{"sessionId": id, "cwd": cwd}, -32602)
	unknown := expectCode(second, "inactive", "session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]string{"type": "text", "text": "hello"}}}, -32002)
	raw, _ := json.Marshal(unknown.Error.Data)
	if !strings.Contains(string(raw), id) {
		t.Fatalf("missing session ID error data: %s", raw)
	}
	sessionRequest(t, first, "close", "session/close", map[string]any{"sessionId": id})
	expectCode(second, "cwd", "session/resume", map[string]any{"sessionId": id, "cwd": t.TempDir()}, -32602)
	expectCode(second, "cursor", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "_unsupported"}}, -32602)
	sessionRequest(t, second, "resume", "session/resume", map[string]any{"sessionId": id, "cwd": cwd})
	sessionRequest(t, first, "foreign-close", "session/close", map[string]any{"sessionId": id})
	submit(t, second, "active", id, "still active", "")
	awaitState(t, second, id, cwd, "idle", "end_turn")

	for i, extra := range []map[string]any{
		{"mcpServers": []any{map[string]string{"type": "sse", "name": "unsupported"}}},
		{"systemPrompt": map[string]any{"mode": "override", "content": []any{}}},
		{"configOptions": []any{map[string]any{"configId": "future", "type": "future", "value": true}}},
	} {
		extra["cwd"] = cwd
		expectCode(second, fmt.Sprintf("bad-new-%d", i), "session/new", extra, -32602)
	}
	sessionRequest(t, second, "unknown-configs", "session/new", map[string]any{
		"cwd": cwd, "additionalDirectories": []string{"ignored-without-capability"},
		"configOptions": []any{
			map[string]any{"configId": "future", "type": "id", "value": "model"},
			map[string]any{"configId": "flag", "type": "boolean", "value": true},
		},
	})
	listed := sessionRequest(t, second, "list", "session/list", map[string]any{"cwd": cwd})
	var result struct {
		Sessions []v2.SessionInfo `json:"sessions"`
	}
	listed[len(listed)-1].ResultInto(t, &result)
	if len(result.Sessions) != 2 {
		t.Fatalf("failed setups changed session store: %#v", result)
	}
	expectCode(second, "bad-list", "session/list", map[string]any{"cursor": ""}, -32602)
}

func TestPromptValidationDoesNotConsumeInsertionKey(t *testing.T) {
	var calls atomic.Int32
	manager, err := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { calls.Add(1); return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	for i, prompt := range []any{
		[]any{}, nil, []any{map[string]string{"type": "image", "data": "x"}},
		[]any{map[string]string{"type": "resource_link", "uri": "file:///fixture"}},
		[]any{map[string]any{"type": "text", "text": nil}},
	} {
		replies := client.Request(fmt.Sprintf("invalid-%d", i), "session/prompt", map[string]any{"sessionId": id, "idempotencyKey": "same", "prompt": prompt}, time.Second)
		if reply := replies[len(replies)-1]; reply.Error == nil || reply.Error.Code != -32602 {
			t.Fatalf("invalid prompt = %#v", reply)
		}
	}
	for i, key := range []any{"", true, strings.Repeat("x", 256)} {
		replies := client.Request(fmt.Sprintf("key-%d", i), "session/prompt", map[string]any{
			"sessionId": id, "idempotencyKey": key, "prompt": []any{map[string]string{"type": "text", "text": "valid"}},
		}, time.Second)
		if reply := replies[len(replies)-1]; reply.Error == nil || reply.Error.Code != -32602 {
			t.Fatalf("invalid key = %#v", reply)
		}
	}
	messageID, _ := submit(t, client, "valid", id, "hello", "same")
	duplicate, _ := submit(t, client, "duplicate", id, "changed input", "same")
	if messageID != duplicate {
		t.Fatal("recorded key was reused for another insertion")
	}
	awaitState(t, client, id, cwd, "idle", "end_turn")
	if calls.Load() != 1 {
		t.Fatalf("executed %d invalid/duplicate prompts", calls.Load())
	}
	replay := sessionRequest(t, client, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	messages := 0
	for _, event := range updates(t, replay) {
		if event.Update.Kind == "user_message" {
			messages++
		}
	}
	if messages != 1 {
		t.Fatalf("retained %d user messages", messages)
	}
}

func TestWaitingStateAndPanicFailure(t *testing.T) {
	releaseWork := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseWork) })
	defer release()
	manager, err := v2.NewSessionManager(func(ctx context.Context, _ v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		if err := turn.SetState("requires_action"); err != nil {
			return "", nil
		}
		select {
		case <-releaseWork:
		case <-ctx.Done():
			return "", nil
		}
		if err := turn.SetState("running"); err != nil {
			return "", nil
		}
		panic("private implementation details")
	})
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	submit(t, client, "prompt", id, "hello", "")
	awaitState(t, client, id, cwd, "requires_action", "")
	release()
	replies := awaitState(t, client, id, cwd, "idle", "error")
	for _, reply := range replies {
		raw, _ := json.Marshal(reply)
		if strings.Contains(string(raw), "private implementation details") {
			t.Fatal("panic details leaked")
		}
	}
}

func TestDisconnectDrainsForegroundWorkAndAllowsResume(t *testing.T) {
	started := make(chan struct{})
	cleaned := make(chan struct{})
	manager, err := v2.NewSessionManager(func(ctx context.Context, _ v2.Prompt, _ *v2.Turn) (string, *acp.RPCError) {
		close(started)
		<-ctx.Done()
		close(cleaned)
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	var id string
	t.Run("connection", func(t *testing.T) {
		client := sessionClient(t, manager)
		id = newSession(t, client, cwd)
		submit(t, client, "prompt", id, "hello", "")
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("handler did not start")
		}
	})
	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("disconnect did not drain foreground work")
	}
	client := sessionClient(t, manager)
	replies := sessionRequest(t, client, "resume", "session/resume", map[string]any{"sessionId": id, "cwd": cwd})
	observed := updates(t, replies)
	if len(observed) != 2 || observed[0].Update.Kind != "session_info_update" || observed[1].Update.StopReason != "cancelled" {
		t.Fatalf("resumed activity = %#v", observed)
	}
}

func TestPromptContentIsIsolatedFromRetainedHistory(t *testing.T) {
	manager, err := v2.NewSessionManager(func(_ context.Context, prompt v2.Prompt, _ *v2.Turn) (string, *acp.RPCError) {
		prompt.Content[0][0] = 'x'
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	submit(t, client, "prompt", id, "original", "")
	awaitState(t, client, id, cwd, "idle", "end_turn")
	replay := sessionRequest(t, client, "replay", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	observed := updates(t, replay)
	if observed[0].Update.Kind != "user_message" || !strings.Contains(string(observed[0].Update.Content), "original") {
		t.Fatal("backend mutation corrupted retained history")
	}
}

func TestSessionCancelRejectsEarlierPromptBeforeInsertion(t *testing.T) {
	var calls atomic.Int32
	manager, err := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { calls.Add(1); return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	blocked := make(chan struct{})
	releaseBlock := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseBlock) })
	defer release()
	received := make(chan struct{})
	factory := func() *acp.Server {
		implementation := manager.NewImplementation(v2.Implementation{Name: "fixture", Version: "test"})
		acp.WithMethod("_block", func(*acp.MethodContext, json.RawMessage) (any, *acp.RPCError) {
			close(blocked)
			<-releaseBlock
			return struct{}{}, nil
		})(implementation)
		acp.WithNotification("_received", func(json.RawMessage) error { close(received); return nil })(implementation)
		return implementation
	}
	client := acptest.NewLiveClient(t, acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{2: factory}))
	sessionRequest(t, client, "init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "client", "version": "test"}})
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	client.Write(map[string]any{"jsonrpc": "2.0", "id": "block", "method": "_block"})
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("queue did not block")
	}
	client.Write(map[string]any{"jsonrpc": "2.0", "id": "earlier", "method": "session/prompt", "params": map[string]any{
		"sessionId": id, "idempotencyKey": "retry-after-cancel", "prompt": []any{map[string]string{"type": "text", "text": "earlier"}},
	}})
	client.Notify("session/cancel", map[string]any{"sessionId": id})
	client.Notify("_received", nil)
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not bypass the method queue")
	}
	release()
	replies := client.CollectUntilResponse("earlier", time.Second)
	reply := replies[len(replies)-1]
	if reply.Error == nil || reply.Error.Code != -32800 {
		t.Fatalf("uninserted prompt = %#v", reply)
	}
	for _, event := range updates(t, replies) {
		if event.Update.Kind == "user_message" {
			t.Fatal("cancelled prompt was inserted")
		}
	}
	submit(t, client, "later", id, "later", "retry-after-cancel")
	awaitState(t, client, id, cwd, "idle", "end_turn")
	if calls.Load() != 1 {
		t.Fatalf("executed %d prompts, want later input only", calls.Load())
	}
}

func TestCloseRejectsPromptQueuedBeforeInsertion(t *testing.T) {
	var calls atomic.Int32
	manager, err := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { calls.Add(1); return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	blocked := make(chan struct{})
	releaseBlock := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseBlock) })
	defer release()
	received := make(chan struct{})
	factory := func() *acp.Server {
		implementation := manager.NewImplementation(v2.Implementation{Name: "fixture", Version: "test"})
		acp.WithMethod("_block", func(*acp.MethodContext, json.RawMessage) (any, *acp.RPCError) {
			close(blocked)
			<-releaseBlock
			return struct{}{}, nil
		})(implementation)
		acp.WithNotification("_received", func(json.RawMessage) error { close(received); return nil })(implementation)
		return implementation
	}
	client := acptest.NewLiveClient(t, acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{2: factory}))
	sessionRequest(t, client, "init", "initialize", map[string]any{"protocolVersion": 2, "info": map[string]string{"name": "client", "version": "test"}})
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	client.Write(map[string]any{"jsonrpc": "2.0", "id": "block", "method": "_block"})
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("queue did not block")
	}
	client.Write(map[string]any{"jsonrpc": "2.0", "id": "prompt", "method": "session/prompt", "params": map[string]any{
		"sessionId": id, "idempotencyKey": "reusable", "prompt": []any{map[string]string{"type": "text", "text": "old"}},
	}})
	client.Write(map[string]any{"jsonrpc": "2.0", "id": "close", "method": "session/close", "params": map[string]any{"sessionId": id}})
	client.Notify("_received", nil)
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("close did not reach receipt hook")
	}
	release()
	replies := client.CollectUntilResponse("prompt", time.Second)
	if reply := replies[len(replies)-1]; reply.Error == nil || reply.Error.Code != -32800 {
		t.Fatalf("queued prompt = %#v", reply)
	}
	closed := client.CollectUntilResponse("close", time.Second)
	if closed[len(closed)-1].Error != nil {
		t.Fatal(closed[len(closed)-1].Error)
	}
	if calls.Load() != 0 {
		t.Fatal("close allowed queued prompt execution")
	}
	sessionRequest(t, client, "resume", "session/resume", map[string]any{"sessionId": id, "cwd": cwd})
	submit(t, client, "retry", id, "new", "reusable")
	awaitState(t, client, id, cwd, "idle", "end_turn")
	if calls.Load() != 1 {
		t.Fatal("cancelled insertion key was retained")
	}
}

func TestResumeDuringStreamingReplacesSnapshotBeforeLaterChunks(t *testing.T) {
	firstWritten := make(chan struct{})
	releaseStream := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseStream) })
	defer release()
	manager, err := v2.NewSessionManager(func(ctx context.Context, _ v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		if err := turn.Text("one"); err != nil {
			return "", nil
		}
		close(firstWritten)
		select {
		case <-releaseStream:
		case <-ctx.Done():
			return "", nil
		}
		_ = turn.Text("two")
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	submit(t, client, "prompt", id, "hello", "")
	select {
	case <-firstWritten:
	case <-time.After(time.Second):
		t.Fatal("stream did not begin")
	}
	replies := sessionRequest(t, client, "during", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	var messageID string
	replayComplete := false
	for _, event := range updates(t, replies) {
		switch event.Update.Kind {
		case "agent_message":
			messageID = event.Update.MessageID
			if !strings.Contains(string(event.Update.Content), `"text":"one"`) {
				t.Fatalf("partial snapshot = %s", event.Update.Content)
			}
		case "replay_complete":
			replayComplete = true
		case "state_update":
			if replayComplete && event.Update.State != "running" {
				t.Fatal("resume reset active work")
			}
		}
	}
	if messageID == "" || !replayComplete {
		t.Fatal("incomplete streaming replay")
	}
	release()
	awaitState(t, client, id, cwd, "idle", "end_turn")
	complete := sessionRequest(t, client, "complete", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	for _, event := range updates(t, complete) {
		if event.Update.Kind == "agent_message" && (event.Update.MessageID != messageID || !strings.Contains(string(event.Update.Content), `"text":"onetwo"`)) {
			t.Fatal("stream/replay identity or content diverged")
		}
	}
}

func TestInsertionKeysAreScopedToSessionAndUnkeyedMessagesAreDistinct(t *testing.T) {
	manager, err := v2.NewSessionManager(func(context.Context, v2.Prompt, *v2.Turn) (string, *acp.RPCError) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	client := sessionClient(t, manager)
	cwd := t.TempDir()
	first := newSession(t, client, cwd)
	second := newSession(t, client, cwd)
	a, _ := submit(t, client, "a", first, "same input", "same-key")
	b, _ := submit(t, client, "b", second, "same input", "same-key")
	c, _ := submit(t, client, "c", first, "same input", "")
	d, _ := submit(t, client, "d", first, "same input", "")
	ids := map[string]bool{}
	for _, id := range []string{a, b, c, d} {
		if ids[id] {
			t.Fatal("distinct insertion reused a message ID")
		}
		ids[id] = true
	}
	awaitState(t, client, first, cwd, "idle", "end_turn")
	awaitState(t, client, second, cwd, "idle", "end_turn")
}

func TestSessionManagerRequiresPromptHandler(t *testing.T) {
	if manager, err := v2.NewSessionManager(nil); err == nil || manager != nil {
		t.Fatal("manager accepted a nil prompt handler")
	}
}

func TestHandlerReportsOperatorCancellationAndNextPromptSurvives(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	manager, err := v2.NewSessionManager(func(ctx context.Context, _ v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		if calls.Add(1) == 1 {
			if err := turn.ToolCall(v2.ToolCallUpdate{ToolCallID: "work"}); err != nil {
				panic(err)
			}
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			// The user stopped this operation in the underlying runtime.
			return "cancelled", nil
		}
		_ = turn.Text("still active")
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var observed []observedUpdate
	client := sessionClient(t, manager, acptest.WithLiveResponseHandler(func(_ *acptest.LiveClient, r acptest.Response) {
		observed = append(observed, updates(t, []acptest.Response{r})...)
	}))
	cwd := t.TempDir()
	id := newSession(t, client, cwd)
	submit(t, client, "first", id, "one", "")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	submit(t, client, "second", id, "two", "")
	resume()
	awaitState(t, client, id, cwd, "idle", "end_turn")
	stopped := false
	for _, event := range observed {
		stopped = stopped || event.Update.StopReason == "cancelled"
	}
	if !stopped || calls.Load() != 2 {
		t.Fatalf("operator cancellation missing or lost input: stopped=%t calls=%d", stopped, calls.Load())
	}
	replay := sessionRequest(t, client, "history", "session/resume", map[string]any{"sessionId": id, "cwd": cwd, "replayFrom": map[string]string{"type": "start"}})
	for _, r := range replay {
		if strings.Contains(string(r.Params), `"status":"cancelled"`) {
			return
		}
	}
	t.Fatal("unfinished tool did not settle as cancelled")
}
