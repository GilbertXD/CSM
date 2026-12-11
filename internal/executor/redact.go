package executor

import (
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/internal/executor/isolation"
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

// Redactor replaces credential values in text and agent output. It is safe for
// concurrent use.
type Redactor struct {
	replacer *strings.Replacer
}

func NewRedactor(env map[string]string) Redactor {
	var secrets []string
	for name, value := range env {
		if sensitiveEnvName(name) {
			secrets = append(secrets, value)
		}
	}
	return NewRedactorForValues(secrets)
}

// NewLaunchRedactor treats every value granted to the adapter via launch_env
// as sensitive. When provided, authSource supplies additional credential values.
func NewLaunchRedactor(launchEnv map[string]string, authSource string) (Redactor, error) {
	secrets := slices.Collect(maps.Values(launchEnv))
	if authSource != "" {
		values, err := isolation.ExtractSecretValues(authSource)
		if err != nil {
			return Redactor{}, err
		}
		secrets = append(secrets, values...)
	}
	return NewRedactorForValues(secrets), nil
}

// NewRedactorForValues treats every supplied value as sensitive, regardless of
// how it was named in the launch environment.
func NewRedactorForValues(secrets []string) Redactor {
	values := make(map[string]struct{})
	for _, value := range secrets {
		if value != "" {
			values[value] = struct{}{}
		}
	}
	secrets = slices.Sorted(maps.Keys(values))
	sort.SliceStable(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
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

// AgentOutput redacts text and structured keys and string values before exposing
// the output to callers. Malformed or ambiguous structured data is discarded.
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
	if err != nil {
		return result
	}
	if redacted, ok := r.redactJSONValue(value); ok {
		result.Structured, _ = json.Marshal(redacted)
	}
	return result
}

func (r Redactor) redactJSONValue(value any) (any, bool) {
	switch value := value.(type) {
	case string:
		return r.String(value), true
	case json.Number:
		if r.String(value.String()) != value.String() {
			return "[REDACTED]", true
		}
		return value, true
	case []any:
		for i, item := range value {
			redacted, ok := r.redactJSONValue(item)
			if !ok {
				return nil, false
			}
			value[i] = redacted
		}
		return value, true
	case map[string]any:
		object := make(map[string]any, len(value))
		for _, key := range slices.Sorted(maps.Keys(value)) {
			redactedKey := r.String(key)
			if _, exists := object[redactedKey]; exists || !utf8.ValidString(redactedKey) {
				return nil, false
			}
			redacted, ok := r.redactJSONValue(value[key])
			if !ok {
				return nil, false
			}
			object[redactedKey] = redacted
		}
		return object, true
	default:
		return value, true
	}
}
