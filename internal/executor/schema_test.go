package executor

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateJSONPayload(t *testing.T) {
	for _, tc := range []struct {
		name, data, want string
		limit            int
	}{
		{name: "object at limit", data: " \n{\"ok\": true}\r\t", want: `{"ok": true}`, limit: 16},
		{name: "array", data: "[]", want: "[]", limit: 2},
		{name: "null", data: "null", want: "null", limit: 4},
		{name: "number", data: "1e999999", want: "1e999999", limit: 8},
		{name: "string", data: "\"valid\"", want: "\"valid\"", limit: 7},
		{name: "too large with whitespace", data: " {} ", limit: 3},
		{name: "zero byte limit", data: "{}", limit: 0},
		{name: "negative limit", data: "{}", limit: -1},
		{name: "empty", limit: 10},
		{name: "whitespace only", data: "\n\t ", limit: 10},
		{name: "unfinished", data: "{\"ok\":", limit: 10},
		{name: "trailing value", data: "{}\n[]", limit: 10},
		{name: "trailing garbage", data: "{}oops", limit: 10},
		{name: "non-JSON whitespace", data: "\u00a0{}", limit: 10},
		{name: "invalid UTF-8", data: "\"\xff\"", limit: 10},
		{name: "duplicate root keys", data: `{"x":1,"x":2}`, limit: 32},
		{name: "duplicate nested keys", data: `[{"x":1,"\u0078":2}]`, limit: 32},
		{name: "same key in distinct objects", data: `[{"x":1},{"x":2}]`, want: `[{"x":1},{"x":2}]`, limit: 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateJSONPayload([]byte(tc.data), tc.limit)
			if (err == nil) != (tc.want != "") || string(got) != tc.want {
				t.Fatalf("ValidateJSONPayload = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestValidateOutputSchema(t *testing.T) {
	for _, tc := range []struct {
		name, schema string
		valid        bool
	}{
		{"empty object", "{}", true},
		{"metadata", `{"$schema":"https://json-schema.org/draft/2020-12/schema","title":"Review","type":"object"}`, true},
		{"boolean subschemas", `{"properties":{"x":true},"items":false,"additionalProperties":false}`, true},
		{"required without properties", `{"required":["x"]}`, true},
		{"empty input", "", false},
		{"trailing value", "{} true", false},
		{"null root", "null", false},
		{"boolean root", "true", false},
		{"array root", "[]", false},
		{"unknown type", `{"type":"int"}`, false},
		{"empty union", `{"type":[]}`, false},
		{"mixed union", `{"type":["string",null]}`, false},
		{"duplicate union members", `{"type":["string","string"]}`, false},
		{"null properties", `{"properties":null}`, false},
		{"nested malformed schema", `{"properties":{"x":{"items":5}}}`, false},
		{"duplicate root keywords", `{"type":"number","type":"string"}`, false},
		{"duplicate nested keywords", `{"properties":{"x":{"type":"number","type":"string"}}}`, false},
		{"duplicate keys in metadata", `{"examples":[{"x":1,"x":2}]}`, false},
		{"invalid required", `{"required":[true]}`, false},
		{"duplicate required", `{"required":["x","x"]}`, false},
		{"invalid additionalProperties", `{"additionalProperties":"false"}`, false},
		{"invalid enum", `{"enum":"x"}`, false},
		{"empty enum", `{"enum":[]}`, false},
		{"tuple items outside subset", `{"items":[{}]}`, false},
		{"unsupported assertion", `{"pattern":"x"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateOutputSchema(json.RawMessage(tc.schema)); (err == nil) != tc.valid {
				t.Fatalf("ValidateOutputSchema(%s) = %v, valid = %t", tc.schema, err, tc.valid)
			}
		})
	}
}

func TestValidateStructuredOutput(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"properties": {
			"verdict": {"type":"string","enum":["accept","revise"]},
			"notes": {"type":["string","null"]},
			"findings": {"type":"array","items":{
				"type":"object","properties":{"line":{"type":"integer"},"resolved":{"type":"boolean"}},
				"required":["line","resolved"],"additionalProperties":false
			}}
		},
		"required": ["verdict","notes","findings"],
		"additionalProperties": false
	}`)
	for _, tc := range []struct {
		name, payload, errorText string
	}{
		{"nullable and integer exponent", `{"verdict":"accept","notes":null,"findings":[{"line":1.25e2,"resolved":true}]}`, ""},
		{"string in union", `{"verdict":"revise","notes":"Check this","findings":[]}`, ""},
		{"missing required", `{"verdict":"accept","findings":[]}`, `$["notes"] is required`},
		{"invalid enum value", `{"verdict":"unknown","notes":null,"findings":[]}`, `$["verdict"] must match a value in enum`},
		{"wrong union member", `{"verdict":"accept","notes":false,"findings":[]}`, `$["notes"] must have type string or null`},
		{"wrong array entry", `{"verdict":"accept","notes":null,"findings":[7]}`, `$["findings"][0] must have type object`},
		{"fraction in integer field", `{"verdict":"accept","notes":null,"findings":[{"line":2e-1,"resolved":true}]}`, `$["findings"][0]["line"] must have type integer`},
		{"additional property", `{"verdict":"accept","notes":null,"findings":[],"extra":42}`, "$[additional property] is disallowed"},
		{"invalid syntax", `{"verdict":`, "single valid UTF-8 JSON value"},
		{"duplicate nested payload keys", `{"verdict":"accept","notes":null,"findings":[{"line":2,"line":3,"resolved":true}]}`, "unique object keys"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateStructuredOutput(schema, json.RawMessage(tc.payload))
			if tc.errorText == "" {
				if err != nil {
					t.Fatalf("ValidateStructuredOutput: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.errorText) {
				t.Fatalf("ValidateStructuredOutput = %v, want %q", err, tc.errorText)
			}
		})
	}
}

func TestDecodeJSONValuePreservesNumberTokens(t *testing.T) {
	const raw = `[9007199254740993,1e999999,1.25e2,-2e-99999999999999999999]`
	value, err := decodeJSONValue([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	numbers, ok := value.([]any)
	if !ok || len(numbers) != 4 {
		t.Fatalf("decodeJSONValue = %#v, want four numbers", value)
	}
	for i, want := range []json.Number{"9007199254740993", "1e999999", "1.25e2", "-2e-99999999999999999999"} {
		if got, ok := numbers[i].(json.Number); !ok || got != want {
			t.Errorf("number %d = %#v, want %q", i, numbers[i], want)
		}
	}
}

func TestStructuredOutputSchemaKeywordSemantics(t *testing.T) {
	for _, tc := range []struct {
		name, schema, payload string
		valid                 bool
	}{
		{"additional allowed by default", `{"properties":{}}`, `{"extra":42}`, true},
		{"additional property schema", `{"additionalProperties":{"type":"number"}}`, `{"extra":1.5}`, true},
		{"additional property mismatch", `{"additionalProperties":{"type":"number"}}`, `{"extra":null}`, false},
		{"keywords apply to relevant types", `{"required":["x"],"items":false}`, "false", true},
		{"boolean array items", `{"items":false}`, "[null]", false},
		{"enum exact numeric comparison", `{"enum":[9007199254740993]}`, "9007199254740992", false},
		{"enum matches equivalent numeric exponent", `{"enum":[1e1000000000]}`, "100e999999998", true},
		{"enum compares nested arrays and objects", `{"enum":[{"a":[false,null,-0],"b":1}]}`, `{"b":1.0,"a":[false,null,0e-99]}`, true},
		{"enum distinguishes key sets", `{"enum":[{"a":null}]}`, `{"b":null}`, false},
		{"enum distinguishes JSON types", `{"enum":[0,"0",null]}`, "false", false},
		{"malformed schema", `{"items":null}`, "[]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateStructuredOutput(json.RawMessage(tc.schema), json.RawMessage(tc.payload)); (err == nil) != tc.valid {
				t.Fatalf("ValidateStructuredOutput = %v, valid = %t", err, tc.valid)
			}
		})
	}
}

func TestValidateOutputRequest(t *testing.T) {
	capable := Capabilities{OutputSchema: true}
	valid := json.RawMessage(`{"type":"string"}`)
	invalid := json.RawMessage(`{"type":5}`)
	for _, tc := range []struct {
		name     string
		caps     Capabilities
		schema   json.RawMessage
		required bool
		kind     FailureKind
		outcome  OutcomeStatus
	}{
		{"required unsupported takes precedence", Capabilities{}, invalid, true, FailurePolicyUnsupported, OutcomePolicyUnsupported},
		{"required empty", capable, json.RawMessage(" \r\n\t"), true, FailureEnvError, OutcomeFailed},
		{"required malformed", capable, invalid, true, FailureEnvError, OutcomeFailed},
		{"optional malformed", Capabilities{}, invalid, false, FailureEnvError, OutcomeFailed},
		{"optional absent", Capabilities{}, nil, false, FailureNone, ""},
		{"optional valid without capability", Capabilities{}, valid, false, FailureNone, ""},
		{"required valid", capable, valid, true, FailureNone, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOutputRequest(tc.caps, tc.schema, tc.required)
			if tc.kind != FailureNone {
				assertProcessFailure(t, err, tc.outcome, tc.kind, nil)
			} else if err != nil {
				t.Fatalf("ValidateOutputRequest: %v", err)
			}
		})
	}
}

func TestRedactorAgentOutput(t *testing.T) {
	const secret = "secret \"quoted\"\n\\value"
	r := NewRedactor(map[string]string{"API_TOKEN": secret})
	const raw = `{"notes":["prefix secret \"quoted\"\n\\value suffix",{"nested secret \"quoted\"\n\\value":"secret \"quoted\"\n\\value"}],"text":"keep \"quotes\"\n","count":9007199254740993,"flag":true,"optional":null}`
	output := AgentOutput{Text: secret, Structured: json.RawMessage(raw)}
	got := r.AgentOutput(output)
	if got.Text != "[REDACTED]" || output.Text != secret || string(output.Structured) != raw {
		t.Fatalf("unexpected text or mutated input: %+v, %+v", got, output)
	}
	const want = `{"count":9007199254740993,"flag":true,"notes":["prefix [REDACTED] suffix",{"nested [REDACTED]":"[REDACTED]"}],"optional":null,"text":"keep \"quotes\"\n"}`
	if !json.Valid(got.Structured) || string(got.Structured) != want {
		t.Fatalf("structured = %s, want %s", got.Structured, want)
	}
	got = r.AgentOutput(AgentOutput{Structured: json.RawMessage(`"secret \"quoted\"\n\\value"`)})
	if string(got.Structured) != `"[REDACTED]"` {
		t.Fatalf("root string = %q", got.Structured)
	}
	for _, raw := range []string{"{ malformed", `{"repeat":1,"repeat":2}`} {
		for _, redactor := range []Redactor{{}, r} {
			got := redactor.AgentOutput(AgentOutput{Structured: json.RawMessage(raw)})
			if got.Structured != nil {
				t.Fatalf("exposed invalid structured output: %s", got.Structured)
			}
		}
	}
}

func TestRedactorAgentOutputDiscardsCollidingKeys(t *testing.T) {
	redactor := NewRedactor(map[string]string{"FIRST_TOKEN": "alpha", "SECOND_TOKEN": "beta"})
	for _, tc := range []struct {
		name, raw string
	}{
		{"redacted and unchanged key", `{"alpha":null,"[REDACTED]":1}`},
		{"two redacted keys in a nested object", `{"items":[{"prefix alpha":1,"prefix beta":2}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := redactor.AgentOutput(AgentOutput{Text: "token alpha", Structured: json.RawMessage(tc.raw)})
			if got.Structured != nil || got.Text != "token [REDACTED]" {
				t.Fatalf("AgentOutput = %+v, want redacted text and nil structured output", got)
			}
		})
	}
}
