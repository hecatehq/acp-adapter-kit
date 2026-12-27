package v2

import (
	"encoding/json"
	"testing"
)

func TestFormNumbersAreExactAndBounded(t *testing.T) {
	var form formSchema
	if err := json.Unmarshal([]byte(`{"type":"object","properties":{"n":{"type":"integer","minimum":-9007199254740992,"maximum":9007199254740992},"p":{"type":"number","maximum":0.1}}}`), &form); err != nil || !form.valid() {
		t.Fatal("invalid fixture", err)
	}
	for _, test := range []struct {
		key, raw string
		ok       bool
	}{
		{"n", "1.99999999999999999999", false}, {"n", "2.0", true}, {"n", "200e-2", true}, {"n", "1e-400", false},
		{"n", "9007199254740992", true}, {"n", "9007199254740993", false}, {"n", "-9007199254740993", false},
		{"p", "0.1", true}, {"p", "0.10000000000000000001", false}, {"p", "1e999999999", false}, {"p", `"0.1"`, false},
	} {
		if got := form.accepts(map[string]json.RawMessage{test.key: json.RawMessage(test.raw)}); got != test.ok {
			t.Errorf("%s=%s accepted %v", test.key, test.raw, got)
		}
	}
}
