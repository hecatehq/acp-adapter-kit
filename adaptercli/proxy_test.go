package adaptercli_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hecatehq/acp-adapter-kit/acptest"
	"github.com/hecatehq/acp-adapter-kit/adaptercli"
)

// Exercise the adapter's real argv, pipe ownership and environment boundary.
// The child speaks both directions, including after acknowledging insertion.
func TestProtocolProxyHelper(t *testing.T) {
	if !hasArg(os.Args, "proxy-helper") {
		return
	}
	if os.Getenv("FIXTURE_ALLOWED") != "ok" || os.Getenv("FIXTURE_EXTRA") != "ok" || os.Getenv("FIXTURE_PRIVATE") != "" {
		os.Exit(3)
	}
	scanner := bufio.NewScanner(os.Stdin)
	receive := func(method string) acptest.Response {
		var r acptest.Response
		if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &r) != nil || r.Method != method {
			os.Exit(4)
		}
		return r
	}
	send := func(s string) { fmt.Fprintln(os.Stdout, s) }
	init := receive("initialize")
	if string(init.ID) != `"init"` || !bytes.Contains(init.Params, []byte(`"opaque"`)) {
		os.Exit(5)
	}
	send(`{"jsonrpc":"2.0","id":"init","result":{"protocolVersion":2,"info":{"name":"upstream","version":"1"},"capabilities":{"session":{},"_meta":{"extension":9007199254740993}}}}`)
	receive("session/new")
	send(`{"jsonrpc":"2.0","id":9,"result":{"sessionId":"s","availableCommands":[],"configOptions":[]}}`)
	receive("session/prompt")
	send(`{"jsonrpc":"2.0","id":"p","result":{"messageId":"m"}}`)
	send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"user_message","messageId":"m","content":[{"type":"text","text":"hello"}]}}}`)
	send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"state_update","state":"running"}}}`)
	send(`{"jsonrpc":"2.0","id":17,"method":"session/request_permission","params":{"sessionId":"s","title":"Continue?","options":[{"optionId":"y","kind":"allow_once","name":"Yes"}]}}`)
	// An unrelated incoming call can use the same ID in the other direction.
	r := receive("session/list")
	if string(r.ID) != "17" {
		os.Exit(6)
	}
	send(`{"jsonrpc":"2.0","id":17,"result":{"sessions":[]}}`)
	r = receive("")
	if string(r.ID) != "17" || !bytes.Contains(r.Result, []byte(`"selected"`)) {
		os.Exit(7)
	}
	send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn","background":[{"type":"terminal","terminalId":"t"}]}}}`)
	send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"terminal_output_chunk","terminalId":"t","data":"AAH/"}}}`)
	r = receive("terminal/cancel")
	if !bytes.Contains(r.Params, []byte(`"t"`)) {
		os.Exit(8)
	}
	send(`{"jsonrpc":"2.0","id":"stop","result":{}}`)
	receive("session/prompt")
	send(`{"jsonrpc":"2.0","id":"p2","result":{"messageId":"m2"}}`)
	send(`{"jsonrpc":"2.0","id":"q","method":"elicitation/create","params":{"mode":"form","message":"Choose","sessionId":"s","requestedSchema":{"type":"object","properties":{}}}}`)
	receive("session/cancel")
	send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":"q"}}`)
	r = receive("")
	if string(r.ID) != `"q"` || !bytes.Contains(r.Result, []byte(`"cancel"`)) {
		os.Exit(9)
	}
	send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"state_update","state":"idle","stopReason":"cancelled"}}}`)
	receive("session/resume")
	r = receive("$/cancel_request")
	if !bytes.Contains(r.Params, []byte(`"replay"`)) {
		os.Exit(10)
	}
	send(`{"jsonrpc":"2.0","id":"replay","error":{"code":-32800,"message":"Request cancelled","data":{"_meta":{"retained":true}}}}`)
	if scanner.Scan() {
		os.Exit(11)
	}
	os.Exit(0)
}

func TestProtocolProxyKeepsBothDirectionsLive(t *testing.T) {
	t.Setenv("FIXTURE_PRIVATE", "must-not-leak")
	t.Setenv("FIXTURE_ALLOWED", "ok")
	input, writer := io.Pipe()
	reader, output := io.Pipe()
	var stderr bytes.Buffer
	spec := testSpec(input, output, &stderr)
	spec.Runtime = adaptercli.RuntimeSpec{InheritEnv: []string{"FIXTURE_ALLOWED"}, ExtraEnv: map[string]string{"FIXTURE_EXTRA": "ok"}}
	args := []string{"--experimental-acp-v2", "--runtime-binary", os.Args[0], "--runtime-workdir", t.TempDir(), "--runtime-arg=-test.run=^TestProtocolProxyHelper$", "--runtime-arg=--", "--runtime-arg=proxy-helper"}
	done := make(chan int, 1)
	go func() {
		code := adaptercli.Run(args, spec)
		input.Close()
		output.Close()
		done <- code
	}()
	timeout := time.AfterFunc(15*time.Second, func() { writer.Close(); reader.Close() })
	defer timeout.Stop()
	defer writer.Close()
	defer reader.Close()
	decoder := json.NewDecoder(reader)
	send := func(s string) {
		t.Helper()
		if _, err := fmt.Fprintln(writer, s); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	expect := func(fragment string) {
		t.Helper()
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil || !strings.Contains(string(raw), fragment) {
			t.Fatalf("expected %q, got %s (%v)", fragment, raw, err)
		}
	}
	send(`{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":2,"info":{"name":"test","version":"1"},"capabilities":{"elicitation":{"form":{}},"_meta":{"opaque":1}}}}`)
	expect(`"extension":9007199254740993`)
	body, _ := json.Marshal(map[string]string{"cwd": t.TempDir()})
	send(`{"jsonrpc":"2.0","id":9,"method":"session/new","params":` + string(body) + "}")
	expect(`"sessionId":"s"`)
	send(`{"jsonrpc":"2.0","id":"p","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"hello"}]}}`)
	expect(`"messageId":"m"`)
	expect("user_message")
	expect("running")
	expect("session/request_permission")
	send(`{"jsonrpc":"2.0","id":17,"method":"session/list","params":{}}`)
	expect(`"sessions":[]`)
	send(`{"jsonrpc":"2.0","id":17,"result":{"outcome":{"outcome":"selected","optionId":"y"}}}`)
	expect("end_turn")
	expect(`"data":"AAH/"`)
	send(`{"jsonrpc":"2.0","id":"stop","method":"terminal/cancel","params":{"sessionId":"s","terminalId":"t"}}`)
	expect(`"id":"stop"`)
	send(`{"jsonrpc":"2.0","id":"p2","method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"more"}]}}`)
	expect(`"messageId":"m2"`)
	expect("elicitation/create")
	send(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s"}}`)
	expect(`"requestId":"q"`)
	send(`{"jsonrpc":"2.0","id":"q","result":{"action":"cancel"}}`)
	expect("cancelled")
	send(`{"jsonrpc":"2.0","id":"replay","method":"session/resume","params":{"sessionId":"s","cwd":"/work","replayFrom":{"type":"start"}}}`)
	send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":"replay"}}`)
	expect(`"retained":true`)
	writer.Close()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not drain on EOF")
	}
}
