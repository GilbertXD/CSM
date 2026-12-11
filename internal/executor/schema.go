package executor

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"slices"
	"strings"
)

var errInvalidJSONPayload = errors.New("payload must contain a single valid UTF-8 JSON value with unique object keys")

// ValidateJSONPayload performs Layer 1 validation. The byte limit includes
// whitespace. The returned slice is a trimmed view of a single JSON value.
func ValidateJSONPayload(data []byte, maxBytes int) (json.RawMessage, error) {
	if maxBytes < 0 {
		return nil, errors.New("JSON payload limit must be non-negative")
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("JSON payload exceeds %d bytes", maxBytes)
	}
	if !jsontext.Value(data).IsValid() {
		return nil, errInvalidJSONPayload
	}
	return bytes.Trim(data, " \t\n\r"), nil
}

// ValidateOutputSchema checks the JSON Schema subset supported for Layer 2.
// The root must be an object. Nested schemas can also be booleans.
func ValidateOutputSchema(schema json.RawMessage) error {
	_, err := compileOutputSchema(schema)
	return err
}

// ValidateStructuredOutput applies the Layer 2 schema constraints. Callers
// should first use ValidateJSONPayload to enforce their output size limit.
func ValidateStructuredOutput(schema, payload json.RawMessage) error {
	compiled, err := compileOutputSchema(schema)
	if err != nil {
		return err
	}
	value, err := decodeJSONValue(payload)
	if err != nil {
		return err
	}
	return compiled.validate(value, "$")
}

func decodeJSONValue(data []byte) (any, error) {
	decoder := jsontext.NewDecoder(bytes.NewReader(data))
	value, err := readJSONValue(decoder)
	if err != nil {
		return nil, errInvalidJSONPayload
	}
	if _, err := decoder.ReadToken(); err != io.EOF {
		return nil, errInvalidJSONPayload
	}
	return value, nil
}

func readJSONValue(decoder *jsontext.Decoder) (any, error) {
	token, err := decoder.ReadToken()
	if err != nil {
		return nil, err
	}
	switch token.Kind() {
	case 'n':
		return nil, nil
	case 't', 'f':
		return token.Bool(), nil
	case '"':
		return token.String(), nil
	case '0':
		return json.Number(token.String()), nil
	case '[':
		items := []any{}
		for decoder.PeekKind() != ']' {
			item, err := readJSONValue(decoder)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		_, err := decoder.ReadToken()
		return items, err
	case '{':
		object := make(map[string]any)
		for {
			key, err := decoder.ReadToken()
			if err != nil {
				return nil, err
			}
			if key.Kind() == '}' {
				return object, nil
			}
			name := key.String()
			item, err := readJSONValue(decoder)
			if err != nil {
				return nil, err
			}
			object[name] = item
		}
	default:
		return nil, errInvalidJSONPayload
	}
}

type outputSchema struct {
	deny       bool
	types      []string
	properties map[string]*outputSchema
	required   []string
	additional *outputSchema
	enum       []any
	items      *outputSchema
}

func compileOutputSchema(schema json.RawMessage) (*outputSchema, error) {
	value, err := decodeJSONValue(schema)
	if err != nil {
		return nil, err
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, errors.New("output schema must be a JSON object")
	}
	return compileSchemaNode(value, "$")
}

func compileSchemaNode(value any, path string) (*outputSchema, error) {
	if allows, ok := value.(bool); ok {
		return &outputSchema{deny: !allows}, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a schema object or boolean", path)
	}
	schema := &outputSchema{}
	for _, keyword := range slices.Sorted(maps.Keys(object)) {
		entry := object[keyword]
		location := path + "." + keyword
		var err error
		switch keyword {
		case "type":
			schema.types, err = parseSchemaTypes(entry, location)
		case "properties":
			properties, ok := entry.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s must be an object", location)
			}
			schema.properties = make(map[string]*outputSchema, len(properties))
			for _, name := range slices.Sorted(maps.Keys(properties)) {
				property, err := compileSchemaNode(properties[name], propertyPath(location, name))
				if err != nil {
					return nil, err
				}
				schema.properties[name] = property
			}
		case "required":
			schema.required, err = schemaStrings(entry, location)
		case "additionalProperties":
			schema.additional, err = compileSchemaNode(entry, location)
		case "enum":
			values, ok := entry.([]any)
			if !ok || len(values) == 0 {
				return nil, fmt.Errorf("%s must be a non-empty array", location)
			}
			schema.enum = values
		case "items":
			schema.items, err = compileSchemaNode(entry, location)
		case "$schema", "$id", "$comment", "title", "description", "default", "examples":
			// Metadata does not affect output validation or trigger resolution.
		default:
			return nil, fmt.Errorf("%s is an unsupported schema keyword", location)
		}
		if err != nil {
			return nil, err
		}
	}
	return schema, nil
}

func parseSchemaTypes(value any, path string) ([]string, error) {
	var types []string
	if name, ok := value.(string); ok {
		types = []string{name}
	} else {
		var err error
		types, err = schemaStrings(value, path)
		if err != nil {
			return nil, err
		}
		if len(types) == 0 {
			return nil, fmt.Errorf("%s must include at least one type", path)
		}
	}
	for _, name := range types {
		switch name {
		case "object", "array", "string", "number", "integer", "boolean", "null":
		default:
			return nil, fmt.Errorf("%s contains an unknown JSON Schema type", path)
		}
	}
	return types, nil
}

func schemaStrings(value any, path string) ([]string, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array of strings", path)
	}
	values := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok || seen[text] {
			return nil, fmt.Errorf("%s must contain unique strings", path)
		}
		seen[text] = true
		values = append(values, text)
	}
	return values, nil
}

func propertyPath(path, name string) string {
	return fmt.Sprintf("%s[%q]", path, name)
}

func (s *outputSchema) validate(value any, path string) error {
	if s.deny {
		return fmt.Errorf("%s is disallowed by the schema", path)
	}
	if len(s.types) > 0 && !slices.ContainsFunc(s.types, func(name string) bool {
		return matchesType(name, value)
	}) {
		return fmt.Errorf("%s must have type %s", path, strings.Join(s.types, " or "))
	}
	if s.enum != nil && !slices.ContainsFunc(s.enum, func(choice any) bool {
		return equalJSONValues(value, choice)
	}) {
		return fmt.Errorf("%s must match a value in enum", path)
	}
	switch value := value.(type) {
	case map[string]any:
		for _, name := range s.required {
			if _, ok := value[name]; !ok {
				return fmt.Errorf("%s is required", propertyPath(path, name))
			}
		}
		for _, name := range slices.Sorted(maps.Keys(s.properties)) {
			if item, ok := value[name]; ok {
				if err := s.properties[name].validate(item, propertyPath(path, name)); err != nil {
					return err
				}
			}
		}
		if s.additional != nil {
			for name, item := range value {
				if _, declared := s.properties[name]; !declared {
					// Avoid including an agent-supplied property name in diagnostics.
					if err := s.additional.validate(item, path+"[additional property]"); err != nil {
						return err
					}
				}
			}
		}
	case []any:
		if s.items != nil {
			for index, item := range value {
				if err := s.items.validate(item, fmt.Sprintf("%s[%d]", path, index)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func matchesType(name string, value any) bool {
	switch value := value.(type) {
	case nil:
		return name == "null"
	case bool:
		return name == "boolean"
	case string:
		return name == "string"
	case []any:
		return name == "array"
	case map[string]any:
		return name == "object"
	case json.Number:
		if name == "integer" {
			_, exponent := normalizeNumber(value)
			return exponent.Sign() >= 0
		}
		return name == "number"
	}
	return false
}

func equalJSONValues(left, right any) bool {
	switch left := left.(type) {
	case map[string]any:
		right, ok := right.(map[string]any)
		if !ok || len(left) != len(right) {
			return false
		}
		for key, item := range left {
			other, ok := right[key]
			if !ok || !equalJSONValues(item, other) {
				return false
			}
		}
		return true
	case []any:
		right, ok := right.([]any)
		return ok && slices.EqualFunc(left, right, equalJSONValues)
	case json.Number:
		right, ok := right.(json.Number)
		if !ok {
			return false
		}
		a, aExponent := normalizeNumber(left)
		b, bExponent := normalizeNumber(right)
		return a == b && aExponent.Cmp(&bExponent) == 0
	default:
		return left == right
	}
}

// normalizeNumber represents the value as a signed decimal coefficient and
// exponent without expanding powers of ten or rounding via floating point.
func normalizeNumber(number json.Number) (string, big.Int) {
	mantissa := number.String()
	var exponent big.Int
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		exponent.SetString(mantissa[i+1:], 10)
		mantissa = mantissa[:i]
	}
	digits, negative := strings.CutPrefix(mantissa, "-")
	whole, fractional, _ := strings.Cut(digits, ".")
	digits = strings.TrimLeft(whole+fractional, "0")
	if digits == "" {
		return "0", big.Int{}
	}
	coefficient := strings.TrimRight(digits, "0")
	exponent.Add(&exponent, big.NewInt(int64(len(digits)-len(coefficient)-len(fractional))))
	if negative {
		coefficient = "-" + coefficient
	}
	return coefficient, exponent
}
