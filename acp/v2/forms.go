package v2

import (
	"encoding/json"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

type formSchema struct {
	Type       string
	Properties map[string]formField
	Required   []string
}
type formField struct {
	Type                                     string
	Pattern                                  json.RawMessage
	MinLength, MaxLength, MinItems, MaxItems *uint64
	Minimum, Maximum                         json.RawMessage
	Enum                                     []string
	OneOf, AnyOf                             []formChoice
	Items                                    json.RawMessage
}

type formChoice struct{ Const, Title *string }

func (f formSchema) valid() bool {
	if f.Type != "object" || f.Properties == nil {
		return false
	}
	for _, name := range f.Required {
		if _, ok := f.Properties[name]; !ok {
			return false
		}
	}
	for _, p := range f.Properties {
		if len(p.Pattern) > 0 {
			return false
		}
		switch p.Type {
		case "string":
			if (p.Enum != nil && len(p.Enum) == 0) || (p.OneOf != nil && !validChoices(p.OneOf)) || (p.OneOf != nil && p.Enum != nil) {
				return false
			}
		case "integer", "number":
			if p.Minimum != nil && formNumber(p.Minimum) == nil || p.Maximum != nil && formNumber(p.Maximum) == nil {
				return false
			}
		case "boolean":
		case "array":
			var items formField
			if json.Unmarshal(p.Items, &items) != nil {
				return false
			}
			if len(items.Pattern) > 0 || !(items.Type == "string" && len(items.Enum) > 0 || items.Type == "" && validChoices(items.AnyOf)) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validChoices(choices []formChoice) bool {
	for _, item := range choices {
		if item.Const == nil || item.Title == nil {
			return false
		}
	}
	return len(choices) > 0
}
func containsChoice(choices []formChoice, value string) bool {
	for _, item := range choices {
		if item.Const != nil && *item.Const == value {
			return true
		}
	}
	return false
}

// Bound the mantissa and exponent before allocating an exact decimal.
// Floating-point rounding could turn a fractional answer into an integer
// or admit an answer on the wrong side of a form constraint.
func formNumber(raw json.RawMessage) *big.Rat {
	if len(raw) == 0 || len(raw) > 1024 || !json.Valid(raw) {
		return nil
	}
	text := strings.TrimSpace(string(raw))
	if i := strings.IndexAny(text, "Ee"); i >= 0 {
		exponent, err := strconv.Atoi(text[i+1:])
		if err != nil || exponent < -4096 || exponent > 4096 {
			return nil
		}
	}
	v, ok := new(big.Rat).SetString(text)
	if !ok {
		return nil
	}
	return v
}

func (f formSchema) accepts(content map[string]json.RawMessage) bool {
	for _, name := range f.Required {
		if !presentValue(content[name]) {
			return false
		}
	}
	for name, raw := range content {
		p, ok := f.Properties[name]
		if !ok || !presentValue(raw) {
			return false
		}
		switch p.Type {
		case "string":
			var text string
			if json.Unmarshal(raw, &text) != nil {
				return false
			}
			n := uint64(utf8.RuneCountInString(text))
			if p.MinLength != nil && n < *p.MinLength || p.MaxLength != nil && n > *p.MaxLength || p.Enum != nil && !slices.Contains(p.Enum, text) || p.OneOf != nil && !containsChoice(p.OneOf, text) {
				return false
			}
		case "number", "integer":
			v := formNumber(raw)
			if v == nil || p.Type == "integer" && !v.IsInt() {
				return false
			}
			if p.Minimum != nil && v.Cmp(formNumber(p.Minimum)) < 0 || p.Maximum != nil && v.Cmp(formNumber(p.Maximum)) > 0 {
				return false
			}
		case "boolean":
			var value bool
			if json.Unmarshal(raw, &value) != nil {
				return false
			}
		case "array":
			var values []*string
			var items formField
			if json.Unmarshal(raw, &values) != nil || json.Unmarshal(p.Items, &items) != nil {
				return false
			}
			n := uint64(len(values))
			if p.MinItems != nil && n < *p.MinItems || p.MaxItems != nil && n > *p.MaxItems {
				return false
			}
			for _, value := range values {
				if value == nil || items.Type == "string" && !slices.Contains(items.Enum, *value) || items.Type == "" && !containsChoice(items.AnyOf, *value) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}
