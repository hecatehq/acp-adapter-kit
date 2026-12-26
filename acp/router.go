package acp

import (
	"bytes"
	"encoding/json"
	"strings"
)

// ProtocolFactory creates a version-specific implementation for one connection.
// A repeated initialization creates a fresh candidate. A failed initialization
// leaves the last successful implementation in place.
type ProtocolFactory func() *Server

// NewProtocolRouter serves explicit protocol implementations on the native
// transport. Each factory must initialize and implement only its registered
// version. A fresh implementation is selected for each connection.
func NewProtocolRouter(implementations map[uint16]ProtocolFactory) *Server {
	server := NewServer(AdapterInfo{})
	server.protocols = make(map[uint16]ProtocolFactory, len(implementations))
	for version, factory := range implementations {
		if factory != nil {
			server.protocols[version] = factory
		}
	}
	return server
}

type protocolConnection struct {
	factories map[uint16]ProtocolFactory
	selected  *Server
	used      bool
	version   uint16
}

func (p *protocolConnection) initialize(req request) response {
	if req.JSONRPC != "2.0" {
		return errorResponse(req.ID, -32600, "Invalid request", "jsonrpc must be 2.0")
	}
	if p.used {
		return errorResponse(req.ID, -32600, "Invalid request", "initialize cannot follow another request")
	}
	version, rpcErr := NegotiateProtocolVersion(req.Params, p.supportedVersions())
	if rpcErr != nil {
		return response{JSONRPC: "2.0", ID: req.ID, Error: rpcErr}
	}
	candidate := p.factories[version]()
	if candidate == nil || candidate.protocols != nil {
		return errorResponse(req.ID, -32603, "Internal error", "protocol factory must return a version-specific server")
	}
	accepted := false
	defer func() {
		if !accepted && candidate != p.selected {
			candidate.cleanupConnection()
		}
	}()
	reply := candidate.handle(nil, req)
	if reply.Error != nil {
		return reply
	}
	raw, err := json.Marshal(reply.Result)
	if err != nil {
		return errorResponse(req.ID, -32603, "Internal error", "invalid initialize response")
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(raw, &result) != nil {
		return errorResponse(req.ID, -32603, "Internal error", "invalid initialize response")
	}
	actual, valid := parseProtocolVersion(result["protocolVersion"])
	if !valid || actual != version {
		return errorResponse(req.ID, -32603, "Internal error", "initialize response selected an unexpected protocol version")
	}
	if p.selected != nil && p.selected != candidate {
		p.selected.cleanupConnection()
	}
	accepted = true
	p.selected = candidate
	p.version = version
	return reply
}

// validateProtocolEnvelope applies the v2 router's JSON-RPC envelope rules while
// legacy standalone servers retain their existing framing behavior.
func (p *protocolConnection) validateEnvelope(msg *message) *RPCError {
	invalid := func() *RPCError { return &RPCError{Code: -32600, Message: "Invalid request"} }
	var fields map[string]json.RawMessage
	if json.Unmarshal(msg.raw, &fields) != nil || fields == nil {
		msg.ID = nil
		return invalid()
	}
	msg.ID = nil
	version := p.version
	var method string
	_ = json.Unmarshal(fields["method"], &method)
	if method == "initialize" && !p.used {
		candidate, rpcErr := NegotiateProtocolVersion(fields["params"], p.supportedVersions())
		if rpcErr == nil {
			version = candidate
		}
	}
	if id, present := fields["id"]; present {
		text := bytes.TrimSpace(id)
		if len(text) == 0 {
			return invalid()
		}
		if text[0] != '"' {
			absolute := strings.TrimPrefix(string(text), "-")
			limit := uint64(9007199254740991)
			if version == 1 {
				limit = 1<<63 - 1
				if text[0] == '-' {
					limit++
				}
			}
			if _, valid := parseUnsignedJSONInteger(json.RawMessage(absolute), limit); !valid {
				return invalid()
			}
		}
		msg.ID = &id
	}
	var protocol string
	if json.Unmarshal(fields["jsonrpc"], &protocol) != nil || protocol != "2.0" {
		return invalid()
	}
	msg.JSONRPC = protocol
	msg.Method = ""
	msg.methodPresent = false
	if method, present := fields["method"]; present {
		msg.methodPresent = true
		if len(method) == 0 || bytes.Equal(bytes.TrimSpace(method), []byte("null")) || json.Unmarshal(method, &msg.Method) != nil {
			return invalid()
		}
		if fields["result"] != nil || fields["error"] != nil {
			return invalid()
		}
	} else if msg.ID == nil || (fields["result"] == nil) == (fields["error"] == nil) {
		return invalid()
	}
	msg.Params = fields["params"]
	msg.Result = fields["result"]
	msg.Error = nil
	if rawError, present := fields["error"]; present {
		var valid bool
		msg.Error, valid = decodeProtocolError(rawError)
		if !valid {
			return invalid()
		}
	}
	return nil
}

func decodeProtocolError(raw json.RawMessage) (*RPCError, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, false
	}
	codeText := strings.TrimSpace(string(fields["code"]))
	negative := strings.HasPrefix(codeText, "-")
	limit := uint64(int(^uint(0) >> 1))
	if negative {
		limit++
	}
	magnitude, valid := parseUnsignedJSONInteger(json.RawMessage(strings.TrimPrefix(codeText, "-")), limit)
	if !valid {
		return nil, false
	}
	code := int(magnitude)
	if negative && magnitude > 0 {
		// Subtract before conversion so the minimum signed integer is representable.
		code = -int(magnitude-1) - 1
	}
	messageRaw := bytes.TrimSpace(fields["message"])
	if len(messageRaw) == 0 || messageRaw[0] != '"' {
		return nil, false
	}
	var text string
	if json.Unmarshal(messageRaw, &text) != nil {
		return nil, false
	}
	result := &RPCError{Code: code, Message: text}
	if data, present := fields["data"]; present {
		result.Data = data
	}
	return result, true
}

func (p *protocolConnection) supportedVersions() []uint16 {
	versions := make([]uint16, 0, len(p.factories))
	for version := range p.factories {
		versions = append(versions, version)
	}
	return versions
}
