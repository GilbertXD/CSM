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
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

type AuthMode = cepp.AuthMode
type IsolationMechanism = cepp.IsolationMechanism

const (
	AuthNone          = cepp.AuthNone
	AuthNativeAmbient = cepp.AuthNativeAmbient
	AuthFile          = cepp.AuthFile
	AuthEnvVar        = cepp.AuthEnvVar
	AuthIsolatedLogin = cepp.AuthIsolatedLogin

	StandardEnvironmentProfile  = cepp.StandardEnvironmentProfile
	IsolationConfigHomeRedirect = cepp.IsolationConfigHomeRedirect
	IsolationHomeOverride       = cepp.IsolationHomeOverride
	IsolationCLIFlags           = cepp.IsolationCLIFlags
	IsolationHybrid             = cepp.IsolationHybrid
	IsolationBuiltinSimulated   = cepp.IsolationBuiltinSimulated
)

type AuthContract cepp.AuthContract
type EnvironmentContract cepp.EnvironmentContract

type AuthSelector struct {
	Mode                   AuthMode `json:"mode,omitempty"`
	EnvVar                 string   `json:"env_var,omitempty"`
	AuthSource             string   `json:"auth_source,omitempty"`
	AuthHome               string   `json:"auth_home,omitempty"`
	AllowNativeAuthRefresh bool     `json:"allow_native_auth_refresh,omitempty"`
}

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
	if err := cepp.ValidateSessionAuthFiles(c.SessionAuthFiles); err != nil {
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

func (a AuthSelector) Validate() error {
	if a.Mode != "" && !a.Mode.Valid() {
		return errors.New("invalid authentication mode")
	}
	if a.EnvVar != "" && isolation.ValidateEnvVarName(a.EnvVar) != nil {
		return errors.New("invalid authentication environment variable name")
	}
	for _, path := range []string{a.AuthSource, a.AuthHome} {
		if !isLocalAuthPath(path) {
			return errors.New("authentication source and home must use local file paths")
		}
	}
	return nil
}

func isLocalAuthPath(path string) bool {
	return !strings.ContainsAny(path, "\x00\r\n") && !strings.Contains(path, "://")
}

// ValidateAgainst checks a resolved selector. The authentication file is
// opened separately when checking local prerequisites or starting a step.
func (a AuthSelector) ValidateAgainst(contract AuthContract, homeDir string, envContract EnvironmentContract, forbiddenPaths ...string) error {
	if err := a.Validate(); err != nil {
		return err
	}
	if !a.Mode.Valid() || !slices.Contains(contract.SupportedModes, a.Mode) {
		return errors.New("authentication mode is outside the executor's auth contract")
	}
	if (a.EnvVar != "") != (a.Mode == AuthEnvVar) ||
		(a.AuthSource != "") != (a.Mode == AuthFile) ||
		(a.AuthHome != "") != (a.Mode == AuthIsolatedLogin) {
		return errors.New("authentication fields do not match the selected mode")
	}
	if a.AllowNativeAuthRefresh &&
		(!contract.SupportsNativeAuthRefresh || (a.Mode != AuthFile && a.Mode != AuthIsolatedLogin && a.Mode != AuthNativeAmbient)) {
		return errors.New("native auth refresh is unavailable for the selected executor and mode")
	}
	if a.EnvVar != "" {
		if err := isolation.ValidateEnvVar(a.EnvVar, envContract.ConfigRedirectEnvVars...); err != nil {
			return err
		}
	}
	if a.AuthHome != "" {
		if !filepath.IsAbs(a.AuthHome) {
			return errors.New("isolated authentication home must be absolute")
		}
		return isolation.ValidateIsolatedPath(a.AuthHome, homeDir, envContract.ProtectedHostPaths, forbiddenPaths...)
	}
	return nil
}

// ResolveAuth supplies Host defaults and normalizes local paths before
// validating a selector. The order of supported modes supplies the default
// when the contract omits default_mode.
func (reg Registration) ResolveAuth(a AuthSelector, homeDir string, forbiddenPaths ...string) (AuthSelector, error) {
	if a.Mode == "" {
		a.Mode = reg.AuthContract.DefaultMode
		if a.Mode == "" && len(reg.AuthContract.SupportedModes) != 0 {
			a.Mode = reg.AuthContract.SupportedModes[0]
		}
	}
	if a.Mode == AuthEnvVar && a.EnvVar == "" && len(reg.AuthContract.DefaultEnvVars) > 0 {
		a.EnvVar = reg.AuthContract.DefaultEnvVars[0]
	}
	if a.Mode == AuthFile && a.AuthSource == "" {
		a.AuthSource = reg.AuthContract.DefaultAuthFileHint
	}
	if err := a.Validate(); err != nil {
		return AuthSelector{}, err
	}
	if a.Mode == AuthIsolatedLogin && a.AuthHome == "" {
		if !ValidName(reg.Name) || !filepath.IsAbs(homeDir) {
			return AuthSelector{}, errors.New("cannot resolve the default isolated authentication home")
		}
		a.AuthHome = filepath.Join(homeDir, ".csm", "auth", reg.Name)
	}
	for _, path := range []*string{&a.AuthHome, &a.AuthSource} {
		if *path == "" {
			continue
		}
		if relative, ok := strings.CutPrefix(*path, "~/"); ok {
			if !filepath.IsAbs(homeDir) {
				return AuthSelector{}, errors.New("cannot expand authentication path without an absolute home directory")
			}
			*path = filepath.Join(homeDir, relative)
		}
		absolute, err := filepath.Abs(*path)
		if err != nil {
			return AuthSelector{}, err
		}
		*path = absolute
	}
	return a, a.ValidateAgainst(reg.AuthContract, homeDir, reg.EnvironmentContract, forbiddenPaths...)
}

type BuildOptions struct {
	InstanceName string
	Auth         AuthSelector
	// VerificationHome is a Host-created scratch home used only by verification.
	VerificationHome string
	// DispatchBudget optionally enforces a shared hard dispatch turn limit.
	DispatchBudget *dispatchbudget.Guard
}

// RunConfig holds adapter settings to pin before writing a new run.
type RunConfig struct {
	Config json.RawMessage
	BuildOptions
	DefaultIdleTimeout time.Duration
}

type CheckRequest struct {
	Config           json.RawMessage
	ConfigError      error
	Auth             AuthSelector
	Workspace        string
	Timeout          time.Duration
	Policy           executor.Policy
	Resources        executor.ManagedResources
	Preflight        *bool // Used by fixture checks. CEPP readiness always remains local.
	VerificationHome string
}

type BinaryInfo struct {
	Available    bool   `json:"available"`
	ResolvedPath string `json:"resolved_path"`
	Source       string `json:"source"`
}

type AuthPrerequisites struct {
	ResolvedMode          AuthMode   `json:"resolved_mode"`
	SupportedModes        []AuthMode `json:"supported_modes"`
	IsolationCompatible   bool       `json:"isolation_compatible"`
	EnvVarName            string     `json:"env_var_name"`
	EnvAPIKeySet          bool       `json:"env_api_key_set"`
	AuthFilePath          string     `json:"auth_file_path"`
	AuthFilePresent       bool       `json:"auth_file_present"`
	LocalPrerequisitesMet bool       `json:"local_prerequisites_met"`
	AuthHomePath          string     `json:"auth_home_path"`
	AuthHomeReady         bool       `json:"auth_home_ready"`
	LoginRequired         bool       `json:"login_required"`
	LoginHint             string     `json:"login_hint"`
	LiveAuthVerified      bool       `json:"live_auth_verified"`
	Note                  string     `json:"note"`
}

type AuthVerificationLevel string

const (
	AuthVerifyNotApplicable AuthVerificationLevel = "not_applicable"
	AuthVerifyLocalOnly     AuthVerificationLevel = "local_only"
	AuthVerifyLivePassed    AuthVerificationLevel = "live_probe_passed"
	AuthVerifyLiveFailed    AuthVerificationLevel = "live_probe_failed"
)

type EvidenceItem struct {
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

type AuthVerification struct {
	Level                 AuthVerificationLevel `json:"level"`
	LiveAuthVerified      bool                  `json:"live_auth_verified"`
	AuthMode              AuthMode              `json:"auth_mode"`
	EvidenceSource        string                `json:"evidence_source,omitempty"`
	VerifiedScope         string                `json:"verified_scope,omitempty"`
	Limitations           []string              `json:"limitations,omitempty"`
	HostObservedEvidence  []EvidenceItem        `json:"host_observed_evidence,omitempty"`
	AdapterReportedClaims []EvidenceItem        `json:"adapter_reported_claims,omitempty"`
	TargetBinarySHA256    string                `json:"target_binary_sha256,omitempty"`
	HostIntegrityChecked  bool                  `json:"host_integrity_checked"`
	VerifiedAt            time.Time             `json:"verified_at,omitzero"`
	FailureMessage        string                `json:"failure_message,omitempty"`
}

type VerificationMode string

const (
	VerificationOffline VerificationMode = "offline"
	VerificationLive    VerificationMode = "live"
)

type GateStatus string

const (
	GatePassed     GateStatus = "passed"
	GateFailed     GateStatus = "failed"
	GateUnverified GateStatus = "unverified"
)

type GateCheck struct {
	Name   string     `json:"name"`
	Status GateStatus `json:"status"`
}

const LiveAuthProbeCheck = "live_auth_probe"

type GateResult struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Status          GateStatus     `json:"status"`
	HostObserved    []EvidenceItem `json:"host_observed"`
	AdapterReported []EvidenceItem `json:"adapter_reported"`
	VerifiedScope   string         `json:"verified_scope"`
	Limitations     []string       `json:"limitations"`
	Checks          []GateCheck    `json:"checks,omitempty"`
}

type VerificationSummary struct {
	OK               bool     `json:"ok"`
	LiveAuthVerified bool     `json:"live_auth_verified"`
	PassedGates      []string `json:"passed_gates"`
	FailedGates      []string `json:"failed_gates"`
	UnverifiedGates  []string `json:"unverified_gates"`
}

// SummarizeVerification requires all eight gates in the report. An offline
// G7 can pass its local checks while recording an unverified live probe.
func SummarizeVerification(mode VerificationMode, gates []GateResult, liveAuthVerified bool) VerificationSummary {
	summary := VerificationSummary{OK: mode == VerificationOffline || mode == VerificationLive,
		PassedGates: []string{}, FailedGates: []string{}, UnverifiedGates: []string{}}
	var seen [8]bool
	for _, gate := range gates {
		if len(gate.ID) != 2 || gate.ID[0] != 'G' || gate.ID[1] < '1' || gate.ID[1] > '8' || seen[gate.ID[1]-'1'] {
			summary.OK = false
			continue
		}
		seen[gate.ID[1]-'1'] = true
		switch verificationGateStatus(mode, gate) {
		case GatePassed:
			summary.PassedGates = append(summary.PassedGates, gate.ID)
		case GateFailed:
			summary.FailedGates = append(summary.FailedGates, gate.ID)
			summary.OK = false
		case GateUnverified:
			summary.UnverifiedGates = append(summary.UnverifiedGates, gate.ID)
			summary.OK = false
		default:
			summary.OK = false
		}
	}
	summary.OK = summary.OK && len(gates) == len(seen)
	slices.Sort(summary.PassedGates)
	slices.Sort(summary.FailedGates)
	slices.Sort(summary.UnverifiedGates)
	summary.LiveAuthVerified = mode == VerificationLive && liveAuthVerified && slices.Contains(summary.PassedGates, "G7")
	return summary
}

func verificationGateStatus(mode VerificationMode, gate GateResult) GateStatus {
	if gate.Status != GatePassed {
		return gate.Status
	}
	status := GatePassed
	for _, check := range gate.Checks {
		switch {
		case check.Status == GatePassed:
		case check.Status == GateUnverified:
			if mode != VerificationOffline || gate.ID != "G7" || check.Name != LiveAuthProbeCheck {
				status = GateUnverified
			}
		default:
			return GateFailed
		}
	}
	return status
}

type VerificationStatus struct {
	Status           string           `json:"status"`
	Mode             VerificationMode `json:"mode,omitempty"`
	OK               bool             `json:"ok"`
	LiveAuthVerified bool             `json:"live_auth_verified"`
	Reason           string           `json:"reason,omitempty"`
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
	OK       bool   `json:"ok"`
	Executor string `json:"executor"`
	AuthVerification
	AuthPrerequisites  AuthPrerequisites  `json:"auth_prerequisites"`
	VerificationStatus VerificationStatus `json:"verification_status"`
	Checks             []ReadinessCheck   `json:"checks"`
	CLIVersion         *CLIVersionReport  `json:"cli_version,omitempty"`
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

// PolicyStatus is local adapter evidence, independent of live verification.
type PolicyStatus struct {
	Status      string                     `json:"status"`
	Probed      bool                       `json:"probed"`
	Description *cepp.DescribePolicyResult `json:"description,omitempty"`
	SHA256      string                     `json:"sha256,omitempty"`
}

type Registration struct {
	ReadOnlyCodexHome   bool // Set by the host launcher only, never from the manifest.
	Name                string
	Source              string // "builtin" or "plugin" when declared
	Plugin              *PluginMetadata
	Simulated           bool
	Summary             string
	Capabilities        executor.Capabilities
	AuthContract        AuthContract
	EnvironmentContract EnvironmentContract
	SecurityDefaults    executor.SecurityBoundary
	ConfigSchema        map[string]string
	UnsupportedPolicies []string
	VersionSupport      VersionSupport

	// PolicyDescription only calls the adapter when refresh (last argument)
	// is true. The caller passes normalized config, resolved auth and a local probe.
	PolicyDescription func(context.Context, json.RawMessage, AuthSelector, CLIVersionReport, bool) (PolicyStatus, error)
	DefaultConfig     func() json.RawMessage
	ValidateConfig    func(json.RawMessage) (json.RawMessage, error)
	InspectLocal      func(json.RawMessage, AuthSelector) LocalInspection
	Check             func(context.Context, CheckRequest) ReadinessReport
	ProbeVersion      func(context.Context, json.RawMessage) CLIVersionReport
	Build             func(json.RawMessage, BuildOptions) (executor.Executor, error)
	// PrepareRun optionally resolves local runtime references for a new run.
	// Resume uses the pinned values directly through Build.
	PrepareRun     func(context.Context, RunConfig) (RunConfig, error)
	VerifyContract func(context.Context) error
	VerifyFixtures func(context.Context, VerifyFixturesRequest) (VerifyFixturesResult, error)
	RunWorker      func([]string, io.Reader, io.Writer, io.Writer) (int, bool)
}

type VerifyFixturesRequest = cepp.VerifyFixturesParams
type VerifyFixturesResult = cepp.VerifyFixturesResult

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
	if err := reg.EnvironmentContract.Validate(reg.Simulated); err != nil {
		return fmt.Errorf("executor %q has an invalid environment contract: %w", reg.Name, err)
	}
	if err := reg.AuthContract.Validate(); err != nil {
		return fmt.Errorf("executor %q has an invalid auth contract: %w", reg.Name, err)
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
	reg.AuthContract.SupportedModes = slices.Clone(reg.AuthContract.SupportedModes)
	reg.AuthContract.DefaultEnvVars = slices.Clone(reg.AuthContract.DefaultEnvVars)
	reg.EnvironmentContract.ProtectedHostPaths = slices.Clone(reg.EnvironmentContract.ProtectedHostPaths)
	reg.EnvironmentContract.SessionAuthFiles = slices.Clone(reg.EnvironmentContract.SessionAuthFiles)
	reg.EnvironmentContract.AuthStatePaths = slices.Clone(reg.EnvironmentContract.AuthStatePaths)
	reg.EnvironmentContract.ConfigRedirectEnvVars = slices.Clone(reg.EnvironmentContract.ConfigRedirectEnvVars)
	reg.EnvironmentContract.Notes = slices.Clone(reg.EnvironmentContract.Notes)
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
