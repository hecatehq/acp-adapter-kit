package acp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	sdk "github.com/coder/acp-go-sdk"
)

func TestRPCErrorUsesCoderSDKShape(t *testing.T) {
	for _, data := range []any{
		nil,
		"denied",
		map[string]any{"reason": "test"},
		json.RawMessage(`{"id":9007199254740993}`),
	} {
		local := &RPCError{Code: -32042, Message: "boom", Data: data}
		got, err := json.Marshal(local)
		if err != nil {
			t.Fatalf("marshal local RPCError: %v", err)
		}
		want, err := json.Marshal(sdk.NewRequestError(-32042, "boom", data))
		if err != nil {
			t.Fatalf("marshal sdk RequestError: %v", err)
		}
		if string(got) != string(want) || local.Error() != string(want) {
			t.Fatalf("RPCError JSON = %s, text = %s, want %s", got, local, want)
		}
	}
}

func TestRPCErrorTextFallback(t *testing.T) {
	var absent *RPCError
	if got := absent.Error(); got != "<nil>" {
		t.Fatalf("nil error = %q", got)
	}
	invalid := &RPCError{Code: -32042, Message: "boom", Data: json.RawMessage("not json")}
	if got := invalid.Error(); got != "code -32042: boom" {
		t.Fatalf("invalid data fallback = %q", got)
	}
}

func TestDefaultInitializeUsesCoderSDKProtocolVersion(t *testing.T) {
	server := NewServer(AdapterInfo{Name: "codex-acp-adapter"})

	var out bytes.Buffer
	err := server.Serve(strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`+"\n"), &out)
	if err != nil {
		t.Fatalf("Serve returned error: %v", err)
	}

	envelopes := decodeServerEnvelopes(t, out.Bytes())
	if len(envelopes) != 1 {
		t.Fatalf("got %d envelopes, want initialize response", len(envelopes))
	}
	var result struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	if err := json.Unmarshal(envelopes[0].Result, &result); err != nil {
		t.Fatalf("decode initialize result: %v", err)
	}
	if result.ProtocolVersion != sdk.ProtocolVersionNumber {
		t.Fatalf("protocolVersion = %d, want SDK version %d", result.ProtocolVersion, sdk.ProtocolVersionNumber)
	}
}
