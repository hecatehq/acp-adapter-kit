package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

// ProtocolPeer is an explicitly selected ACP runtime. CloseWrite signals
// client EOF. Close must interrupt both reads and writes and reap the peer.
type ProtocolPeer interface {
	io.ReadWriteCloser
	CloseWrite() error
}

// ServeProtocolProxy relays one connection to a trusted ACP implementation.
// The runtime owns negotiation, method dispatch and every session. IDs are
// end-to-end and directional: neither side's requests share a response table
// with the other's. No proxy request or synthetic capability is introduced.
//
// The input should implement io.Closer to interrupt an outstanding read if
// the runtime exits first. A failed runtime ends the connection. Never relaunch
// or resend a request whose outcome is unknown.
func ServeProtocolProxy(ctx context.Context, input io.Reader, output io.Writer, open func(context.Context) (ProtocolPeer, error)) (result error) {
	if input == nil || output == nil || open == nil {
		return errors.New("protocol proxy requires input, output and a runtime")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Allow client replies and cancellation to reach the runtime even when
	// the display is blocked and local error responses are waiting.
	display := newProxyDisplay(output)
	defer func() {
		if err := display.stop(); result == nil {
			result = err
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	client := readProxyFrames(ctx, input)
	var peer ProtocolPeer
	var upstream <-chan proxyFrame
	var writer chan json.RawMessage
	var writeErr <-chan error
	var drain <-chan time.Time
	defer func() {
		cancel()
		if client != nil {
			if c, ok := input.(io.Closer); ok {
				_ = c.Close()
			}
		}
		if peer != nil {
			_ = peer.Close()
		}
	}()
	var state proxyState
	state.factories = map[uint16]ProtocolFactory{1: nil, 2: nil}
	var pending json.RawMessage
	for {
		// Keep reading runtime output while a write is blocked. A child can emit
		// a full replay before it reads the next call. Buffer only one input frame.
		incoming := client
		runtimeFrames := upstream
		if display.outstanding != 0 {
			runtimeFrames = nil
		}
		var send chan json.RawMessage
		if pending != nil {
			incoming = nil
			send = writer
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-display.results:
			if err != nil {
				// The writer exits on its first failure and cannot flush the queue.
				display.outstanding = 0
				return err
			}
			display.outstanding--
		case <-drain:
			return errors.New("ACP runtime did not finish after client EOF")
		case err := <-writeErr:
			if err != nil {
				return errors.New("writing to ACP runtime failed")
			}
			writeErr = nil
		case send <- pending:
			pending = nil
		case frame := <-incoming:
			if frame.err != nil {
				if errors.Is(frame.err, io.EOF) {
					client = nil
					if peer == nil {
						return nil
					}
					close(writer)
					drain = time.After(2 * time.Second)
					continue
				}
				var parseErr parseMessageError
				if !errors.As(frame.err, &parseErr) {
					return frame.err
				}
				if err := display.reply(errorResponse(nil, -32700, "Parse error", nil)); err != nil {
					return err
				}
				continue
			}
			msg := frame.msg
			forward, rpcErr := state.receiveClient(&msg)
			if rpcErr != nil {
				if err := display.reply(response{JSONRPC: "2.0", ID: msg.ID, Error: rpcErr}); err != nil {
					return err
				}
				continue
			}
			if !forward {
				continue
			}
			if peer == nil {
				runtime, err := open(ctx)
				if err != nil || runtime == nil {
					state.initializing = nil
					if err := display.reply(errorResponse(msg.ID, -32603, "Unable to start ACP runtime", nil)); err != nil {
						return err
					}
					continue
				}
				peer = runtime
				upstream = readProxyFrames(ctx, peer)
				writer = make(chan json.RawMessage)
				writeErr = writeProxyFrames(ctx, peer, writer)
			}
			pending = msg.raw
		case frame := <-runtimeFrames:
			if frame.err != nil {
				if errors.Is(frame.err, io.EOF) && client == nil && state.initializing == nil {
					return nil
				}
				return errors.New("ACP runtime stream ended unexpectedly")
			}
			msg := frame.msg
			if err := state.receiveRuntime(&msg); err != nil {
				return err
			}
			// Preserve opaque fields, exact integer spellings and byte-for-byte
			// frame size. json.Encoder would expand HTML characters past the cap.
			if err := display.send(msg.raw); err != nil {
				return err
			}
		}
	}
}

type proxyFrame struct {
	msg message
	err error
}

func readProxyFrames(ctx context.Context, r io.Reader) <-chan proxyFrame {
	frames := make(chan proxyFrame)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxMessageBytes)
	c := connection{scanner: scanner, protocolRouting: true}
	go func() {
		for {
			msg, ok, err := c.readMessage()
			if !ok && err == nil {
				err = io.EOF
			}
			select {
			case <-ctx.Done():
				return
			case frames <- proxyFrame{msg, err}:
			}
			var parseErr parseMessageError
			if err != nil && !errors.As(err, &parseErr) {
				return
			}
		}
	}()
	return frames
}

func writeProxyFrames(ctx context.Context, peer ProtocolPeer, frames <-chan json.RawMessage) <-chan error {
	done := make(chan error, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case raw, ok := <-frames:
				if !ok {
					done <- peer.CloseWrite()
					return
				}
				if err := writeProxyFrame(peer, raw); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	return done
}

type proxyState struct {
	protocolConnection
	initializing *json.RawMessage
	requested    uint16
}

func (s *proxyState) receiveClient(msg *message) (bool, *RPCError) {
	if rpcErr := s.validateEnvelope(msg); rpcErr != nil {
		return false, rpcErr
	}
	if msg.Method == "initialize" {
		if msg.ID == nil {
			return false, nil
		}
		if s.used || s.initializing != nil {
			return false, &RPCError{Code: -32600, Message: "Invalid request"}
		}
		var params map[string]json.RawMessage
		_ = json.Unmarshal(msg.Params, &params)
		version, ok := parseProtocolVersion(params["protocolVersion"])
		if !ok {
			return false, &RPCError{Code: -32602, Message: "Invalid params"}
		}
		s.requested = version
		s.initializing = msg.ID
		return true, nil
	}
	if s.version == 0 || s.initializing != nil {
		if msg.ID == nil || !msg.methodPresent {
			return false, nil
		}
		return false, &RPCError{Code: -32600, Message: "Connection is not initialized"}
	}
	if msg.ID != nil && msg.methodPresent {
		s.used = true
	}
	return true, nil
}

func (s *proxyState) receiveRuntime(msg *message) error {
	invalid := errors.New("invalid ACP runtime message")
	if s.validateEnvelope(msg) != nil {
		return invalid
	}
	if s.initializing == nil {
		if s.version == 0 {
			return invalid
		}
		return nil
	}
	if msg.methodPresent || msg.ID == nil || !sameProxyID(*msg.ID, *s.initializing) {
		return invalid
	}
	s.initializing = nil
	// A rejected repeat preserves the previous choice.
	if msg.Error != nil {
		return nil
	}
	var result map[string]json.RawMessage
	_ = json.Unmarshal(msg.Result, &result)
	version, ok := parseProtocolVersion(result["protocolVersion"])
	if !ok || version == 0 || version > 2 || version > s.requested {
		return invalid
	}
	if version == 2 {
		var info map[string]json.RawMessage
		_ = json.Unmarshal(result["info"], &info)
		for _, k := range []string{"name", "version"} {
			if v := info[k]; len(v) == 0 || v[0] != '"' {
				return invalid
			}
		}
	}
	s.version = version
	return nil
}

// Envelope validation has already checked the exact integer range.
func sameProxyID(a, b json.RawMessage) bool {
	if a[0] == '"' || b[0] == '"' {
		var x, y string
		return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && x == y
	}
	parse := func(raw json.RawMessage) (uint64, bool) {
		n, _ := parseUnsignedJSONInteger(json.RawMessage(strings.TrimPrefix(string(raw), "-")), ^uint64(0))
		return n, n != 0 && raw[0] == '-'
	}
	x, nx := parse(a)
	y, ny := parse(b)
	return x == y && nx == ny
}

// Only the event loop changes outstanding. Reading more client frames must
// never wait for the display, even if a local error follows a runtime update.
// Charge queued, in-flight and completed but unconsumed writes to one bound.
type proxyDisplay struct {
	output      io.Writer
	jobs        chan json.RawMessage
	results     chan error
	outstanding int
}

func newProxyDisplay(output io.Writer) *proxyDisplay {
	d := &proxyDisplay{output: output, jobs: make(chan json.RawMessage, outboundWriteQueueSize), results: make(chan error, outboundWriteQueueSize)}
	go func() {
		for raw := range d.jobs {
			err := writeProxyFrame(output, raw)
			d.results <- err
			if err != nil {
				return
			}
		}
	}()
	return d
}

func (d *proxyDisplay) send(raw json.RawMessage) error {
	if len(raw) >= maxMessageBytes {
		return errors.New("ACP client frame too large")
	}
	if d.outstanding == cap(d.jobs) {
		select {
		case err := <-d.results:
			if err != nil {
				d.outstanding = 0
				return err
			}
			d.outstanding--
		default:
			return errors.New("ACP client output queue full")
		}
	}
	d.outstanding++
	d.jobs <- raw
	return nil
}

func (d *proxyDisplay) reply(r response) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return d.send(raw)
}

func (d *proxyDisplay) stop() error {
	close(d.jobs)
	if d.outstanding == 0 {
		return nil
	}
	drain := time.After(2 * time.Second)
	for d.outstanding > 0 {
		select {
		case err := <-d.results:
			if err != nil {
				return err
			}
			d.outstanding--
		case <-drain:
			if c, ok := d.output.(io.Closer); ok {
				_ = c.Close()
			}
			return errors.New("ACP client output stalled at shutdown")
		}
	}
	return nil
}

func writeProxyFrame(output io.Writer, raw json.RawMessage) error {
	frame := append(raw, '\n')
	n, err := output.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}
