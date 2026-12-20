package isolation

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"strconv"
	"strings"
)

const (
	invalidYAMLMessage = "invalid YAML credential file"
	maxYAMLDepth       = 32
)

type yamlFrame struct {
	indent    int
	kind      byte // '{' mapping, '[' sequence
	key       string
	path      string
	seenKeys  map[string]struct{}
	seqIndex  int
	inSeqItem bool
}

func isYAMLExt(ext string) bool {
	return strings.EqualFold(ext, ".yaml") || strings.EqualFold(ext, ".yml")
}

// collectYAMLSecrets parses a safe, bounded subset of YAML without expanding
// anchors, aliases, or tags, and extracts only credential-bearing string values.
// Ordinary configuration values (versions, kinds, URLs, issuers, booleans,
// numbers, etc.) are not registered as secrets.
func collectYAMLSecrets(data string, excludedPaths []string, add func(string) error) error {
	excluded := make(map[string]bool, len(excludedPaths))
	for _, p := range excludedPaths {
		if p != "" {
			excluded[p] = true
		}
	}

	normalized := strings.ReplaceAll(data, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var stack []yamlFrame

	pushPath := func(parent, seg string) string {
		if parent == "" {
			return seg
		}
		return parent + "." + seg
	}

	emitScalar := func(key, parentKey, path, rawVal string, quoted bool) error {
		if path != "" && excluded[path] {
			return nil
		}
		if !quoted && isNonSecretYAMLLiteral(rawVal) {
			return nil
		}
		if rawVal == "" {
			return nil
		}
		if shouldExtractYAMLSecret(key, parentKey, rawVal) {
			return add(rawVal)
		}
		return nil
	}

	for i := 0; i < len(lines); i++ {
		rawLine := lines[i]
		// Reject tabs in leading indentation.
		indent := 0
		for indent < len(rawLine) && rawLine[indent] == ' ' {
			indent++
		}
		if indent < len(rawLine) && rawLine[indent] == '\t' {
			return errors.New(invalidYAMLMessage)
		}
		trimmed := strings.TrimSpace(rawLine[indent:])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if indent == 0 && (trimmed == "---" || trimmed == "...") {
			continue
		}
		if strings.HasPrefix(trimmed, "%") {
			// Directives (e.g. %YAML, %TAG) are rejected in credential files.
			return errors.New(invalidYAMLMessage)
		}

		// Unwind frames deeper than current indentation.
		for len(stack) > 0 && indent < stack[len(stack)-1].indent {
			stack = stack[:len(stack)-1]
		}
		if len(stack) > 0 && indent == stack[len(stack)-1].indent {
			top := &stack[len(stack)-1]
			// A sequence item at the same indent as a mapping means the mapping ended.
			if strings.HasPrefix(trimmed, "- ") || trimmed == "-" {
				if top.kind != '[' {
					stack = stack[:len(stack)-1]
				}
			} else if top.kind == '[' {
				stack = stack[:len(stack)-1]
			}
		}

		// Handle sequence item.
		if trimmed == "-" || strings.HasPrefix(trimmed, "- ") {
			var parentPath, parentKey string
			if len(stack) == 0 || stack[len(stack)-1].indent < indent || stack[len(stack)-1].kind != '[' {
				if len(stack) >= maxYAMLDepth {
					return errors.New(invalidYAMLMessage)
				}
				if len(stack) > 0 {
					parentPath = stack[len(stack)-1].path
					parentKey = stack[len(stack)-1].key
				}
				stack = append(stack, yamlFrame{
					indent: indent,
					kind:   '[',
					key:    parentKey,
					path:   parentPath,
				})
			}
			seq := &stack[len(stack)-1]
			idx := seq.seqIndex
			seq.seqIndex++
			itemPath := pushPath(seq.path, strconv.Itoa(idx))
			rest := ""
			if len(trimmed) > 2 {
				rest = strings.TrimSpace(trimmed[2:])
			}
			if rest == "" || strings.HasPrefix(rest, "#") {
				if len(stack) >= maxYAMLDepth {
					return errors.New(invalidYAMLMessage)
				}
				stack = append(stack, yamlFrame{
					indent:    indent + 2,
					kind:      '{',
					key:       seq.key,
					path:      itemPath,
					seenKeys:  make(map[string]struct{}),
					inSeqItem: true,
				})
				continue
			}
			// Check if rest is an inline mapping entry like "- token: abc".
			if k, v, ok, err := splitYAMLMappingLine(rest); err != nil {
				return err
			} else if ok {
				if len(stack) >= maxYAMLDepth {
					return errors.New(invalidYAMLMessage)
				}
				mFrame := yamlFrame{
					indent:    indent + 2,
					kind:      '{',
					key:       seq.key,
					path:      itemPath,
					seenKeys:  map[string]struct{}{k: {}},
					inSeqItem: true,
				}
				stack = append(stack, mFrame)
				entryPath := pushPath(itemPath, k)
				nextIdx, err := handleYAMLValue(lines, i, indent+2, k, seq.key, entryPath, v, excluded, &stack, emitScalar, add)
				if err != nil {
					return err
				}
				i = nextIdx
				continue
			}
			// Plain or quoted scalar sequence item.
			if hasUnsafeYAMLPrefix(rest) {
				return errors.New(invalidYAMLMessage)
			}
			val, quoted, err := parseYAMLScalar(rest)
			if err != nil {
				return err
			}
			if err := emitScalar(seq.key, seq.key, itemPath, val, quoted); err != nil {
				return err
			}
			continue
		}

		// Mapping entry.
		k, v, ok, err := splitYAMLMappingLine(trimmed)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New(invalidYAMLMessage)
		}

		// Ensure there is a mapping frame at this indentation level.
		if len(stack) == 0 || stack[len(stack)-1].indent < indent {
			if len(stack) >= maxYAMLDepth {
				return errors.New(invalidYAMLMessage)
			}
			var parentPath, parentKey string
			if len(stack) > 0 {
				parentPath = stack[len(stack)-1].path
				parentKey = stack[len(stack)-1].key
			}
			stack = append(stack, yamlFrame{
				indent:   indent,
				kind:     '{',
				key:      parentKey,
				path:     parentPath,
				seenKeys: make(map[string]struct{}),
			})
		}
		top := &stack[len(stack)-1]
		if top.kind != '{' || top.indent != indent {
			return errors.New(invalidYAMLMessage)
		}
		if _, dup := top.seenKeys[k]; dup {
			return errors.New(invalidYAMLMessage)
		}
		top.seenKeys[k] = struct{}{}

		entryPath := pushPath(top.path, k)
		nextIdx, err := handleYAMLValue(lines, i, indent, k, top.key, entryPath, v, excluded, &stack, emitScalar, add)
		if err != nil {
			return err
		}
		i = nextIdx
	}

	return nil
}

func handleYAMLValue(
	lines []string,
	lineIdx int,
	keyIndent int,
	key string,
	parentKey string,
	entryPath string,
	rawVal string,
	excluded map[string]bool,
	stack *[]yamlFrame,
	emitScalar func(key, parentKey, path, rawVal string, quoted bool) error,
	add func(string) error,
) (int, error) {
	if rawVal == "" {
		// Nested block mapping or sequence on following lines.
		if len(*stack) >= maxYAMLDepth {
			return lineIdx, errors.New(invalidYAMLMessage)
		}
		// Push a placeholder mapping frame whose indent will be refined on the next child line.
		// Actually, peek next non-empty line to determine child indent & kind.
		for j := lineIdx + 1; j < len(lines); j++ {
			l := lines[j]
			ind := 0
			for ind < len(l) && l[ind] == ' ' {
				ind++
			}
			if ind < len(l) && l[ind] == '\t' {
				return lineIdx, errors.New(invalidYAMLMessage)
			}
			t := strings.TrimSpace(l[ind:])
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if ind <= keyIndent {
				// Null/empty value for this key.
				return lineIdx, nil
			}
			kind := byte('{')
			if t == "-" || strings.HasPrefix(t, "- ") {
				kind = '['
			}
			*stack = append(*stack, yamlFrame{
				indent:   ind,
				kind:     kind,
				key:      key,
				path:     entryPath,
				seenKeys: make(map[string]struct{}),
			})
			return lineIdx, nil
		}
		return lineIdx, nil
	}

	if hasUnsafeYAMLPrefix(rawVal) {
		return lineIdx, errors.New(invalidYAMLMessage)
	}

	// Block scalar (| or >).
	if rawVal == "|" || rawVal == "|-" || rawVal == "|+" || rawVal == ">" || rawVal == ">-" || rawVal == ">+" {
		blockIndent := -1
		var blockLines []string
		endIdx := lineIdx
		for j := lineIdx + 1; j < len(lines); j++ {
			l := lines[j]
			if strings.TrimSpace(l) == "" {
				blockLines = append(blockLines, "")
				endIdx = j
				continue
			}
			ind := 0
			for ind < len(l) && l[ind] == ' ' {
				ind++
			}
			if ind <= keyIndent {
				break
			}
			if blockIndent < 0 {
				blockIndent = ind
			}
			if ind < blockIndent {
				return lineIdx, errors.New(invalidYAMLMessage)
			}
			blockLines = append(blockLines, l[blockIndent:])
			endIdx = j
		}
		joined := strings.TrimRight(strings.Join(blockLines, "\n"), "\n")
		if err := emitScalar(key, parentKey, entryPath, joined, true); err != nil {
			return lineIdx, err
		}
		return endIdx, nil
	}

	// Inline flow JSON object or array (e.g. {"token":"..."} or ["a","b"]).
	if strings.HasPrefix(rawVal, "{") || strings.HasPrefix(rawVal, "[") {
		if err := collectYAMLFlowJSON([]byte(rawVal), key, entryPath, excluded, emitScalar); err != nil {
			return lineIdx, err
		}
		return lineIdx, nil
	}

	val, quoted, err := parseYAMLScalar(rawVal)
	if err != nil {
		return lineIdx, err
	}
	if err := emitScalar(key, parentKey, entryPath, val, quoted); err != nil {
		return lineIdx, err
	}
	return lineIdx, nil
}

func collectYAMLFlowJSON(
	data []byte,
	parentKey string,
	basePath string,
	excluded map[string]bool,
	emitScalar func(key, parentKey, path, rawVal string, quoted bool) error,
) error {
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	var keys []string
	var lastKey string
	for {
		depth := dec.StackDepth()
		kind, index := dec.StackIndex(depth)
		isKey := kind == '{' && index%2 == 0
		tok, err := dec.ReadToken()
		if err != nil {
			return errors.New(invalidYAMLMessage)
		}
		switch tok.Kind() {
		case '{', '[':
			if len(keys) < dec.StackDepth() {
				keys = append(keys, lastKey)
			}
		case '}', ']':
			if len(keys) > dec.StackDepth() {
				keys = keys[:dec.StackDepth()]
			}
		case '"':
			if isKey {
				lastKey = tok.String()
			} else {
				curKey := lastKey
				if kind == '[' && len(keys) > 0 {
					curKey = keys[len(keys)-1]
				}
				pKey := parentKey
				if len(keys) > 0 && keys[len(keys)-1] != "" {
					pKey = keys[len(keys)-1]
				}
				relPtr := strings.TrimPrefix(string(dec.StackPointer()), "/")
				fullPath := basePath
				if relPtr != "" {
					fullPath = basePath + "." + strings.ReplaceAll(relPtr, "/", ".")
				}
				if err := emitScalar(curKey, pKey, fullPath, tok.String(), true); err != nil {
					return err
				}
			}
		}
		if dec.StackDepth() == 0 {
			break
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		if err.Error() != "EOF" {
			return errors.New(invalidYAMLMessage)
		}
	}
	return nil
}

func hasUnsafeYAMLPrefix(s string) bool {
	return strings.HasPrefix(s, "&") || strings.HasPrefix(s, "*") || strings.HasPrefix(s, "!")
}

// splitYAMLMappingLine splits "key: value" respecting single/double quoted keys.
func splitYAMLMappingLine(line string) (key, val string, ok bool, err error) {
	if len(line) == 0 {
		return "", "", false, nil
	}
	if line[0] == '"' || line[0] == '\'' {
		quote := line[0]
		end := -1
		for i := 1; i < len(line); i++ {
			if quote == '"' && line[i] == '\\' {
				i++
				continue
			}
			if quote == '\'' && line[i] == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				end = i
				break
			}
			if line[i] == quote {
				end = i
				break
			}
		}
		if end < 0 {
			return "", "", false, errors.New(invalidYAMLMessage)
		}
		after := strings.TrimSpace(line[end+1:])
		if !strings.HasPrefix(after, ":") {
			return "", "", false, nil
		}
		if len(after) > 1 && after[1] != ' ' && after[1] != '\t' {
			return "", "", false, nil
		}
		parsedKey, _, err := parseYAMLScalar(line[:end+1])
		if err != nil || parsedKey == "" {
			return "", "", false, errors.New(invalidYAMLMessage)
		}
		return parsedKey, strings.TrimSpace(after[1:]), true, nil
	}

	// Unquoted key: find ':' followed by end-of-line or space.
	colonIdx := -1
	for i := 0; i < len(line); i++ {
		if line[i] == ':' && (i+1 == len(line) || line[i+1] == ' ' || line[i+1] == '\t') {
			colonIdx = i
			break
		}
	}
	if colonIdx <= 0 {
		return "", "", false, nil
	}
	k := strings.TrimSpace(line[:colonIdx])
	if k == "" || hasUnsafeYAMLPrefix(k) {
		return "", "", false, errors.New(invalidYAMLMessage)
	}
	return k, strings.TrimSpace(line[colonIdx+1:]), true, nil
}

func parseYAMLScalar(raw string) (value string, quoted bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false, nil
	}
	switch raw[0] {
	case '"':
		end := -1
		for i := 1; i < len(raw); i++ {
			if raw[i] == '\\' {
				i++
				continue
			}
			if raw[i] == '"' {
				end = i
				break
			}
		}
		if end < 0 {
			return "", true, errors.New(invalidYAMLMessage)
		}
		rest := strings.TrimSpace(raw[end+1:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", true, errors.New(invalidYAMLMessage)
		}
		unquoted, err := strconv.Unquote(raw[:end+1])
		if err != nil {
			return "", true, errors.New(invalidYAMLMessage)
		}
		return unquoted, true, nil
	case '\'':
		var out strings.Builder
		end := -1
		for i := 1; i < len(raw); i++ {
			if raw[i] == '\'' {
				if i+1 < len(raw) && raw[i+1] == '\'' {
					out.WriteByte('\'')
					i++
					continue
				}
				end = i
				break
			}
			out.WriteByte(raw[i])
		}
		if end < 0 {
			return "", true, errors.New(invalidYAMLMessage)
		}
		rest := strings.TrimSpace(raw[end+1:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", true, errors.New(invalidYAMLMessage)
		}
		return out.String(), true, nil
	default:
		// Strip inline comment preceded by whitespace.
		val := raw
		if idx := strings.Index(val, " #"); idx >= 0 {
			val = strings.TrimSpace(val[:idx])
		}
		if idx := strings.Index(val, "\t#"); idx >= 0 {
			val = strings.TrimSpace(val[:idx])
		}
		return val, false, nil
	}
}

func isNonSecretYAMLLiteral(s string) bool {
	switch strings.ToLower(s) {
	case "", "null", "~", "true", "false":
		return true
	}
	if _, err := strconv.ParseInt(s, 0, 64); err == nil {
		return true
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return true
	}
	return false
}

var nonSecretMetadataKeys = map[string]bool{
	"version": true, "kind": true, "type": true, "format": true, "mode": true,
	"provider": true, "name": true, "id": true, "label": true, "email": true,
	"username": true, "user": true, "url": true, "endpoint": true,
	"baseurl": true, "host": true, "hostname": true, "region": true,
	"scope": true, "scopes": true, "issuer": true, "audience": true,
	"subject": true, "createdat": true, "updatedat": true, "expiresat": true,
	"expiry": true, "issuedat": true, "timestamp": true, "platform": true,
	"locale": true, "device": true, "deviceid": true, "clientid": true,
	"accountid": true, "userid": true, "status": true, "state": true,
	"enabled": true, "disabled": true, "publickey": true, "authmode": true,
	"authtype": true, "authurl": true,
}

var secretContainerKeys = map[string]bool{
	"refs": true, "env": true, "secrets": true, "tokens": true,
	"credentials": true, "keys": true,
}

func normalizeKeyName(k string) string {
	var b strings.Builder
	for i := 0; i < len(k); i++ {
		c := k[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte(c + ('a' - 'A'))
		} else if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isUpperEnvVarName(k string) bool {
	if len(k) < 2 || k[0] < 'A' || k[0] > 'Z' {
		return false
	}
	for i := 1; i < len(k); i++ {
		c := k[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func looksLikeSecretToken(val string) bool {
	if len(val) < 16 || strings.ContainsAny(val, " \t\n\r") {
		return false
	}
	// JWT shape (three base64url segments starting with eyJ).
	if strings.HasPrefix(val, "eyJ") && strings.Count(val, ".") == 2 {
		return true
	}
	// Common prefixed API key shape (e.g. sk-...).
	if strings.HasPrefix(val, "sk-") && len(val) >= 20 {
		return true
	}
	return false
}

func shouldExtractYAMLSecret(key, parentKey, value string) bool {
	if len(value) < 4 {
		return false
	}
	norm := normalizeKeyName(key)
	if nonSecretMetadataKeys[norm] {
		return false
	}
	// Direct entries under credential-reference containers (e.g. refs:, env:, secrets:).
	if secretContainerKeys[normalizeKeyName(parentKey)] {
		if isUpperEnvVarName(key) && !IsProxyEnvName(key) {
			return true
		}
	}
	// Standard credential key names.
	if norm == "key" || norm == "auth" || norm == "pat" || norm == "jwt" || norm == "bearer" {
		return true
	}
	for _, marker := range []string{
		"token", "secret", "password", "passwd", "passphrase",
		"apikey", "privatekey", "signingkey", "encryptionkey",
		"masterkey", "accesskey", "credential", "authorization", "cookie",
	} {
		if strings.Contains(norm, marker) {
			return true
		}
	}
	if strings.HasSuffix(norm, "key") && norm != "publickey" {
		return true
	}
	return looksLikeSecretToken(value)
}
