// Package v2 contains opt-in ACP v2 initialization shapes. Session handlers
// remain the responsibility of the version-specific implementation.
package v2

import (
	"encoding/json"
	"strconv"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

const ProtocolVersion uint16 = 2

// Implementation identifies a peer. Name and Version are required on the wire.
type Implementation struct {
	Name    string                     `json:"name"`
	Version string                     `json:"version"`
	Title   *string                    `json:"title,omitempty"`
	Meta    map[string]json.RawMessage `json:"_meta,omitempty"`
}

// Capabilities preserves capability objects, including future extensions.
// Implementations must interpret support markers according to their schema.
type Capabilities map[string]json.RawMessage

type InitializeRequest struct {
	ProtocolVersion uint16 `json:"protocolVersion"`
	// Info can be nil when an unknown newer request's identity could not be
	// parsed. For a v2 request, a valid identity is required.
	Info         *Implementation            `json:"info"`
	Capabilities Capabilities               `json:"capabilities,omitempty"`
	Meta         map[string]json.RawMessage `json:"_meta,omitempty"`
}

type InitializeOptions struct {
	Capabilities Capabilities `json:"capabilities,omitempty"`
	// Advertising authentication requires auth/login and auth/logout handlers.
	AuthMethods []json.RawMessage          `json:"authMethods,omitempty"`
	Meta        map[string]json.RawMessage `json:"_meta,omitempty"`
}

type InitializeResponse struct {
	ProtocolVersion uint16         `json:"protocolVersion"`
	Info            Implementation `json:"info"`
	InitializeOptions
}

type InitializeHandler func(InitializeRequest) (InitializeOptions, *acp.RPCError)

// NewImplementation builds v2 initialization handlers for acp.NewProtocolRouter. Pass
// session and authentication handlers through opts and advertise their matching
// capabilities from initialize. A nil initialize advertises no optional APIs.
func NewImplementation(info Implementation, initialize InitializeHandler, opts ...acp.Option) *acp.Server {
	handler := func(raw json.RawMessage) (any, *acp.RPCError) {
		params, rpcErr := DecodeInitializeRequest(raw)
		if rpcErr != nil {
			return nil, rpcErr
		}
		settings := InitializeOptions{Capabilities: Capabilities{}}
		if initialize != nil {
			settings, rpcErr = initialize(params)
			if rpcErr != nil {
				return nil, rpcErr
			}
		}
		return InitializeResponse{ProtocolVersion: ProtocolVersion, Info: info, InitializeOptions: settings}, nil
	}
	options := append([]acp.Option(nil), opts...)
	options = append(options, acp.WithInitializeHandler(handler))
	return acp.NewServer(acp.AdapterInfo{Name: info.Name, Version: info.Version}, options...)
}

// DecodeInitializeRequest validates version before identity. Optional malformed
// capability/metadata objects default to absent. A newer request may contain
// identity fields that this implementation cannot parse; those are ignored.
func DecodeInitializeRequest(raw json.RawMessage) (InitializeRequest, *acp.RPCError) {
	if _, rpcErr := acp.NegotiateProtocolVersion(raw, []uint16{ProtocolVersion}); rpcErr != nil {
		return InitializeRequest{}, rpcErr
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	// Negotiation has already proved this is an exact uint16-valued JSON
	// number, so its floating representation is exact within this small range.
	numeric, _ := strconv.ParseFloat(string(fields["protocolVersion"]), 64)
	request := InitializeRequest{ProtocolVersion: uint16(numeric)}
	info, valid := decodeImplementation(fields["info"])
	if !valid && request.ProtocolVersion == ProtocolVersion {
		return InitializeRequest{}, &acp.RPCError{Code: -32602, Message: "Invalid params", Data: "info requires string name and version fields"}
	}
	if valid {
		request.Info = &info
	}
	request.Capabilities = decodeObject(fields["capabilities"])
	request.Meta = decodeObject(fields["_meta"])
	return request, nil
}

func decodeImplementation(raw json.RawMessage) (Implementation, bool) {
	fields := decodeObject(raw)
	if fields == nil {
		return Implementation{}, false
	}
	var info Implementation
	for name, target := range map[string]*string{"name": &info.Name, "version": &info.Version} {
		value := fields[name]
		if len(value) == 0 || string(value) == "null" || json.Unmarshal(value, target) != nil {
			return Implementation{}, false
		}
	}
	var title *string
	if json.Unmarshal(fields["title"], &title) == nil {
		info.Title = title
	}
	info.Meta = decodeObject(fields["_meta"])
	return info, true
}

func decodeObject(raw json.RawMessage) map[string]json.RawMessage {
	var value map[string]json.RawMessage
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return value
}
