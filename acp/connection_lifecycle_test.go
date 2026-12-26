package acp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
)

type failSecondWrite struct {
	writes int
	first  bytes.Buffer
}

func (w *failSecondWrite) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, io.ErrClosedPipe
	}
	return w.first.Write(p)
}

func TestConnectionCleanupCoversFailedInitializeWriteAndRouter(t *testing.T) {
	var created, closed, rootClosed atomic.Int32
	router := acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{
		2: func() *acp.Server {
			created.Add(1)
			return v2.NewImplementation(v2.Implementation{Name: "fixture", Version: "test"}, nil,
				acp.WithConnectionCleanup(func() { closed.Add(1) }))
		},
	})
	acp.WithConnectionCleanup(func() { rootClosed.Add(1) })(router)
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":2,"info":{"name":"client","version":"test"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":2,"info":{"name":"client","version":"test"}}}` + "\n"
	writer := &failSecondWrite{}
	if err := router.Serve(strings.NewReader(input), writer); err == nil {
		t.Fatal("writer failure was hidden")
	}
	if created.Load() != 2 || closed.Load() != 2 || rootClosed.Load() != 1 {
		t.Fatalf("created=%d closed=%d root=%d", created.Load(), closed.Load(), rootClosed.Load())
	}
}

func TestConnectionCleanupRunsAfterLifetimeCancellation(t *testing.T) {
	var lifetime context.Context
	var closed bool
	server := acp.NewServer(acp.AdapterInfo{Name: "fixture"},
		acp.WithMethod("_capture", func(ctx *acp.MethodContext, _ json.RawMessage) (any, *acp.RPCError) {
			lifetime = ctx.ConnectionContext()
			return struct{}{}, nil
		}),
		acp.WithConnectionCleanup(func() {
			closed = true
			if lifetime == nil || lifetime.Err() == nil {
				t.Error("cleanup preceded connection cancellation or handler drain")
			}
		}),
	)
	var output bytes.Buffer
	if err := server.Serve(strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"_capture"}`+"\n"), &output); err != nil {
		t.Fatal(err)
	}
	if !closed {
		t.Fatal("cleanup hook did not run")
	}
}
