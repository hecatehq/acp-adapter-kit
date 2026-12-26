package v2

import (
	"bytes"
	"encoding/json"
	"path/filepath"

	"github.com/hecatehq/acp-adapter-kit/acp"
)

func invalidParams(message string) *acp.RPCError {
	return &acp.RPCError{Code: -32602, Message: "Invalid params", Data: message}
}
func requestCancelled() *acp.RPCError {
	return &acp.RPCError{Code: -32800, Message: "Request cancelled"}
}
func unknownSession(id string) *acp.RPCError {
	return &acp.RPCError{Code: -32002, Message: "Unknown session", Data: map[string]any{"sessionId": id}}
}

func syncFailure() *acp.RPCError {
	return &acp.RPCError{Code: -32603, Message: "Unable to synchronize session"}
}

func presentValue(raw json.RawMessage) bool {
	return len(raw) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func requestFields(raw json.RawMessage, optional bool) (map[string]json.RawMessage, *acp.RPCError) {
	if len(raw) == 0 && optional {
		return map[string]json.RawMessage{}, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, invalidParams("params must be an object")
	}
	return fields, nil
}

func requiredString(fields map[string]json.RawMessage, name string) (string, bool) {
	var value string
	raw := fields[name]
	valid := presentValue(raw) && json.Unmarshal(raw, &value) == nil
	return value, valid
}

func sessionID(raw json.RawMessage) (string, *acp.RPCError) {
	fields, rpcErr := requestFields(raw, false)
	if rpcErr != nil {
		return "", rpcErr
	}
	id, valid := requiredString(fields, "sessionId")
	if !valid {
		return "", invalidParams("sessionId is required")
	}
	return id, nil
}

func sessionSetupFields(raw json.RawMessage) (map[string]json.RawMessage, *acp.RPCError) {
	fields, rpcErr := requestFields(raw, false)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cwd, valid := requiredString(fields, "cwd")
	if !valid || !filepath.IsAbs(cwd) {
		return nil, invalidParams("cwd must be an absolute path")
	}
	if presentValue(fields["mcpServers"]) {
		var servers []json.RawMessage
		if json.Unmarshal(fields["mcpServers"], &servers) != nil || len(servers) > 0 {
			return nil, invalidParams("MCP transports are not supported by this session manager")
		}
	}
	if presentValue(fields["configOptions"]) {
		var options []json.RawMessage
		if json.Unmarshal(fields["configOptions"], &options) != nil {
			return nil, invalidParams("configOptions must be an array")
		}
		for _, option := range options {
			if !validInitialConfig(option) {
				return nil, invalidParams("unsupported or malformed initial config value")
			}
		}
	}
	if presentValue(fields["systemPrompt"]) {
		return nil, invalidParams("systemPrompt is not supported by this session manager")
	}
	return fields, nil
}

func cloneContent(content []json.RawMessage) []json.RawMessage {
	result := make([]json.RawMessage, len(content))
	for i, value := range content {
		result[i] = append(json.RawMessage(nil), value...)
	}
	return result
}

func validInitialConfig(raw json.RawMessage) bool {
	fields, rpcErr := requestFields(raw, false)
	if rpcErr != nil {
		return false
	}
	if _, valid := requiredString(fields, "configId"); !valid {
		return false
	}
	kind, valid := requiredString(fields, "type")
	if !valid {
		return false
	}
	switch kind {
	case "id":
		_, valid = requiredString(fields, "value")
		return valid
	case "boolean":
		var value bool
		return presentValue(fields["value"]) && json.Unmarshal(fields["value"], &value) == nil
	default:
		return false
	}
}
