package v2

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

func TestDecodeInitializeRequest(t *testing.T) {
	tests := []struct {
		name, raw string
		code      int
		version   uint16
		identity  bool
	}{
		{"v2", `{"protocolVersion":2,"info":{"name":"client","version":"1"}}`, 0, 2, true},
		{"integer decimal", `{"protocolVersion":2.0,"info":{"name":"client","version":"1"}}`, 0, 2, true},
		{"future malformed identity", `{"protocolVersion":3,"info":false}`, 0, 3, false},
		{"future missing identity", `{"protocolVersion":3}`, 0, 3, false},
		{"v1 before identity", `{"protocolVersion":1,"info":false}`, -32022, 0, false},
		{"invalid version before identity", `{"protocolVersion":1.5,"info":false}`, -32602, 0, false},
		{"missing identity", `{"protocolVersion":2}`, -32602, 0, false},
		{"null identity", `{"protocolVersion":2,"info":null}`, -32602, 0, false},
		{"missing name", `{"protocolVersion":2,"info":{"version":"1"}}`, -32602, 0, false},
		{"null name", `{"protocolVersion":2,"info":{"name":null,"version":"1"}}`, -32602, 0, false},
		{"wrong version type", `{"protocolVersion":2,"info":{"name":"client","version":1}}`, -32602, 0, false},
		{"wrong field case", `{"protocolVersion":2,"info":{"Name":"client","version":"1"}}`, -32602, 0, false},
		{"empty strings are valid", `{"protocolVersion":2,"info":{"name":"","version":""}}`, 0, 2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request, rpcErr := DecodeInitializeRequest(json.RawMessage(tt.raw))
			if tt.code != 0 {
				if rpcErr == nil || rpcErr.Code != tt.code {
					t.Fatalf("error = %v, want %d", rpcErr, tt.code)
				}
				return
			}
			if rpcErr != nil {
				t.Fatal(rpcErr)
			}
			if request.ProtocolVersion != tt.version || (request.Info != nil) != tt.identity {
				t.Fatalf("request = %#v", request)
			}
		})
	}
}

func TestInitializeRequestPreservesOpaqueCapabilitiesAndMetadata(t *testing.T) {
	request, rpcErr := DecodeInitializeRequest(json.RawMessage(`{"protocolVersion":2,"info":{"name":"client","version":"1","title":false,"_meta":{"id":9007199254740993}},"capabilities":{"_future":{"id":9007199254740993}},"_meta":{"_value":"kept"}}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if request.Info.Title != nil {
		t.Fatal("malformed optional title retained")
	}
	if string(request.Capabilities["_future"]) != `{"id":9007199254740993}` || string(request.Info.Meta["id"]) != "9007199254740993" {
		t.Fatalf("lost opaque values: %#v", request)
	}
	request, rpcErr = DecodeInitializeRequest(json.RawMessage(`{"protocolVersion":2,"info":{"name":"client","version":"1"},"capabilities":true,"_meta":false}`))
	if rpcErr != nil || request.Capabilities != nil || request.Meta != nil {
		t.Fatalf("malformed optional objects = %#v, %v", request, rpcErr)
	}
}

func TestNewServerUsesV2InitializationShape(t *testing.T) {
	server := NewImplementation(Implementation{Name: "fixture", Version: "test"}, nil, acp.WithInitializeResult(map[string]any{"protocolVersion": 1}))

	var output bytes.Buffer
	err := server.Serve(strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":2,\"info\":{\"name\":\"client\",\"version\":\"test\"}}}\n"), &output)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(output.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	raw := envelope.Result

	var result map[string]json.RawMessage
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result["info"] == nil || string(result["protocolVersion"]) != "2" || result["agentInfo"] != nil {
		t.Fatalf("response = %s", raw)
	}
}
