package v2_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
	"github.com/hecatehq/acp-adapter-kit/acptest"
)

func TestElicitationIsBoundToClientCapabilitiesAndScope(t *testing.T) {
	results := make(chan v2.ElicitationResult, 4)
	auth := &v2.Authentication{Methods: []v2.AuthMethod{{MethodID: "sign", Name: "Sign in"}}, LoginWithInteraction: func(ctx context.Context, id string, ask v2.ElicitFunc) error {
		result, err := ask(v2.Elicitation{Message: "Sign in", URL: "https://example.test/authorize", Wait: func(ctx context.Context) error { return nil }})
		results <- result
		return err
	}, Logout: func(context.Context) error { return nil }}
	m, err := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		reply, _ := turn.Elicit(v2.Elicitation{Message: "Choose", RequestedSchema: json.RawMessage(`{"type":"object","properties":{"label":{"type":"string","enum":["yes","no"]}},"required":["label"]}`)})
		results <- reply
		return "", nil
	}, v2.SessionOptions{Auth: auth})
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	none := sessionClient(t, m)
	id := newSession(t, none, cwd)
	submit(t, none, "missing", id, "go", "")
	awaitState(t, none, id, cwd, "idle", "end_turn")
	if (<-results).Action != "cancel" {
		t.Fatal("unadvertised mode")
	}
	var elicitationID string
	answer := `{"action":"accept","content":{"label":"yes"}}`
	c := sessionClient(t, m, acptest.WithLiveResponseHandler(func(c *acptest.LiveClient, r acptest.Response) {
		if r.Method != "elicitation/create" {
			return
		}
		var p struct {
			Mode, SessionID, ElicitationID string
			RequestID                      json.RawMessage
		}
		_ = json.Unmarshal(r.Params, &p)
		if p.Mode == "url" {
			if p.SessionID != "" || string(p.RequestID) != `"login"` || p.ElicitationID == "" {
				t.Error("wrong request scope")
			}
			elicitationID = p.ElicitationID
		} else if p.SessionID == "" || p.RequestID != nil {
			t.Error("wrong session scope")
		}
		c.Write(json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, r.ID, answer)))
	}))
	sessionRequest(t, c, "hello", "initialize", json.RawMessage(`{"protocolVersion":2,"info":{"name":"client","version":"1"},"capabilities":{"elicitation":{"url":{},"form":{}}}}`))
	login := sessionRequest(t, c, "login", "auth/login", map[string]string{"methodId": "sign"})
	if (<-results).Action != "accept" || len(login) < 3 || login[len(login)-2].Method != "elicitation/complete" || !strings.Contains(string(login[len(login)-2].Params), elicitationID) {
		t.Fatal("completion not bound to login")
	}
	id = newSession(t, c, cwd)
	for i, tc := range []struct{ reply, want string }{
		{answer, "accept"}, {`{"action":"accept","content":{"label":"nope"}}`, "cancel"}, {`{"action":"future"}`, "cancel"},
	} {
		answer = tc.reply
		submit(t, c, fmt.Sprint(i), id, "go", "")
		awaitState(t, c, id, cwd, "idle", "end_turn")
		select {
		case result := <-results:
			if result.Action != tc.want {
				t.Fatal(result)
			}
		case <-time.After(time.Second):
			t.Fatal("no form response")
		}
	}
}

func TestElicitationCloseAbandonsQuestion(t *testing.T) {
	m, _ := v2.NewSessionManager(func(ctx context.Context, p v2.Prompt, turn *v2.Turn) (string, *acp.RPCError) {
		result, _ := turn.Elicit(v2.Elicitation{Message: "Choose", RequestedSchema: json.RawMessage(`{"type":"object","properties":{}}`)})
		if result.Action != "cancel" {
			t.Error("late answer accepted")
		}
		return "", nil
	})
	c := sessionClient(t, m)
	sessionRequest(t, c, "hello", "initialize", json.RawMessage(`{"protocolVersion":2,"info":{"name":"client","version":"1"},"capabilities":{"elicitation":{"form":{}}}}`))
	cwd := t.TempDir()
	id := newSession(t, c, cwd)
	submit(t, c, "run", id, "go", "")
	awaitState(t, c, id, cwd, "requires_action", "")
	replies := sessionRequest(t, c, "stop", "session/close", map[string]any{"sessionId": id})
	for _, reply := range replies {
		if reply.Method == "$/cancel_request" {
			return
		}
	}
	t.Fatal("no cancellation")
}
