package acp_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
	"github.com/hecatehq/acp-adapter-kit/acptest"
)

func routedRequest(t *testing.T, client *acptest.LiveClient, id, method string, params any) acptest.Response {
	t.Helper()
	replies := client.Request(id, method, params, 2*time.Second)
	for _, reply := range replies {
		if acptest.ResponseIDEquals(reply.ID, id) {
			return reply
		}
	}
	t.Fatalf("no response for %s", id)
	return acptest.Response{}
}

func routerInitialize(version int, name string) map[string]any {
	return map[string]any{"protocolVersion": version, "info": map[string]any{"name": name, "version": "test"}}
}

func dualRouter() *acp.Server {
	return acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{
		1: func() *acp.Server {
			return acp.NewServer(acp.AdapterInfo{Name: "v1", Version: "test"}, acp.WithMethod("_inspect", func(_ *acp.MethodContext, _ json.RawMessage) (any, *acp.RPCError) { return "v1", nil }))
		},
		2: func() *acp.Server {
			name := ""
			return v2.NewImplementation(v2.Implementation{Name: "v2", Version: "test"}, func(req v2.InitializeRequest) (v2.InitializeOptions, *acp.RPCError) {
				if req.Info != nil {
					if req.Info.Name == "fail" {
						return v2.InitializeOptions{}, &acp.RPCError{Code: -32602, Message: "fixture rejection"}
					}
					name = req.Info.Name
				}
				return v2.InitializeOptions{}, nil
			}, acp.WithMethod("_inspect", func(_ *acp.MethodContext, _ json.RawMessage) (any, *acp.RPCError) { return name, nil }))
		},
	})
}

func TestProtocolRouterSelectsVersionShapes(t *testing.T) {
	for _, version := range []int{1, 2, 99} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			client := acptest.NewLiveClient(t, dualRouter())
			reply := routedRequest(t, client, "init", "initialize", routerInitialize(version, "client"))
			if reply.Error != nil {
				t.Fatal(reply.Error)
			}
			var result map[string]json.RawMessage
			if err := json.Unmarshal(reply.Result, &result); err != nil {
				t.Fatal(err)
			}
			selected := 1
			identity := "agentInfo"
			if version >= 2 {
				selected = 2
				identity = "info"
			}
			if string(result["protocolVersion"]) != fmt.Sprint(selected) || len(result[identity]) == 0 {
				t.Fatalf("wrong shape: %s", reply.Result)
			}
			if selected == 2 && (result["agentInfo"] != nil || result["agentCapabilities"] != nil) {
				t.Fatalf("v1 fields in v2 response: %s", reply.Result)
			}
		})
	}
}

func TestProtocolRouterFallbackAndMismatch(t *testing.T) {
	v1 := func() *acp.Server { return acp.NewServer(acp.AdapterInfo{Name: "v1"}) }
	client := acptest.NewLiveClient(t, acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{1: v1}))
	reply := routedRequest(t, client, "init", "initialize", routerInitialize(2, "client"))
	var result struct {
		Version int `json:"protocolVersion"`
	}
	reply.ResultInto(t, &result)
	if result.Version != 1 {
		t.Fatalf("fallback = %s", reply.Result)
	}
	onlyV2 := acptest.NewLiveClient(t, acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{2: func() *acp.Server { return v2.NewImplementation(v2.Implementation{Name: "v2", Version: "test"}, nil) }}))
	reply = routedRequest(t, onlyV2, "init", "initialize", map[string]any{"protocolVersion": 1})
	if reply.Error == nil || reply.Error.Code != -32022 {
		t.Fatalf("mismatch = %#v", reply)
	}
}

func TestProtocolRouterRepeatedInitialization(t *testing.T) {
	client := acptest.NewLiveClient(t, dualRouter())
	for _, item := range []struct {
		id      string
		version int
		name    string
		code    int
	}{
		{"first", 2, "first", 0}, {"bad", 2, "fail", -32602}, {"lower", 1, "legacy", 0}, {"again", 2, "latest", 0},
	} {
		reply := routedRequest(t, client, item.id, "initialize", routerInitialize(item.version, item.name))
		if item.code == 0 && reply.Error != nil {
			t.Fatal(reply.Error)
		}
		if item.code != 0 && (reply.Error == nil || reply.Error.Code != item.code) {
			t.Fatalf("failed repeat = %#v", reply)
		}
	}
	reply := routedRequest(t, client, "_inspect", "_inspect", nil)
	var name string
	reply.ResultInto(t, &name)
	if name != "latest" {
		t.Fatalf("latest identity = %q", name)
	}
	reply = routedRequest(t, client, "late", "initialize", routerInitialize(1, "late"))
	if reply.Error == nil || reply.Error.Code != -32600 {
		t.Fatalf("late initialize = %#v", reply)
	}
	reply = routedRequest(t, client, "still", "_inspect", nil)
	reply.ResultInto(t, &name)
	if name != "latest" {
		t.Fatalf("late init changed routing: %q", name)
	}
}

func TestProtocolRouterFailedRepeatPreservesSelection(t *testing.T) {
	client := acptest.NewLiveClient(t, dualRouter())
	routedRequest(t, client, "first", "initialize", routerInitialize(2, "original"))
	routedRequest(t, client, "failed", "initialize", routerInitialize(2, "fail"))
	reply := routedRequest(t, client, "_inspect", "_inspect", nil)
	var name string
	reply.ResultInto(t, &name)
	if name != "original" {
		t.Fatalf("failed init replaced state: %q", name)
	}
}

func TestProtocolRouterGatesRequestsAndNotificationsBeforeInitialize(t *testing.T) {
	var calls atomic.Int32
	router := acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{1: func() *acp.Server {
		return acp.NewServer(acp.AdapterInfo{Name: "v1"}, acp.WithNotification("notice", func(json.RawMessage) error { calls.Add(1); return nil }))
	}})
	client := acptest.NewLiveClient(t, router)
	client.Notify("notice", nil)
	reply := routedRequest(t, client, "early", "_inspect", nil)
	if reply.Error == nil || reply.Error.Code != -32600 {
		t.Fatalf("early request = %#v", reply)
	}
	if reply = routedRequest(t, client, "init", "initialize", routerInitialize(1, "client")); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	if calls.Load() != 0 {
		t.Fatal("pre-initialize notification reached handler")
	}
	client.Notify("notice", nil)
	routedRequest(t, client, "barrier", "_inspect", nil)
	if calls.Load() != 1 {
		t.Fatal("selected notification handler did not run")
	}
}

func TestProtocolRouterConnectionIsolation(t *testing.T) {
	router := dualRouter()
	for _, name := range []string{"first", "second", "third"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := acptest.NewLiveClient(t, router)
			routedRequest(t, client, "init", "initialize", routerInitialize(2, name))
			reply := routedRequest(t, client, "_inspect", "_inspect", nil)
			var got string
			reply.ResultInto(t, &got)
			if got != name {
				t.Fatalf("connection identity = %q, want %q", got, name)
			}
		})
	}
}

func TestProtocolRouterRejectsWrongImplementationVersion(t *testing.T) {
	router := acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{2: func() *acp.Server { return acp.NewServer(acp.AdapterInfo{Name: "v1"}) }})
	client := acptest.NewLiveClient(t, router)
	reply := routedRequest(t, client, "init", "initialize", routerInitialize(2, "client"))
	if reply.Error == nil || reply.Error.Code != -32603 {
		t.Fatalf("mismatched implementation = %#v", reply)
	}
	reply = routedRequest(t, client, "_inspect", "_inspect", nil)
	if reply.Error == nil || reply.Error.Code != -32600 {
		t.Fatalf("failed initialize opened connection = %#v", reply)
	}
}

func TestProtocolRouterPreservesMessageLimit(t *testing.T) {
	var output bytes.Buffer
	err := dualRouter().Serve(strings.NewReader(strings.Repeat("x", 1024*1024+1)), &output)
	if err == nil {
		t.Fatal("oversized message accepted")
	}
}

func TestProtocolRouterRejectsInvalidEnvelopes(t *testing.T) {
	for _, input := range []string{
		`{"jsonrpc":"2.0","id":null,"method":"initialize","params":{"protocolVersion":2}}`,
		`{"jsonrpc":"2.0","id":9007199254740992,"method":"initialize","params":{"protocolVersion":2}}`,
		`{"jsonrpc":"2.0","id":1.000000000000001,"method":"initialize","params":{"protocolVersion":2}}`,
		`{"jsonrpc":"2.0","id":{},"method":"initialize"}`,
		`{"jsonrpc":"2.0","id":1,"Method":"initialize"}`,
		`{"jsonrpc":"1.0","id":1,"method":"initialize"}`,
		`[{"jsonrpc":"2.0","id":1,"method":"initialize"}]`,
	} {
		var output bytes.Buffer
		if err := dualRouter().Serve(strings.NewReader(input+"\n"), &output); err != nil {
			t.Fatal(err)
		}
		var reply acptest.Response
		if err := json.Unmarshal(output.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Error == nil || reply.Error.Code != -32600 {
			t.Fatalf("input %s produced %s", input, output.Bytes())
		}
	}
}

func TestProtocolRouterUsesSelectedConcurrencyAndCancellation(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	factory := func() *acp.Server {
		return v2.NewImplementation(v2.Implementation{Name: "fixture", Version: "test"}, nil,
			acp.WithMethod("_hold", func(ctx *acp.MethodContext, _ json.RawMessage) (any, *acp.RPCError) {
				close(started)
				<-ctx.Context().Done()
				close(cancelled)
				return "cancelled", nil
			}),
			acp.WithConcurrentMethod("_fast", func(*acp.MethodContext, json.RawMessage) (any, *acp.RPCError) { return "fast", nil }),
		)
	}
	client := acptest.NewLiveClient(t, acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{2: factory}))
	routedRequest(t, client, "init", "initialize", routerInitialize(2, "client"))
	client.Write(map[string]any{"jsonrpc": "2.0", "id": "hold", "method": "_hold"})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start")
	}
	reply := routedRequest(t, client, "fast", "_fast", nil)
	if string(reply.Result) != `"fast"` {
		t.Fatalf("concurrent result = %s", reply.Result)
	}
	client.Notify("$/cancel_request", map[string]any{"requestId": "hold"})
	client.CollectUntilResponse("hold", 2*time.Second)
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not reach selected handler")
	}
}

func TestProtocolRouterIgnoresUnknownCaseVariantFields(t *testing.T) {
	input := `{"jsonrpc":"2.0","JSONRPC":false,"id":1,"ID":{},"method":"initialize","Method":42,"Error":42,"params":{"protocolVersion":2,"info":{"name":"client","version":"test"}}}` + "\n"
	var output bytes.Buffer
	if err := dualRouter().Serve(strings.NewReader(input), &output); err != nil {
		t.Fatal(err)
	}
	var reply acptest.Response
	if err := json.Unmarshal(output.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Error != nil || !bytes.Contains(reply.Result, []byte(`"protocolVersion":2`)) {
		t.Fatalf("unknown fields changed dispatch: %s", output.Bytes())
	}
}

func TestProtocolRouterRejectsMalformedErrorResponses(t *testing.T) {
	for _, errorJSON := range []string{`{}`, `{"code":null,"message":"bad"}`, `{"code":-32000,"message":null}`, `{"code":"-32000","message":"bad"}`, `{"code":-32000,"Message":"bad"}`} {
		input := `{"jsonrpc":"2.0","id":"outbound","error":` + errorJSON + "}\n"
		var output bytes.Buffer
		if err := dualRouter().Serve(strings.NewReader(input), &output); err != nil {
			t.Fatal(err)
		}
		var reply acptest.Response
		if err := json.Unmarshal(output.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Error == nil || reply.Error.Code != -32600 {
			t.Fatalf("error %s produced %s", errorJSON, output.Bytes())
		}
	}
}

func TestProtocolRouterRejectsUnregisteredV1MethodsInV2(t *testing.T) {
	client := acptest.NewLiveClient(t, dualRouter())
	routedRequest(t, client, "init", "initialize", routerInitialize(2, "client"))
	reply := routedRequest(t, client, "legacy", "authenticate", nil)
	if reply.Error == nil || reply.Error.Code != -32601 {
		t.Fatalf("v1 method reached scaffold: %#v", reply)
	}
}

func TestProtocolRouterPreservesValidRequestIDs(t *testing.T) {
	for _, id := range []string{`"client"`, "9007199254740991", "-9007199254740991", "2e0"} {
		input := `{"jsonrpc":"2.0","id":` + id + `,"method":"initialize","params":{"protocolVersion":2,"info":{"name":"client","version":"test"}}}` + "\n"
		var output bytes.Buffer
		if err := dualRouter().Serve(strings.NewReader(input), &output); err != nil {
			t.Fatal(err)
		}
		var reply acptest.Response
		if err := json.Unmarshal(output.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Error != nil || string(reply.ID) != id {
			t.Fatalf("id %s produced %s", id, output.Bytes())
		}
	}
}

func TestProtocolRouterPreservesV1Int64IDs(t *testing.T) {
	for _, id := range []string{"9223372036854775807", "-9223372036854775808"} {
		input := `{"jsonrpc":"2.0","id":` + id + `,"method":"initialize","params":{"protocolVersion":1}}` + "\n" +
			`{"jsonrpc":"2.0","id":` + id + `,"method":"_inspect"}` + "\n"
		var output bytes.Buffer
		if err := dualRouter().Serve(strings.NewReader(input), &output); err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(&output)
		for range 2 {
			var reply acptest.Response
			if err := decoder.Decode(&reply); err != nil {
				t.Fatal(err)
			}
			if reply.Error != nil || string(reply.ID) != id {
				t.Fatalf("v1 ID %s produced %#v", id, reply)
			}
		}
	}
}

func TestProtocolRouterV2RejectsInt64IDsAfterInitialization(t *testing.T) {
	for _, id := range []string{"9223372036854775807", "-9223372036854775808"} {
		input := `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":2,"info":{"name":"client","version":"test"}}}` + "\n" +
			`{"jsonrpc":"2.0","id":` + id + `,"method":"_inspect"}` + "\n"
		var output bytes.Buffer
		if err := dualRouter().Serve(strings.NewReader(input), &output); err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(&output)
		var initialize, reply acptest.Response
		if err := decoder.Decode(&initialize); err != nil {
			t.Fatal(err)
		}
		if initialize.Error != nil {
			t.Fatal(initialize.Error)
		}
		if err := decoder.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if reply.Error == nil || reply.Error.Code != -32600 {
			t.Fatalf("v2 unsafe ID %s produced %#v", id, reply)
		}
	}
}

func TestProtocolRouterTreatsEmptyMethodAsUnknownRequest(t *testing.T) {
	client := acptest.NewLiveClient(t, dualRouter())
	routedRequest(t, client, "init", "initialize", routerInitialize(2, "client"))
	reply := routedRequest(t, client, "empty", "", nil)
	if reply.Error == nil || reply.Error.Code != -32601 {
		t.Fatalf("empty method = %#v", reply)
	}
}

func TestProtocolRouterRoundTripsOutboundRequestsAndRawErrors(t *testing.T) {
	factory := func() *acp.Server {
		return v2.NewImplementation(v2.Implementation{Name: "fixture", Version: "test"}, nil,
			acp.WithMethod("_ask", func(ctx *acp.MethodContext, _ json.RawMessage) (any, *acp.RPCError) {
				result, rpcErr, err := ctx.Request("_lookup", nil)
				if err != nil {
					return nil, &acp.RPCError{Code: -32603, Message: err.Error()}
				}
				if rpcErr != nil {
					return rpcErr.Data, nil
				}
				return result, nil
			}))
	}
	var ids []string
	client := acptest.NewLiveClient(t, acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{2: factory}),
		acptest.WithLiveResponseHandler(func(client *acptest.LiveClient, reply acptest.Response) {
			if reply.Method != "_lookup" {
				return
			}
			ids = append(ids, string(reply.ID))
			response := map[string]any{"jsonrpc": "2.0", "id": reply.ID}
			if len(ids) == 1 {
				response["result"] = map[string]any{"answer": "ok"}
			} else {
				response["error"] = map[string]any{"code": -32042, "message": "fixture", "data": json.RawMessage(`{"id":9007199254740993}`)}
			}
			client.Write(response)
		}))
	routedRequest(t, client, "init", "initialize", routerInitialize(2, "client"))
	first := routedRequest(t, client, "ask1", "_ask", nil)
	if first.Error != nil || string(first.Result) != `{"answer":"ok"}` {
		t.Fatalf("outbound result = %#v", first)
	}
	second := routedRequest(t, client, "ask2", "_ask", nil)
	if second.Error != nil || string(second.Result) != `{"id":9007199254740993}` {
		t.Fatalf("raw error data = %#v", second)
	}
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("outbound IDs = %v", ids)
	}
}
