package cepp

import (
	"strings"
	"testing"
)

func TestPolicyDescription(t *testing.T) {
	const good = `{"model":{"mode":"enum","values":["alpha","beta"],"default":"alpha"},"effort":{"mode":"unsupported","values":[]},"effort_by_model":{"beta":{"mode":"enum","values":["low","high"]}},"source":"help"}`
	var d DescribePolicyResult
	if DecodeObject([]byte(good), &d) != nil || d.Validate() != nil {
		t.Fatalf("valid declaration rejected %+v", d)
	}
	if d.Model.Accepts("Beta") || d.EffortFor("").Accepts("low") || !d.EffortFor("beta").Accepts("high") || d.EffortFor("beta").Accepts("medium") {
		t.Fatal("per-model constraints failed")
	}
	d.Model = PolicyRule{Mode: "fixed", Values: []string{"beta"}}
	if d.Validate() != nil || !d.EffortFor("").Accepts("low") || !d.EffortFor("").Accepts("") {
		t.Fatal("fixed and omitted values failed")
	}
	for _, mode := range []string{"unknown", "passthrough"} {
		r := PolicyRule{Mode: mode, Values: []string{}}
		if !r.valid() || !r.Accepts("future-model") {
			t.Errorf("open rule rejected %s", mode)
		}
	}
	for _, tc := range []struct{ name, old, replacement string }{
		{"missing values", `,"values":[]`, ""},
		{"null values", `"values":[]`, `"values":null`},
		{"empty id", `"low"`, `""`},
		{"unsafe id", `"low"`, `"$(cmd)"`},
		{"id too long", "high", strings.Repeat("x", 129)},
		{"too many ids", `"low"`, strings.Repeat(`"id",`, 128) + `"more"`},
		{"duplicate", `"low"`, `"high"`},
		{"missing source", `,"source":"help"`, ""},
		{"remote claim", "help", "live"},
		{"missing map", `,"effort_by_model":{"beta":{"mode":"enum","values":["low","high"]}}`, ""},
		{"null map", `{"beta":{"mode":"enum","values":["low","high"]}}`, "null"},
		{"dangling model", `"beta":`, `"gamma":`},
		{"fixed multiple", "enum", "fixed"},
		{"wrong mode", "enum", "open"},
		{"bad default", `"default":"alpha"`, `"default":"other"`},
		{"null default", `"default":"alpha"`, `"default":null`},
		{"empty default", `"default":"alpha"`, `"default":""`},
		{"enum empty", "unsupported", "enum"},
		{"unsupported values", `"values":[]`, `"values":["high"]`},
		{"unknown key", `"low","high"]`, `"low","high"],"extra":1`},
		{"duplicate key", `"low","high"]`, `"low","high"],"mode":"enum"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bad DescribePolicyResult
			wire := strings.Replace(good, tc.old, tc.replacement, 1)
			if wire == good || (DecodeObject([]byte(wire), &bad) == nil && bad.Validate() == nil) {
				t.Fatalf("expected rejection for %s", wire)
			}
		})
	}
}
