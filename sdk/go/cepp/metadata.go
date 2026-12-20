package cepp

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

var pluginNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// ValidateStartupProbe uses the caller's confined relative paths for
// materialized canaries containing the host's random token.
func (f VerifyFixturesResult) ValidateStartupProbe(simulated bool, protected, tokenPaths []string) error {
	path := f.StartupConfigPath
	switch {
	case path == "" && (simulated || len(f.SideEffectProbes) > 0):
		return nil
	case path == "":
		return errors.New("non-simulated adapter omitted a side-effect probe or tested startup configuration")
	case len(f.SideEffectProbes) != 0:
		return errors.New("cannot claim both executable and config-only startup")
	case !slices.Contains(tokenPaths, path):
		return errors.New("startup configuration must identify a token-bearing canary")
	}
	for _, decl := range protected {
		base := strings.TrimPrefix(decl, "~/")
		if path == base || strings.HasPrefix(path, base+"/") {
			return nil
		}
	}
	return errors.New("startup configuration must be a protected path")
}

// EffectiveSandboxOwner preserves CEPP v2 packages that predate delegation.
// Only an explicit declaration can delegate enforcement to the host.
func (m PluginMetadata) EffectiveSandboxOwner() SandboxOwner {
	if owner := m.EnvironmentContract.SandboxOwner; owner != "" {
		return owner
	}
	if m.SecurityDefaults.NativeSandboxEnforced {
		return SandboxNative
	}
	return SandboxConfiguration
}

// ValidateSandboxOwner prevents delegated launchers from claiming native guarantees.
func (m PluginMetadata) ValidateSandboxOwner() error {
	switch m.EnvironmentContract.SandboxOwner {
	case "": // Legacy declarations retain their original capability checks.
	case SandboxNative:
		if !m.SecurityDefaults.NativeSandboxEnforced {
			return errors.New("native sandbox ownership requires native enforcement")
		}
	case SandboxHost, SandboxConfiguration:
		if m.Capabilities.NativeSandbox || m.SecurityDefaults.NativeSandboxEnforced {
			return errors.New("only a native sandbox can claim native enforcement")
		}
		if m.EnvironmentContract.SandboxOwner == SandboxHost {
			if m.SecurityDefaults.SandboxMode != "workspace-write" && m.SecurityDefaults.SandboxMode != "read-only" {
				return errors.New("host sandbox requires workspace-write or read-only")
			}
			if m.Capabilities.NetworkIsolation || m.SecurityDefaults.NetworkIsolated {
				return errors.New("host proxy access cannot guarantee tool network isolation")
			}
		}
	default:
		return errors.New("unknown sandbox_owner")
	}
	return nil
}

// Validate checks the manifest and handshake declarations that are shared by
// all plugins. The host applies its own installation and admission rules.
func (m PluginMetadata) Validate() error {
	if err := (HandshakeParams{ProtocolVersion: m.ProtocolVersion}).Validate(); err != nil {
		return err
	}
	switch {
	case !pluginNamePattern.MatchString(m.Name):
		return errors.New("invalid plugin name")
	case strings.TrimSpace(m.Summary) == "":
		return errors.New("plugin summary must be nonblank")
	case m.SecurityDefaults.WorkspacePath != "":
		return errors.New("plugin security defaults must omit workspace_path")
	case m.SecurityDefaults.NativeSandboxEnforced && !m.Capabilities.NativeSandbox:
		return errors.New("plugin security defaults require native_sandbox capability")
	case m.SecurityDefaults.NetworkIsolated && !m.Capabilities.NetworkIsolation:
		return errors.New("plugin security defaults require network_isolation capability")
	}
	var config map[string]json.RawMessage
	if err := DecodeObject(m.DefaultConfig, &config); err != nil {
		return errors.New("plugin default_config must be a JSON object")
	}
	if _, err := ParseSemVer(m.PluginVersion); err != nil {
		return fmt.Errorf("invalid plugin_version: %w", err)
	}
	if err := m.VersionSupport.Validate(); err != nil {
		return fmt.Errorf("invalid plugin version_support: %w", err)
	}
	if err := m.AuthContract.Validate(); err != nil {
		return fmt.Errorf("invalid plugin auth_contract: %w", err)
	}
	if err := m.EnvironmentContract.Validate(m.Simulated); err != nil {
		return fmt.Errorf("invalid plugin environment_contract: %w", err)
	}
	if err := m.ValidateSandboxOwner(); err != nil {
		return err
	}
	if len(m.VersionSupport.VerifiedVersions) == 0 &&
		(!m.Simulated || len(m.VersionSupport.IncompatibleVersions) == 0 && m.VersionSupport.MinVersion == "") {
		return errors.New("plugin must declare target CLI version support")
	}
	for key, description := range m.ConfigSchema {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(description) == "" {
			return errors.New("plugin config_schema requires nonblank keys and descriptions")
		}
	}
	return nil
}

// Validate checks the declared modes, credential hints, and refresh settings.
func (c AuthContract) Validate() error {
	if len(c.SupportedModes) == 0 {
		return errors.New("auth contract must declare supported modes")
	}
	seen := make(map[AuthMode]bool, len(c.SupportedModes))
	for _, mode := range c.SupportedModes {
		if !mode.Valid() || seen[mode] {
			return errors.New("auth contract modes must be valid and distinct")
		}
		seen[mode] = true
	}
	if c.DefaultMode != "" && !seen[c.DefaultMode] {
		return errors.New("default auth mode is outside the auth contract")
	}
	envVars := make(map[string]bool, len(c.DefaultEnvVars))
	for _, name := range c.DefaultEnvVars {
		if err := isolation.ValidateEnvVar(name); err != nil {
			return err
		}
		key := strings.ToUpper(name)
		if envVars[key] {
			return errors.New("default authentication environment variables must be distinct")
		}
		envVars[key] = true
	}
	if !isLocalAuthPath(c.DefaultAuthFileHint) {
		return errors.New("default authentication file hint must use a local file path")
	}
	if seen[AuthIsolatedLogin] && !strings.Contains(c.IsolatedLoginCommand, "{{auth_home}}") {
		return errors.New("isolated_login requires a login command containing {{auth_home}}")
	}
	if c.SupportsNativeAuthRefresh && !seen[AuthNativeAmbient] && !seen[AuthFile] && !seen[AuthIsolatedLogin] {
		return errors.New("native auth refresh requires a supported native auth mode")
	}
	return nil
}

// Validate checks the isolation profile, protected paths, and redirects.
func (c EnvironmentContract) Validate(simulated bool) error {
	if c.StandardProfile != StandardEnvironmentProfile || !c.Mechanism.Valid() {
		return errors.New("invalid executor environment profile or isolation mechanism")
	}
	if !simulated && (c.Mechanism == IsolationBuiltinSimulated || !c.PreservesNativeTools || len(c.ProtectedHostPaths) == 0) {
		return errors.New("non-simulated executors must preserve native tools and declare protected host paths")
	}
	for _, paths := range [][]string{c.ProtectedHostPaths, c.AuthStatePaths} {
		if err := isolation.ValidateProtectedHostPaths(paths); err != nil {
			return err
		}
		if len(slices.Compact(slices.Sorted(slices.Values(paths)))) != len(paths) {
			return errors.New("environment contract paths must be distinct within each declaration")
		}
	}
	if err := ValidateSessionAuthFiles(c.SessionAuthFiles); err != nil {
		return err
	}
	for _, auth := range c.AuthStatePaths {
		for _, protected := range c.ProtectedHostPaths {
			if strings.HasPrefix(protected, auth+"/") {
				return errors.New("an auth state path cannot exempt an ancestor of a protected host path")
			}
		}
	}
	redirects := make(map[string]bool, len(c.ConfigRedirectEnvVars))
	for _, name := range c.ConfigRedirectEnvVars {
		key := strings.ToUpper(name)
		if isolation.ValidateEnvVarName(name) != nil || redirects[key] {
			return errors.New("config redirect environment variables must be valid and distinct")
		}
		redirects[key] = true
	}
	return nil
}

func isLocalAuthPath(path string) bool {
	return !strings.ContainsAny(path, "\x00\r\n") && !strings.Contains(path, "://")
}

// ValidateMetadataMembers checks required non-null fields in CEPP metadata.
// It also accepts manifest objects containing the metadata alongside entry fields.
func ValidateMetadataMembers(data []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := DecodeObject(data, &fields); err != nil {
		return nil, err
	}
	if err := RequireMembers(fields, []string{"protocol_version", "name", "plugin_version", "simulated", "summary",
		"capabilities", "security_defaults", "version_support", "config_schema", "default_config", "unsupported_policies",
		"auth_contract", "environment_contract"}); err != nil {
		return nil, err
	}
	for _, group := range []struct {
		name string
		keys []string
	}{
		{"capabilities", []string{"native_sandbox", "network_isolation", "output_schema", "session_resume", "interrupted_turn_recovery",
			"streaming_events", "paused_limit", "system_instruction", "managed_rules", "managed_skills", "managed_mcp"}},
		{"security_defaults", []string{"native_sandbox_enforced", "sandbox_mode", "network_isolated", "approval_mode"}},
		{"version_support", []string{"verified_versions"}},
		{"auth_contract", []string{"supported_modes", "supports_native_auth_refresh"}},
		{"environment_contract", []string{"standard_profile", "mechanism", "preserves_native_tools", "protected_host_paths"}},
	} {
		var object map[string]json.RawMessage
		if err := DecodeObject(fields[group.name], &object); err != nil {
			return nil, err
		}
		if err := RequireMembers(object, group.keys); err != nil {
			return nil, err
		}
	}
	return fields, nil
}

// RequireMembers checks that each named member is present and non-null.
func RequireMembers(fields map[string]json.RawMessage, required []string) error {
	for _, key := range required {
		kind := jsontext.Value(fields[key]).Kind()
		if kind == 0 || kind == 'n' {
			return fmt.Errorf("required plugin member %s is missing or null", key)
		}
	}
	return nil
}

// ValidateSessionAuthFiles permits only individual session-relative files.
func ValidateSessionAuthFiles(files []string) error {
	for _, path := range files {
		if !fs.ValidPath(path) || !filepath.IsLocal(path) || path == "." || strings.ContainsAny(path, "\\\x00\r\n") {
			return errors.New("invalid session authentication file path")
		}
	}
	return nil
}
