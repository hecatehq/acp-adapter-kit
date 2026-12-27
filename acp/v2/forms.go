package v2

import (
	"encoding/json"
	"math"
	"slices"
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
	Minimum, Maximum                         *float64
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
		case "integer", "number", "boolean":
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
			var v float64
			if json.Unmarshal(raw, &v) != nil || p.Type == "integer" && math.Trunc(v) != v || p.Minimum != nil && v < *p.Minimum || p.Maximum != nil && v > *p.Maximum {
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
