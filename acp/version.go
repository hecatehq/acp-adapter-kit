package acp

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// NegotiateProtocolVersion selects the highest implemented version at or below
// the client's requested version, following ACP v2 initialization rules.
// supported must list only versions the endpoint actually implements.
//
// This examines protocolVersion before any version-specific initialization
// fields. The caller must validate the selected version's remaining parameters
// and use that version's handlers for the lifetime of the connection.
// Existing v1-only servers retain their initialization behavior unless they
// explicitly call this helper.
func NegotiateProtocolVersion(params json.RawMessage, supported []uint16) (uint16, *RPCError) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(params, &request); err != nil {
		return 0, &RPCError{Code: -32602, Message: "Invalid params", Data: "initialize params must be an object"}
	}
	requested, valid := parseProtocolVersion(request["protocolVersion"])
	if !valid {
		return 0, &RPCError{Code: -32602, Message: "Invalid params", Data: "protocolVersion must be an integer between 0 and 65535"}
	}
	versions := append([]uint16{}, supported...)
	slices.Sort(versions)
	versions = slices.Compact(versions)
	for i := len(versions) - 1; i >= 0; i-- {
		if versions[i] <= requested {
			return versions[i], nil
		}
	}
	return 0, &RPCError{
		Code: -32022, Message: "Unsupported protocol version",
		Data: map[string]any{"requested": requested, "supported": versions},
	}
}

// parseProtocolVersion evaluates decimal JSON numbers exactly. Normalizing the
// decimal coefficient avoids floating-point rounding and large exponent powers.
func parseProtocolVersion(raw json.RawMessage) (uint16, bool) {
	value, valid := parseUnsignedJSONInteger(raw, 65535)
	return uint16(value), valid
}

func parseUnsignedJSONInteger(raw json.RawMessage, maximum uint64) (uint64, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "" || (text[0] != '-' && (text[0] < '0' || text[0] > '9')) || !json.Valid(raw) {
		return 0, false
	}
	negative := strings.HasPrefix(text, "-")
	text = strings.TrimPrefix(text, "-")
	mantissa, exponentText, hasExponent := strings.Cut(strings.ToLower(text), "e")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return 0, true
	}
	if negative {
		return 0, false
	}
	beforeTrim := len(digits)
	digits = strings.TrimRight(digits, "0")
	// A trailing coefficient zero cancels one fractional decimal place.
	adjustment := int64(beforeTrim - len(digits) - len(fraction))
	var exponent int64
	if hasExponent {
		var err error
		exponent, err = strconv.ParseInt(exponentText, 10, 64)
		if err != nil {
			return 0, false
		}
	}
	// The result must be integral and have at most the allowed decimal digits. Check
	// before adding exponents so huge numeric spellings cannot overflow.
	if exponent < -adjustment || exponent > int64(len(strconv.FormatUint(maximum, 10)))-int64(len(digits))-adjustment {
		return 0, false
	}
	zeros := int(exponent + adjustment)
	value, err := strconv.ParseUint(digits+strings.Repeat("0", zeros), 10, 64)
	return value, err == nil && value <= maximum
}
