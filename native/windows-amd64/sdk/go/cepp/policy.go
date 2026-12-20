package cepp

import (
	"encoding/json"
	"encoding/json/jsontext"
	"regexp"
	"slices"
)

// DescribePolicyParams contains local adapter inputs only. CLIVersion is the
// normalized semantic version of the target, verified by the Host.
type DescribePolicyParams struct {
	Config     json.RawMessage `json:"config"`
	CLIVersion string          `json:"cli_version"`
	AuthMode   AuthMode        `json:"auth_mode"`
}

func (p DescribePolicyParams) Validate() error {
	raw := jsontext.Value(p.Config)
	if _, err := ParseSemVer(p.CLIVersion); err != nil || len(p.CLIVersion) > 256 || !p.AuthMode.Valid() || raw.Kind() != '{' || !raw.IsValid() {
		return ErrInvalidBody
	}
	return nil
}

type DescribePolicyResult struct {
	Model         PolicyRule            `json:"model"`
	Effort        PolicyRule            `json:"effort"`
	EffortByModel map[string]PolicyRule `json:"effort_by_model"`
	Source        string                `json:"source"`
}

// PolicyRule describes accepted overrides. Values on passthrough are examples.
// An absent default leaves the native default unspecified, except for fixed.
type PolicyRule struct {
	Mode    string   `json:"mode"`
	Values  []string `json:"values"`
	Default string   `json:"default,omitzero"`
}

// An explicit empty or null default must not be confused with an omitted one.
func (r *PolicyRule) UnmarshalJSON(raw []byte) error {
	var wire struct {
		Mode    string          `json:"mode"`
		Values  []string        `json:"values"`
		Default json.RawMessage `json:"default"`
	}
	if DecodeObject(raw, &wire) != nil {
		return ErrInvalidBody
	}
	var value string
	if wire.Default != nil && (json.Unmarshal(wire.Default, &value) != nil || value == "") {
		return ErrInvalidBody
	}
	*r = PolicyRule{Mode: wire.Mode, Values: wire.Values, Default: value}
	return nil
}

// Accepts checks a single override against a validated rule. An empty string
// means no override. An open rule does not imply upstream availability.
func (r PolicyRule) Accepts(value string) bool {
	if value == "" {
		return true
	}
	switch r.Mode {
	case "passthrough", "unknown":
		return true
	case "fixed", "enum":
		return slices.Contains(r.Values, value)
	}
	return false
}

func (d DescribePolicyResult) EffortFor(model string) PolicyRule {
	if model == "" {
		model = d.Model.Default
		if d.Model.Mode == "fixed" && len(d.Model.Values) == 1 {
			model = d.Model.Values[0]
		}
	}
	if rule, ok := d.EffortByModel[model]; ok {
		return rule
	}
	return d.Effort
}

var policyID = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:/+@#-]{0,127}$`)

func (r PolicyRule) valid() bool {
	if r.Values == nil || len(r.Values) > 128 {
		return false
	}
	switch r.Mode {
	case "fixed":
		if len(r.Values) != 1 {
			return false
		}
	case "enum":
		if len(r.Values) == 0 {
			return false
		}
	case "passthrough":
	case "unsupported", "unknown":
		return len(r.Values) == 0 && r.Default == ""
	default:
		return false
	}
	seen := make(map[string]bool, len(r.Values))
	for _, v := range r.Values {
		if seen[v] || !policyID.MatchString(v) {
			return false
		}
		seen[v] = true
	}
	return r.Default == "" || seen[r.Default]
}

func (d DescribePolicyResult) Validate() error {
	switch d.Source {
	case "adapter", "help", "local_enum":
	default:
		return ErrInvalidBody
	}
	if !d.Model.valid() || !d.Effort.valid() || d.EffortByModel == nil || len(d.EffortByModel) > 128 {
		return ErrInvalidBody
	}
	for model, rule := range d.EffortByModel {
		if !slices.Contains(d.Model.Values, model) || !rule.valid() {
			return ErrInvalidBody
		}
	}
	return nil
}
