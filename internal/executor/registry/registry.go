// Package registry wires executor metadata and adapter hooks without depending
// on the workflow or its command-line interface.
package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
)

type AuthSelector struct {
	EnvVar     string `json:"env_var,omitempty"`
	AuthSource string `json:"auth_source,omitempty"`
}

// ValidateStaticConfig checks the envelope and recognizable types declared in
// the manifest's configuration descriptions. Live validation owns semantics.
func (reg Registration) ValidateStaticConfig(raw json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := DecodeConfig(raw, &fields); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(reg.ConfigSchema)) {
		value, err := configValue(fields, key)
		if err != nil || (value != nil && !matchesConfigType(value, reg.ConfigSchema[key])) {
			return fmt.Errorf("executor configuration field %q has the wrong JSON type", key)
		}
	}
	return nil
}

func configValue(fields map[string]json.RawMessage, key string) (json.RawMessage, error) {
	if value := fields[key]; value != nil {
		return value, nil
	}
	parent, rest, nested := strings.Cut(key, ".")
	if !nested || fields[parent] == nil {
		return nil, nil
	}
	var children map[string]json.RawMessage
	if err := DecodeConfig(fields[parent], &children); err != nil {
		return nil, err
	}
	return configValue(children, rest)
}

func matchesConfigType(value json.RawMessage, name string) bool {
	kind := jsontext.Value(value).Kind()
	switch name {
	case "string":
		return kind == '"'
	case "bool", "boolean":
		return kind == 't' || kind == 'f'
	case "int", "int64", "integer":
		return kind == '0' && bytes.IndexAny(value, ".eE") < 0
	case "number", "float64":
		return kind == '0'
	case "object":
		return kind == '{'
	case "array":
		return kind == '['
	case "null":
		return kind == 'n'
	default:
		return true
	}
}

var envVarPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (a AuthSelector) Validate() error {
	if a.EnvVar != "" && !envVarPattern.MatchString(a.EnvVar) {
		return errors.New("invalid authentication environment variable name")
	}
	if strings.ContainsAny(a.AuthSource, "\x00\r\n") || strings.Contains(a.AuthSource, "://") {
		return errors.New("authentication source must be a local file path")
	}
	return nil
}

type BuildOptions struct {
	InstanceName string
	Auth         AuthSelector
}

// RunConfig holds adapter settings to pin before writing a new run.
type RunConfig struct {
	Config json.RawMessage
	BuildOptions
	DefaultIdleTimeout time.Duration
}

type CheckRequest struct {
	Config      json.RawMessage
	ConfigError error
	Auth        AuthSelector
	Workspace   string
	Timeout     time.Duration
	Policy      executor.Policy
	Resources   executor.ManagedResources
	Preflight   *bool // Overrides the upstream connectivity check when set.
}

type BinaryInfo struct {
	Available    bool   `json:"available"`
	ResolvedPath string `json:"resolved_path"`
	Source       string `json:"source"`
}

type AuthPrerequisites struct {
	EnvAPIKeySet          bool   `json:"env_api_key_set"`
	AuthFilePath          string `json:"auth_file_path"`
	AuthFilePresent       bool   `json:"auth_file_present"`
	LocalPrerequisitesMet bool   `json:"local_prerequisites_met"`
	LiveAuthVerified      bool   `json:"live_auth_verified"`
	Note                  string `json:"note"`
}

type LocalInspection struct {
	Binary            BinaryInfo        `json:"binary"`
	AuthPrerequisites AuthPrerequisites `json:"auth_prerequisites"`
	EffectiveConfig   json.RawMessage   `json:"effective_config"`
}

type ReadinessCheck struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Skipped bool   `json:"skipped"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

type ReadinessReport struct {
	OK               bool              `json:"ok"`
	Executor         string            `json:"executor"`
	LiveAuthVerified bool              `json:"live_auth_verified"`
	Checks           []ReadinessCheck  `json:"checks"`
	CLIVersion       *CLIVersionReport `json:"cli_version,omitempty"`
}

func (r *ReadinessReport) Validate(name string, err error, message, hint string) {
	check := ReadinessCheck{Name: name, OK: err == nil, Message: message}
	if err != nil {
		check.Message, check.Hint = err.Error(), hint
		r.OK = false
	}
	r.Checks = append(r.Checks, check)
}

func (r *ReadinessReport) AddSkipped(name, reason string) {
	r.Checks = append(r.Checks, ReadinessCheck{Name: name, OK: true, Skipped: true, Message: reason})
}

// AddCLIVersion records the probe result and requires a verified version for
// readiness checks.
func (r *ReadinessReport) AddCLIVersion(report CLIVersionReport) {
	r.CLIVersion = &report
	if report.ProbeOK && report.Status == CompatibilityVerified {
		r.Validate("cli_version", nil, report.Reason, "")
		return
	}
	var hint string
	switch report.Status {
	case CompatibilityUnknown:
		hint = "Use csm-maintain to assess compatibility, or explicitly authorize this version for one csm run with --allow-unverified-cli."
	case CompatibilityIncompatible:
		hint = "Select a verified CLI version or use csm-maintain to assess compatibility. Incompatible versions cannot be authorized per run."
	default:
		hint = "Check that the CLI executable can report its version, or use csm-maintain to diagnose the probe. Probe failures cannot be authorized per run."
	}
	reason := report.Reason
	if reason == "" {
		reason = "CLI version could not be verified."
	}
	r.Validate("cli_version", errors.New(reason), "", hint)
}

type PluginMetadata struct {
	PluginVersion   string `json:"plugin_version"`
	ProtocolVersion string `json:"protocol_version"`
	ManifestSHA256  string `json:"manifest_sha256"`
	EntryPath       string `json:"entry_path"`
	EntrySHA256     string `json:"entry_sha256"`
}

type Registration struct {
	Name                string
	Source              string // "builtin" or "plugin" when declared
	Plugin              *PluginMetadata
	Simulated           bool
	Summary             string
	Capabilities        executor.Capabilities
	SecurityDefaults    executor.SecurityBoundary
	ConfigSchema        map[string]string
	UnsupportedPolicies []string
	VersionSupport      VersionSupport

	DefaultConfig  func() json.RawMessage
	ValidateConfig func(json.RawMessage) (json.RawMessage, error)
	InspectLocal   func(json.RawMessage, AuthSelector) LocalInspection
	Check          func(context.Context, CheckRequest) ReadinessReport
	ProbeVersion   func(context.Context, json.RawMessage) CLIVersionReport
	Build          func(json.RawMessage, BuildOptions) (executor.Executor, error)
	// PrepareRun optionally resolves local runtime references for a new run.
	// Resume uses the pinned values directly through Build.
	PrepareRun func(context.Context, RunConfig) (RunConfig, error)
	RunWorker  func([]string, io.Reader, io.Writer, io.Writer) (int, bool)
}

func (reg Registration) ValidatePolicy(policy executor.Policy, resources executor.ManagedResources) error {
	if err := executor.ValidatePolicy(reg.Capabilities, policy, resources); err != nil {
		return err
	}
	return executor.ValidateSecurityDefaults(reg.SecurityDefaults, policy)
}

// Registry is populated during setup and can then be shared for lookups. Its
// zero value is ready to use.
type Registry struct {
	entries map[string]Registration
}

func New() *Registry { return new(Registry) }

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func ValidName(name string) bool { return namePattern.MatchString(name) }

func (r *Registry) Register(reg Registration) error {
	if !ValidName(reg.Name) {
		return errors.New("invalid executor name")
	}
	if _, duplicate := r.entries[reg.Name]; duplicate {
		return fmt.Errorf("executor %q is already registered", reg.Name)
	}
	if reg.DefaultConfig == nil || reg.ValidateConfig == nil ||
		reg.InspectLocal == nil || reg.Check == nil || reg.ProbeVersion == nil || reg.Build == nil {
		return fmt.Errorf("executor %q has an incomplete set of hooks", reg.Name)
	}
	support := reg.VersionSupport
	if err := support.Validate(); err != nil {
		return fmt.Errorf("executor %q has invalid version support: %w", reg.Name, err)
	}
	if !reg.Simulated && len(support.VerifiedVersions) == 0 {
		return fmt.Errorf("executor %q must declare at least one verified version", reg.Name)
	}
	if reg.Simulated && len(support.VerifiedVersions) == 0 && len(support.IncompatibleVersions) == 0 && support.MinVersion == "" {
		return fmt.Errorf("executor %q must declare version support", reg.Name)
	}
	if r.entries == nil {
		r.entries = make(map[string]Registration)
	}
	r.entries[reg.Name] = cloneRegistration(reg)
	return nil
}

func (r *Registry) Lookup(name string) (Registration, bool) {
	reg, ok := r.entries[name]
	return cloneRegistration(reg), ok
}

func (r *Registry) Names() []string {
	return slices.Sorted(maps.Keys(r.entries))
}

func (r *Registry) List() []Registration {
	names := r.Names()
	entries := make([]Registration, 0, len(names))
	for _, name := range names {
		reg, _ := r.Lookup(name)
		entries = append(entries, reg)
	}
	return entries
}

func (r *Registry) RunWorker(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, bool) {
	for _, reg := range r.List() {
		if reg.RunWorker != nil {
			if code, handled := reg.RunWorker(args, stdin, stdout, stderr); handled {
				return code, true
			}
		}
	}
	return 0, false
}

func cloneRegistration(reg Registration) Registration {
	reg.SecurityDefaults.Notes = slices.Clone(reg.SecurityDefaults.Notes)
	reg.ConfigSchema = maps.Clone(reg.ConfigSchema)
	reg.UnsupportedPolicies = slices.Clone(reg.UnsupportedPolicies)
	if reg.Plugin != nil {
		reg.Plugin = new(*reg.Plugin)
	}
	reg.VersionSupport.VerifiedVersions = slices.Clone(reg.VersionSupport.VerifiedVersions)
	reg.VersionSupport.IncompatibleVersions = slices.Clone(reg.VersionSupport.IncompatibleVersions)
	return reg
}

// DecodeConfig parses a single JSON object with exact field names and rejects
// duplicate or unknown fields. Errors omit the untrusted input.
func DecodeConfig(raw json.RawMessage, out any) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || jsonv2.Unmarshal(raw, out, jsonv2.RejectUnknownMembers(true)) != nil {
		return errors.New("invalid executor configuration JSON or unknown field")
	}
	return nil
}
