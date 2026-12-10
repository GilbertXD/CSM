package executor

import (
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"strings"
)

func sensitiveEnvName(name string) bool {
	name = strings.ToUpper(name)
	for _, marker := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "AUTH", "PRIVATE"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

// NonSensitiveEnvNames is a sorted list of environment names suitable for
// metadata. It omits sensitive names and never returns any values.
func NonSensitiveEnvNames(env map[string]string) []string {
	var names []string
	for name := range env {
		if !sensitiveEnvName(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// Redactor replaces credentials drawn from sensitive environment variables. It
// is safe for concurrent use. Raw subprocess logs intentionally bypass it.
type Redactor struct {
	replacer *strings.Replacer
}

func NewRedactor(env map[string]string) Redactor {
	values := make(map[string]struct{})
	for name, value := range env {
		if value != "" && sensitiveEnvName(name) {
			values[value] = struct{}{}
		}
	}
	secrets := slices.Collect(maps.Keys(values))
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	var pairs []string
	for _, secret := range secrets {
		pairs = append(pairs, secret, "[REDACTED]")
	}
	if len(pairs) == 0 {
		return Redactor{}
	}
	return Redactor{replacer: strings.NewReplacer(pairs...)}
}

func (r Redactor) String(value string) string {
	if r.replacer == nil {
		return value
	}
	return r.replacer.Replace(value)
}

// AgentOutput redacts text and structured string values before exposing the
// output to callers. Malformed structured data is discarded.
func (r Redactor) AgentOutput(output AgentOutput) AgentOutput {
	result := AgentOutput{Text: r.String(output.Text)}
	if len(output.Structured) == 0 {
		return result
	}
	if r.replacer == nil {
		if data, err := ValidateJSONPayload(output.Structured, len(output.Structured)); err == nil {
			result.Structured = slices.Clone(data)
		}
		return result
	}
	value, err := decodeJSONValue(output.Structured)
	if err == nil {
		// The decoded value consists only of JSON types, with numbers kept as
		// json.Number so the round trip preserves their precision.
		result.Structured, _ = json.Marshal(r.redactJSONValue(value))
	}
	return result
}

func (r Redactor) redactJSONValue(value any) any {
	switch value := value.(type) {
	case string:
		return r.String(value)
	case []any:
		for i, item := range value {
			value[i] = r.redactJSONValue(item)
		}
	case map[string]any:
		for key, item := range value {
			value[key] = r.redactJSONValue(item)
		}
	}
	return value
}
