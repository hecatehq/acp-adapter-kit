package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const proxyInit = `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":2,"info":{"name":"client","version":"1"}}}`
const proxyResult = `{"jsonrpc":"2.0","id":"init","result":{"protocolVersion":2,"info":{"name":"agent","version":"1"}}}`
const proxyUpdate = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"state_update","state":"running"}}}`
const proxyCancel = `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s"}}`

func TestProxyBeforeInitializationAndFrameBounds(t *testing.T) {
	var calls int
	open := func(context.Context) (ProtocolPeer, error) { calls++; return nil, errors.New("private child path") }
	input := strings.Join([]string{
		"not json", "[]", `{"jsonrpc":"2.0","method":"initialize","id":null}`, proxyCancel,
		`{"jsonrpc":"2.0","method":"session/new","id":1}`,
		`{"jsonrpc":"2.0","method":"initialize","params":{"protocolVersion":2.5},"id":2}`,
		proxyInit, proxyInit}, "\n")
	var output bytes.Buffer
	if err := ServeProtocolProxy(context.Background(), strings.NewReader(input), &output, open); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || strings.Contains(output.String(), "private") {
		t.Fatalf("calls=%d response=%s", calls, output.String())
	}
	d := json.NewDecoder(&output)
	for i, want := range []int{-32700, -32600, -32600, -32600, -32602, -32603, -32603} {
		var result struct {
			Error *RPCError `json:"error"`
		}
		if err := d.Decode(&result); err != nil || result.Error == nil || result.Error.Code != want {
			t.Fatalf("response %d = %+v (%v), want %d", i, result.Error, err, want)
		}
	}
	if d.More() {
		t.Fatal("unexpected response to notification")
	}
	if err := ServeProtocolProxy(context.Background(), strings.NewReader(strings.Repeat("x", maxMessageBytes)), io.Discard, open); err == nil || calls != 2 {
		t.Fatalf("oversized client frame accepted: %v / %d", err, calls)
	}
}

func TestProxyChecksRuntimeNegotiation(t *testing.T) {
	for _, response := range []string{
		proxyUpdate, strings.Replace(proxyResult, `"init"`, `"other"`, 1), strings.Replace(proxyResult, `"protocolVersion":2`, `"protocolVersion":3`, 1),
		strings.Replace(proxyResult, `"version":"1"`, `"version":null`, 1),
		strings.Replace(proxyResult, `"protocolVersion":2`, `"protocolVersion":2.0000000000000000001`, 1),
	} {
		var state proxyState
		if ok, _ := state.receiveClient(&message{raw: []byte(proxyInit)}); !ok {
			t.Fatal("initialize blocked")
		}
		if state.receiveRuntime(&message{raw: []byte(response)}) == nil {
			t.Errorf("accepted %s", response)
		}
	}
	var s proxyState
	begin := func(raw string) {
		t.Helper()
		if ok, e := s.receiveClient(&message{raw: []byte(raw)}); !ok || e != nil {
			t.Fatalf("initialize: %v", e)
		}
	}
	receive := func(raw string) {
		t.Helper()
		if err := s.receiveRuntime(&message{raw: []byte(raw)}); err != nil {
			t.Fatal(err)
		}
	}
	begin(strings.Replace(proxyInit, `"init"`, `-1e1`, 1))
	receive(`{"jsonrpc":"2.0","id":-10,"result":{"protocolVersion":1,"agentCapabilities":{}}}`)
	if s.version != 1 {
		t.Fatal("lost negotiated downgrade")
	}
	begin(proxyInit)
	receive(`{"jsonrpc":"2.0","id":"init","error":{"code":-32602,"message":"Bad identity"}}`)
	if s.version != 1 {
		t.Fatal("rejected repeat changed negotiation")
	}
	begin(proxyInit)
	receive(proxyResult)
	if s.version != 2 {
		t.Fatal("successful repeat did not select v2")
	}
	if ok, e := s.receiveClient(&message{raw: []byte(`{"jsonrpc":"2.0","method":"session/list","id":1}`)}); !ok || e != nil {
		t.Fatal(e)
	}
	if ok, e := s.receiveClient(&message{raw: []byte(proxyInit)}); ok || e == nil || e.Code != -32600 {
		t.Fatalf("late initialize: %v", e)
	}
}

type pipePeer struct {
	*io.PipeReader
	*io.PipeWriter
	closed atomic.Bool
}

func (p *pipePeer) CloseWrite() error { return p.PipeWriter.Close() }
func (p *pipePeer) Close() error      { p.closed.Store(true); p.PipeReader.Close(); return p.CloseWrite() }

func startProxy(t *testing.T, output io.Writer) (*io.PipeWriter, *io.PipeWriter, *bufio.Reader, <-chan error, *pipePeer) {
	t.Helper()
	clientIn, client := io.Pipe()
	agentIn, w := io.Pipe()
	r, agent := io.Pipe()
	p := &pipePeer{PipeReader: r, PipeWriter: w}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan error, 1)
	go func() {
		done <- ServeProtocolProxy(ctx, clientIn, output, func(context.Context) (ProtocolPeer, error) { return p, nil })
	}()
	t.Cleanup(func() { cancel(); client.Close(); agent.Close(); agentIn.Close() })
	fmt.Fprintln(client, proxyInit)
	received := bufio.NewReader(agentIn)
	if msg, err := received.ReadString('\n'); err != nil || msg != proxyInit+"\n" {
		t.Fatalf("initialize=%s (%v)", msg, err)
	}
	return client, agent, received, done, p
}

func TestProxyRejectsMalformedOrOversizedAgentFrames(t *testing.T) {
	for _, raw := range []string{"{secret", strings.Repeat("x", maxMessageBytes), `{"jsonrpc":"2.0","id":null,"method":"_bad"}`} {
		var output bytes.Buffer
		_, agent, _, done, p := startProxy(t, &output)
		fmt.Fprintln(agent, raw)
		if err := <-done; err == nil || strings.Contains(err.Error(), "secret") || output.Len() != 0 || !p.closed.Load() {
			t.Fatalf("error=%v output=%s closed=%v", err, output.String(), p.closed.Load())
		}
	}
}

type blockedOutput struct {
	replies bytes.Buffer
	blocked chan struct{}
	release chan struct{}
}

func (o *blockedOutput) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("session/update")) {
		close(o.blocked)
		<-o.release
	}
	return o.replies.Write(b)
}

func TestProxyCancellationWhileDisplayBlocked(t *testing.T) {
	output := &blockedOutput{blocked: make(chan struct{}), release: make(chan struct{})}
	client, agent, received, done, p := startProxy(t, output)
	fmt.Fprintln(agent, proxyResult)
	fmt.Fprintln(agent, proxyUpdate)
	select {
	case <-output.blocked:
	case <-time.After(time.Second):
		t.Fatal("no display update")
	}
	// A parse error has to follow the blocked update without delaying
	// the subsequent client cancellation.
	fmt.Fprintln(client, "{")
	fmt.Fprintln(client, proxyCancel)
	seen := make(chan string, 1)
	go func() { msg, _ := received.ReadString('\n'); seen <- msg }()
	select {
	case msg := <-seen:
		if msg != proxyCancel+"\n" {
			t.Errorf("cancel = %s", msg)
		}
	case <-time.After(time.Second):
		t.Error("cancellation blocked by display output")
	}
	close(output.release)
	client.Close()
	if _, err := received.ReadByte(); err != io.EOF {
		t.Fatalf("no client half-close: %v", err)
	}
	agent.Close()
	if err := <-done; err != nil || !p.closed.Load() {
		t.Fatalf("cleanup: %v, closed=%v", err, p.closed.Load())
	}
	lines := strings.Split(strings.TrimSpace(output.replies.String()), "\n")
	if len(lines) != 3 || lines[0] != proxyResult || lines[1] != proxyUpdate || !strings.Contains(lines[2], "-32700") {
		t.Fatalf("out of order: %q", lines)
	}
}

type failingProxyWriter struct{}

func (failingProxyWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestProxyReportsOutputErrorsAtClientEOF(t *testing.T) {
	err := ServeProtocolProxy(context.Background(), strings.NewReader("[]\n"), failingProxyWriter{}, func(context.Context) (ProtocolPeer, error) { t.Fatal("unexpected launch"); return nil, nil })
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("missing output error: %v", err)
	}
}

func TestProxyAbortedRuntimeIsNotRelaunched(t *testing.T) {
	var out bytes.Buffer
	client, agent, _, done, p := startProxy(t, &out)
	fmt.Fprintln(agent, proxyResult)
	agent.Close()
	if err := <-done; err == nil || !p.closed.Load() {
		t.Fatalf("runtime disconnect: %v", err)
	}
	if _, err := fmt.Fprintln(client, proxyCancel); err == nil {
		t.Fatal("input remained connected after runtime exit")
	}
	if out.String() != proxyResult+"\n" {
		t.Fatalf("unexpected synthetic response %q", out.String())
	}
}

func TestProxyPreservesNearLimitRuntimeFrames(t *testing.T) {
	var output bytes.Buffer
	client, agent, received, done, _ := startProxy(t, &output)
	fmt.Fprintln(agent, proxyResult)
	frame := `{"jsonrpc":"2.0","method":"_extension","params":{"html":"` + strings.Repeat("<", maxMessageBytes-100) + `"}}`
	fmt.Fprintln(agent, frame)
	client.Close()
	if _, err := received.ReadByte(); err != io.EOF {
		t.Fatalf("no client half-close: %v", err)
	}
	agent.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if output.String() != proxyResult+"\n"+frame+"\n" {
		t.Fatalf("frame was rewritten (%d bytes)", output.Len())
	}
}

func TestProxyBoundsDeferredErrors(t *testing.T) {
	output := &blockedOutput{blocked: make(chan struct{}), release: make(chan struct{})}
	d := newProxyDisplay(output)
	defer func() {
		close(output.release)
		if err := d.stop(); err != nil {
			t.Error(err)
		}
	}()
	if err := d.send(json.RawMessage(proxyUpdate)); err != nil {
		t.Fatal(err)
	}
	<-output.blocked
	for i := 1; i < outboundWriteQueueSize; i++ {
		if err := d.reply(errorResponse(nil, -32700, "Parse error", nil)); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.reply(errorResponse(nil, -32700, "Parse error", nil)); err == nil {
		t.Fatal("unbounded output queue")
	}
}
