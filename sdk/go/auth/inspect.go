package auth

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// InspectOptions describes a CLI's local auth contract and optional checks.
// AuthStateFile is the relative session marker inside an isolated login home.
// LookupEnv defaults to os.LookupEnv. NativePrerequisites may check local
// native state and should perform no network or write operations.
type InspectOptions struct {
	Contract            cepp.AuthContract
	AuthStateFile       string
	LookupEnv           func(string) (string, bool)
	NativePrerequisites func() bool
}

// RenderIsolatedLoginCommand inserts a shell-escaped auth home into a trusted
// command template. Windows uses a PowerShell literal for a standalone argument.
// On Unix a missing placeholder supplies an isolated HOME.
// Templates with command substitution or multiline shell syntax yield no hint.
func RenderIsolatedLoginCommand(template, authHome string) string {
	if template == "" || authHome == "" || strings.ContainsFunc(authHome, unicode.IsControl) ||
		strings.ContainsAny(template, "`\x00\r\n") || strings.Contains(template, "$(") {
		return ""
	}
	if runtime.GOOS == "windows" {
		// Adapter templates must offer a separate path argument. Guessing how
		// to translate arbitrary POSIX shell syntax can produce unsafe hints.
		words := strings.Fields(template)
		found := false
		for i, word := range words {
			switch word {
			case "{{auth_home}}", "<auth_home>", `"{{auth_home}}"`, `"<auth_home>"`, "'{{auth_home}}'", "'<auth_home>'":
				words[i] = "'" + strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛").Replace(authHome) + "'"
				found = true
			default:
				if strings.ContainsAny(word, "'\"&|;<>$`{}()") {
					return ""
				}
			}
		}
		if !found {
			return ""
		}
		return strings.Join(words, " ")
	}
	singleEscaped := strings.ReplaceAll(authHome, "'", "'\"'\"'")
	const short, wire = "<auth_home>", "{{auth_home}}"
	if !strings.Contains(template, short) && !strings.Contains(template, wire) {
		return "HOME='" + singleEscaped + "' " + template
	}
	doubleEscaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "\\$", "`", "\\`").Replace(authHome)
	var hint strings.Builder
	var quote byte
	for template != "" {
		token := ""
		if strings.HasPrefix(template, short) {
			token = short
		} else if strings.HasPrefix(template, wire) {
			token = wire
		}
		if token != "" {
			switch quote {
			case '\'':
				hint.WriteString(singleEscaped)
			case '"':
				hint.WriteString(doubleEscaped)
			default:
				hint.WriteString("'" + singleEscaped + "'")
			}
			template = template[len(token):]
			continue
		}
		c := template[0]
		if c == '\\' && quote != '\'' && len(template) > 1 {
			hint.WriteString(template[:2])
			template = template[2:]
			continue
		}
		if c == quote {
			quote = 0
		} else if quote == 0 && (c == '"' || c == '\'') {
			quote = c
		}
		hint.WriteByte(c)
		template = template[1:]
	}
	if quote != 0 {
		return ""
	}
	return hint.String()
}

// InspectPrerequisites checks local auth prerequisites without exposing values.
func InspectPrerequisites(sel cepp.AuthSelector, opts InspectOptions) cepp.AuthPrerequisites {
	result := cepp.AuthPrerequisites{ResolvedMode: sel.Mode, SupportedModes: slices.Clone(opts.Contract.SupportedModes)}
	if result.ResolvedMode == "" {
		result.ResolvedMode = opts.Contract.DefaultMode
	}
	if !result.ResolvedMode.Valid() || !slices.Contains(result.SupportedModes, result.ResolvedMode) {
		result.Note = "Authentication mode is unsupported."
		return result
	}
	result.IsolationCompatible = !sel.AllowNativeAuthRefresh || opts.Contract.SupportsNativeAuthRefresh
	switch result.ResolvedMode {
	case cepp.AuthNone:
		result.LocalPrerequisitesMet = true
	case cepp.AuthNativeAmbient:
		result.LocalPrerequisitesMet = opts.NativePrerequisites == nil || opts.NativePrerequisites()
	case cepp.AuthFile:
		result.AuthFilePath = sel.AuthSource
		file, err := isolation.OpenNoFollowRegular(sel.AuthSource)
		if err == nil {
			info, err := file.Stat()
			file.Close()
			result.AuthFilePresent = err == nil && info.Size() <= maxAuthFileSize
		}
		result.LocalPrerequisitesMet = result.AuthFilePresent
	case cepp.AuthEnvVar:
		name := sel.EnvVar
		if name == "" && len(opts.Contract.DefaultEnvVars) > 0 {
			name = opts.Contract.DefaultEnvVars[0]
		}
		if isolation.ValidateEnvVarName(name) == nil {
			result.EnvVarName = name
			lookup := opts.LookupEnv
			if lookup == nil {
				lookup = os.LookupEnv
			}
			value, found := lookup(name)
			result.EnvAPIKeySet = found && value != ""
		}
		result.LocalPrerequisitesMet = result.EnvAPIKeySet
	case cepp.AuthIsolatedLogin:
		result.AuthHomePath = sel.AuthHome
		info, err := os.Lstat(sel.AuthHome)
		result.AuthHomeReady = err == nil && hostfs.PrivateDir(sel.AuthHome, info)
		if result.AuthHomeReady && filepath.IsLocal(opts.AuthStateFile) && opts.AuthStateFile != "." {
			root, err := os.OpenRoot(sel.AuthHome)
			if err == nil {
				state, err := root.Lstat(opts.AuthStateFile)
				root.Close()
				result.LocalPrerequisitesMet = err == nil && hostfs.PrivateFile(filepath.Join(sel.AuthHome, opts.AuthStateFile), state) && state.Size() <= maxAuthFileSize
			}
		}
		result.LoginRequired = !result.LocalPrerequisitesMet
		if result.LoginRequired {
			result.LoginHint = RenderIsolatedLoginCommand(opts.Contract.IsolatedLoginCommand, sel.AuthHome)
		}
	}
	result.LocalPrerequisitesMet = result.LocalPrerequisitesMet && result.IsolationCompatible
	return result
}
