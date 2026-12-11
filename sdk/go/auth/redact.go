// Package auth provides local authentication helpers and literal credential redaction.
package auth

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"maps"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// SensitiveEnvName reports whether a name commonly denotes a credential.
func SensitiveEnvName(name string) bool {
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
		if !SensitiveEnvName(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// Redactor replaces credential values in text and agent output. It is safe for
// concurrent use.
type Redactor struct {
	replacer     *strings.Replacer
	matches      map[byte][]string
	maxSecretLen int
}

func NewRedactorFromEnv(env map[string]string) Redactor {
	var secrets []string
	for name, value := range env {
		if SensitiveEnvName(name) {
			secrets = append(secrets, value)
		}
	}
	return NewRedactorForValues(secrets)
}

// NewLaunchRedactor treats launch_env values as sensitive except for validated
// credential-free proxy settings. It collects all string values from authSource.
func NewLaunchRedactor(launchEnv map[string]string, authSource string, extra ...string) (Redactor, error) {
	return NewLaunchRedactorWithOptions(launchEnv, authSource, isolation.SecretExtractOptions{}, extra...)
}

// NewLaunchRedactorWithOptions applies explicit JSON path exclusions to authSource.
func NewLaunchRedactorWithOptions(launchEnv map[string]string, authSource string, opts isolation.SecretExtractOptions, extra ...string) (Redactor, error) {
	secrets := slices.Clone(extra)
	for name, value := range launchEnv {
		if isolation.IsProxyEnvName(name) && isolation.ValidateSafeProxyEnvValue(name, value) == nil {
			continue
		}
		secrets = append(secrets, value)
	}
	if authSource != "" {
		values, err := isolation.ExtractSecretValuesWithOptions(authSource, opts)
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
	matches := make(map[byte][]string)
	for _, secret := range secrets {
		pairs = append(pairs, secret, replacement)
		matches[secret[0]] = append(matches[secret[0]], secret)
	}
	if len(pairs) == 0 {
		return Redactor{}
	}
	return Redactor{replacer: strings.NewReplacer(pairs...), matches: matches, maxSecretLen: len(secrets[0])}
}

func (r Redactor) String(value string) string {
	if r.replacer == nil {
		return value
	}
	return r.replacer.Replace(value)
}

// AgentOutput redacts text and structured keys and string values before exposing
// the output to callers. Malformed or ambiguous structured data is discarded.
func (r Redactor) AgentOutput(output cepp.AgentOutput) cepp.AgentOutput {
	result := cepp.AgentOutput{Text: r.String(output.Text)}
	if len(output.Structured) == 0 {
		return result
	}
	if r.replacer == nil {
		if jsontext.Value(output.Structured).IsValid() {
			result.Structured = slices.Clone(bytes.Trim(output.Structured, " \t\n\r"))
		}
		return result
	}
	if !jsontext.Value(output.Structured).IsValid() {
		return result
	}
	decoder := json.NewDecoder(bytes.NewReader(output.Structured))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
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
			return replacement, true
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

// Bytes returns a redacted copy of b.
func (r Redactor) Bytes(b []byte) []byte { return []byte(r.String(string(b))) }
