package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestNegotiateProtocolVersion(t *testing.T) {
	tests := []struct {
		name      string
		params    string
		supported []uint16
		want      uint16
		code      int
	}{
		{"v1 client on dual endpoint", `{"protocolVersion":1}`, []uint16{1, 2}, 1, 0},
		{"v2 client on dual endpoint", `{"protocolVersion":2}`, []uint16{1, 2}, 2, 0},
		{"future client selects latest", `{"protocolVersion":65535,"info":false}`, []uint16{1, 2}, 2, 0},
		{"v2 client on v1 endpoint", `{"protocolVersion":2}`, []uint16{1}, 1, 0},
		{"v1 client on v2 endpoint", `{"protocolVersion":1}`, []uint16{2}, 0, -32022},
		{"zero requested", `{"protocolVersion":0}`, []uint16{1, 2}, 0, -32022},
		{"unsorted versions", `{"protocolVersion":3}`, []uint16{4, 2, 1, 2}, 2, 0},
		{"missing version before identity validation", `{"info":false}`, []uint16{1, 2}, 0, -32602},
		{"null version", `{"protocolVersion":null}`, []uint16{1, 2}, 0, -32602},
		{"string version", `{"protocolVersion":"2"}`, []uint16{1, 2}, 0, -32602},
		{"decimal integer", `{"protocolVersion":2.0}`, []uint16{1, 2}, 2, 0},
		{"exponent integer", `{"protocolVersion":2e0}`, []uint16{1, 2}, 2, 0},
		{"scaled integer", `{"protocolVersion":0.002e3}`, []uint16{1, 2}, 2, 0},
		{"negative zero", `{"protocolVersion":-0e99999999999999999999999999}`, []uint16{1, 2}, 0, -32022},
		{"maximum scaled integer", `{"protocolVersion":655350e-1}`, []uint16{1, 65535}, 65535, 0},
		{"near integer fraction", `{"protocolVersion":1.99999999999999999999999}`, []uint16{1, 2}, 0, -32602},
		{"tiny fraction", `{"protocolVersion":1e-99999999999999999999999999}`, []uint16{1, 2}, 0, -32602},
		{"huge exponent", `{"protocolVersion":1e99999999999999999999999999}`, []uint16{1, 2}, 0, -32602},
		{"canonical field wins", `{"protocolVersion":1,"ProtocolVersion":2}`, []uint16{1, 2}, 1, 0},

		{"fractional version", `{"protocolVersion":1.5}`, []uint16{1, 2}, 0, -32602},
		{"negative version", `{"protocolVersion":-1}`, []uint16{1, 2}, 0, -32602},
		{"out of range", `{"protocolVersion":65536}`, []uint16{1, 2}, 0, -32602},
		{"non object params", `[2]`, []uint16{1, 2}, 0, -32602},
		{"null params", `null`, []uint16{1, 2}, 0, -32602},
		{"malformed params", `{`, []uint16{1, 2}, 0, -32602},
		{"no implementations", `{"protocolVersion":2}`, nil, 0, -32022},
		{"missing version without implementations", `{}`, nil, 0, -32602},
		{"wrong case", `{"ProtocolVersion":2}`, []uint16{1, 2}, 0, -32602},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := append([]uint16(nil), tt.supported...)
			got, rpcErr := NegotiateProtocolVersion(json.RawMessage(tt.params), tt.supported)
			if got != tt.want {
				t.Fatalf("version = %d, want %d", got, tt.want)
			}
			if tt.code == 0 && rpcErr != nil {
				t.Fatalf("unexpected error: %v", rpcErr)
			}
			if tt.code != 0 && (rpcErr == nil || rpcErr.Code != tt.code) {
				t.Fatalf("error = %v, want code %d", rpcErr, tt.code)
			}
			if !reflect.DeepEqual(before, tt.supported) {
				t.Fatal("mutated supported versions")
			}
		})
	}
}

func TestUnsupportedProtocolVersionData(t *testing.T) {
	_, rpcErr := NegotiateProtocolVersion(json.RawMessage(`{"protocolVersion":0,"info":false}`), []uint16{2, 1, 2})
	raw, err := json.Marshal(rpcErr)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Code int `json:"code"`
		Data struct {
			Requested uint16   `json:"requested"`
			Supported []uint16 `json:"supported"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Code != -32022 || got.Data.Requested != 0 || !reflect.DeepEqual(got.Data.Supported, []uint16{1, 2}) {
		t.Fatalf("unsupported version response = %s", raw)
	}
}

func TestVersionNegotiationThroughNativeTransport(t *testing.T) {
	tests := []struct {
		name      string
		supported []uint16
		requested uint16
		want      uint16
		code      int
	}{
		{"dual v1", []uint16{1, 2}, 1, 1, 0},
		{"dual v2", []uint16{1, 2}, 2, 2, 0},
		{"future request", []uint16{1, 2}, 3, 2, 0},
		{"fallback", []uint16{1}, 2, 1, 0},
		{"unsupported", []uint16{2}, 1, 0, -32022},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewServer(AdapterInfo{Name: "negotiation-fixture"}, WithInitializeHandler(func(params json.RawMessage) (any, *RPCError) {
				selected, rpcErr := NegotiateProtocolVersion(params, tt.supported)
				if rpcErr != nil {
					return nil, rpcErr
				}
				// This fixture tests selection only. Real implementations validate and
				// dispatch the selected version's complete initialization contract.
				return map[string]any{"protocolVersion": selected}, nil
			}))
			input := fmt.Sprintf("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":%d}}\n", tt.requested)
			var output bytes.Buffer
			if err := server.Serve(strings.NewReader(input), &output); err != nil {
				t.Fatal(err)
			}
			var reply struct {
				Result struct {
					ProtocolVersion uint16 `json:"protocolVersion"`
				} `json:"result"`
				Error *RPCError `json:"error"`
			}
			if err := json.Unmarshal(output.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			if tt.code != 0 {
				if reply.Error == nil || reply.Error.Code != tt.code {
					t.Fatalf("response = %s", output.Bytes())
				}
			} else if reply.Error != nil || reply.Result.ProtocolVersion != tt.want {
				t.Fatalf("response = %s", output.Bytes())
			}
		})
	}
}

func TestUnsupportedProtocolVersionEmptySupportedData(t *testing.T) {
	_, rpcErr := NegotiateProtocolVersion(json.RawMessage(`{"protocolVersion":2}`), nil)
	raw, err := json.Marshal(rpcErr)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Data struct {
			Supported json.RawMessage `json:"supported"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if string(got.Data.Supported) != "[]" {
		t.Fatalf("supported versions = %s, want []", got.Data.Supported)
	}
}
