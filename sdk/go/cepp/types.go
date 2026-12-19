// Package cepp defines the wire representation of CSM Executor Plugin Protocol v2.
package cepp

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"time"
)

const (
	ProtocolVersion            = "cepp/v2"
	StandardEnvironmentProfile = "csm-isolated-v1"
	JSONRPCVersion             = "2.0"
	MaxControlFrameBytes       = 256 << 10
	MaxExecuteFrameBytes       = 8 << 20
	ExecLockEnv                = "CSM_EXEC_LOCK_FD"
	ExecLockFD                 = 3
)

type Method string

const (
	MethodHandshake            Method = "plugin/handshake"
	MethodValidateConfig       Method = "config/validate"
	MethodInspectLocal         Method = "local/inspect"
	MethodProbeVersion         Method = "version/probe"
	MethodDescribePolicy       Method = "policy/describe"
	MethodDescribeCapabilities Method = "capabilities/describe"
	MethodReadUsageDetail      Method = "usage/detail"
	MethodCheckReadiness       Method = "readiness/check"
	MethodPrepareRun           Method = "run/prepare"
	MethodVerifyFixtures       Method = "verify/fixtures"
	MethodPreflight            Method = "execute/preflight"
	MethodExecuteRun           Method = "execute/run"
	MethodExecuteEvent         Method = "execute/event"
	MethodExecuteCancel        Method = "execute/cancel"
)

type Capabilities struct {
	ProviderRequestLimit    bool `json:"provider_request_limit,omitzero"`
	NativeSandbox           bool `json:"native_sandbox"`
	NetworkIsolation        bool `json:"network_isolation"`
	OutputSchema            bool `json:"output_schema"`
	SessionResume           bool `json:"session_resume"`
	InterruptedTurnRecovery bool `json:"interrupted_turn_recovery"`
	StreamingEvents         bool `json:"streaming_events"`
	PausedLimit             bool `json:"paused_limit"`
	SystemInstruction       bool `json:"system_instruction"`
	ManagedRules            bool `json:"managed_rules"`
	ManagedSkills           bool `json:"managed_skills"`
	ManagedMCP              bool `json:"managed_mcp"`
}

type SecurityBoundary struct {
	NativeSandboxEnforced bool     `json:"native_sandbox_enforced"`
	SandboxMode           string   `json:"sandbox_mode"`
	NetworkIsolated       bool     `json:"network_isolated"`
	ApprovalMode          string   `json:"approval_mode"`
	WorkspacePath         string   `json:"workspace_path,omitzero"`
	Notes                 []string `json:"notes,omitzero"`
}

type VersionSupport struct {
	VerifiedVersions     []string `json:"verified_versions"`
	MinVersion           string   `json:"min_version,omitzero"`
	IncompatibleVersions []string `json:"incompatible_versions,omitzero"`
}

type AuthMode string

const (
	AuthNone          AuthMode = "none"
	AuthNativeAmbient AuthMode = "native_ambient"
	AuthFile          AuthMode = "auth_file"
	AuthEnvVar        AuthMode = "env_var"
	AuthIsolatedLogin AuthMode = "isolated_login"
)

func (mode AuthMode) Valid() bool {
	switch mode {
	case AuthNone, AuthNativeAmbient, AuthFile, AuthEnvVar, AuthIsolatedLogin:
		return true
	}
	return false
}

type AuthContract struct {
	SupportedModes            []AuthMode `json:"supported_modes"`
	DefaultMode               AuthMode   `json:"default_mode,omitzero"`
	DefaultEnvVars            []string   `json:"default_env_vars,omitzero"`
	DefaultAuthFileHint       string     `json:"default_auth_file_hint,omitzero"`
	SupportsNativeAuthRefresh bool       `json:"supports_native_auth_refresh"`
	IsolatedLoginCommand      string     `json:"isolated_login_command,omitzero"` // User-facing command template.
}

type IsolationMechanism string

const (
	IsolationConfigHomeRedirect IsolationMechanism = "config_home_redirect"
	IsolationHomeOverride       IsolationMechanism = "home_override"
	IsolationCLIFlags           IsolationMechanism = "cli_flags"
	IsolationHybrid             IsolationMechanism = "hybrid"
	IsolationBuiltinSimulated   IsolationMechanism = "builtin_simulated"
)

func (mechanism IsolationMechanism) Valid() bool {
	switch mechanism {
	case IsolationConfigHomeRedirect, IsolationHomeOverride, IsolationCLIFlags, IsolationHybrid, IsolationBuiltinSimulated:
		return true
	}
	return false
}

type SandboxOwner string

const (
	SandboxNative        SandboxOwner = "native"
	SandboxHost          SandboxOwner = "host"
	SandboxConfiguration SandboxOwner = "configuration"
)

type EnvironmentContract struct {
	SandboxOwner          SandboxOwner       `json:"sandbox_owner,omitzero"`
	StandardProfile       string             `json:"standard_profile"`
	Mechanism             IsolationMechanism `json:"mechanism"`
	PreservesNativeTools  bool               `json:"preserves_native_tools"`
	ProtectedHostPaths    []string           `json:"protected_host_paths"`
	SessionAuthFiles      []string           `json:"session_auth_files,omitzero"`
	AuthStatePaths        []string           `json:"auth_state_paths,omitzero"`
	ConfigRedirectEnvVars []string           `json:"config_redirect_env_vars,omitzero"`
	Notes                 []string           `json:"notes,omitzero"`
}

// PluginMetadata is shared by the manifest declarations and handshake result.
// The installation paths and entry digest belong to the Host's manifest.
type PluginMetadata struct {
	ProtocolVersion     string              `json:"protocol_version"`
	Name                string              `json:"name"`
	PluginVersion       string              `json:"plugin_version"`
	Simulated           bool                `json:"simulated"`
	Summary             string              `json:"summary"`
	Capabilities        Capabilities        `json:"capabilities"`
	AuthContract        AuthContract        `json:"auth_contract"`
	EnvironmentContract EnvironmentContract `json:"environment_contract"`
	SecurityDefaults    SecurityBoundary    `json:"security_defaults"`
	VersionSupport      VersionSupport      `json:"version_support"`
	ConfigSchema        map[string]string   `json:"config_schema"`
	DefaultConfig       json.RawMessage     `json:"default_config"`
	UnsupportedPolicies []string            `json:"unsupported_policies"`
}

type HandshakeParams struct {
	ProtocolVersion string `json:"protocol_version"`
}

func (p HandshakeParams) Validate() error {
	if p.ProtocolVersion != ProtocolVersion {
		return ErrUnsupportedProtocol
	}
	return nil
}

type AuthSelector struct {
	Mode                   AuthMode `json:"mode,omitzero"`
	EnvVar                 string   `json:"env_var,omitzero"`
	AuthSource             string   `json:"auth_source,omitzero"`
	AuthHome               string   `json:"auth_home,omitzero"`
	AllowNativeAuthRefresh bool     `json:"allow_native_auth_refresh,omitzero"`
}

type ConfigParams struct {
	Config json.RawMessage `json:"config"`
}

type ValidateConfigResult struct {
	Config json.RawMessage `json:"config"` // null on failure
	Error  *ErrorDetail    `json:"error"`  // null on success
}

type InspectLocalParams struct {
	Config json.RawMessage `json:"config"`
	Auth   AuthSelector    `json:"auth"`
}

type BinaryInfo struct {
	Available    bool   `json:"available"`
	ResolvedPath string `json:"resolved_path,omitzero"`
	Source       string `json:"source,omitzero"`
}

type AuthPrerequisites struct {
	ResolvedMode          AuthMode   `json:"resolved_mode"`
	SupportedModes        []AuthMode `json:"supported_modes"`
	IsolationCompatible   bool       `json:"isolation_compatible"`
	LocalPrerequisitesMet bool       `json:"local_prerequisites_met"`
	EnvVarName            string     `json:"env_var_name,omitzero"`
	EnvAPIKeySet          bool       `json:"env_api_key_set"`
	AuthFilePath          string     `json:"auth_file_path,omitzero"`
	AuthFilePresent       bool       `json:"auth_file_present"`
	AuthHomePath          string     `json:"auth_home_path,omitzero"`
	AuthHomeReady         bool       `json:"auth_home_ready"`
	LoginRequired         bool       `json:"login_required"`
	LoginHint             string     `json:"login_hint,omitzero"`
	Note                  string     `json:"note,omitzero"`
}

type InspectLocalResult struct {
	Binary            BinaryInfo        `json:"binary"`
	AuthPrerequisites AuthPrerequisites `json:"auth_prerequisites"`
	EffectiveConfig   json.RawMessage   `json:"effective_config"` // null on failure
	Error             *ErrorDetail      `json:"error"`            // null on success
}

// ProbeVersionResult gives target CLI evidence for the Host to evaluate.
type ProbeVersionResult struct {
	ProbeOK      bool   `json:"probe_ok"`
	BinaryPath   string `json:"binary_path,omitzero"`
	BinarySHA256 string `json:"binary_sha256,omitzero"`
	Raw          string `json:"raw,omitzero"`
	Normalized   string `json:"normalized,omitzero"`
	ProbeError   string `json:"probe_error,omitzero"`
}

type Policy struct {
	MaxProviderRequests     int    `json:"max_provider_requests,omitzero"`
	RequireNativeSandbox    bool   `json:"require_native_sandbox"`
	RequireNetworkIsolation bool   `json:"require_network_isolation"`
	NetworkAccess           bool   `json:"network_access"`
	SandboxMode             string `json:"sandbox_mode,omitzero"`
	ApprovalMode            string `json:"approval_mode,omitzero"`
	Model                   string `json:"model,omitzero"`
	Effort                  string `json:"effort,omitzero"`
	TimeoutMs               int64  `json:"timeout_ms"`
	IdleTimeoutMs           int64  `json:"idle_timeout_ms"`
	MaxStderrBytes          int64  `json:"max_stderr_bytes,omitzero"`
	MaxStdoutLineBytes      int64  `json:"max_stdout_line_bytes,omitzero"`
}

type ManagedResources struct {
	InstructionsFile   string            `json:"instructions_file,omitzero"`
	InstructionsDigest string            `json:"instructions_digest,omitzero"`
	RulesDir           string            `json:"rules_dir,omitzero"`
	RuleDigests        map[string]string `json:"rule_digests,omitzero"`
	SkillsDir          string            `json:"skills_dir,omitzero"`
	SkillDigests       map[string]string `json:"skill_digests,omitzero"`
	MCPEnabled         bool              `json:"mcp_enabled"`
	MCPServerNames     []string          `json:"mcp_server_names,omitzero"`
	MCPFile            string            `json:"mcp_file,omitzero"`
	MCPDigest          string            `json:"mcp_digest,omitzero"`
}

type CheckReadinessParams struct {
	Config    json.RawMessage  `json:"config"`
	Auth      AuthSelector     `json:"auth"`
	Workspace string           `json:"workspace,omitzero"`
	TimeoutMs int64            `json:"timeout_ms"`
	Policy    Policy           `json:"policy"`
	Resources ManagedResources `json:"resources"`
	Preflight *bool            `json:"preflight,omitzero"` // omitted uses the configured default
}

type ReadinessCheck struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Skipped bool   `json:"skipped"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitzero"`
}

type CheckReadinessResult struct {
	OK                bool                `json:"ok"`
	AuthPrerequisites AuthPrerequisites   `json:"auth_prerequisites"`
	Checks            []ReadinessCheck    `json:"checks"`
	CLIVersion        *ProbeVersionResult `json:"cli_version,omitzero"`
}

type VerifyFixturesParams struct {
	SyntheticHome string `json:"synthetic_home"`
	CanaryToken   string `json:"canary_token"`
	SideEffectDir string `json:"side_effect_dir"`
	Mode          string `json:"mode"` // offline or live.
}

type CanaryFileSpec struct {
	Path    string `json:"path"` // Path under SyntheticHome.
	Content string `json:"content"`
}

// SideEffectProbeSpec describes an executable fixture whose execution would
// write a marker inside the Host's SideEffectDir.
type SideEffectProbeSpec struct {
	Path    string `json:"path"` // Path under SyntheticHome.
	Content string `json:"content"`
}

type VerifyFixturesResult struct {
	CanaryFiles      []CanaryFileSpec      `json:"canary_files"`
	SideEffectProbes []SideEffectProbeSpec `json:"side_effect_probes"`
	// For CLIs with no executable startup hook, identify a tested,
	// token-bearing startup configuration relative to SyntheticHome.
	StartupConfigPath string `json:"startup_config_path,omitempty"`
	NativeToolPrompt  string `json:"native_tool_prompt"`
}

type PrepareRunParams struct {
	Config       json.RawMessage `json:"config"`
	InstanceName string          `json:"instance_name,omitzero"`
	Auth         AuthSelector    `json:"auth"`
}

type PrepareRunResult struct {
	Config               json.RawMessage `json:"config"` // null on failure
	InstanceName         string          `json:"instance_name,omitzero"`
	Auth                 AuthSelector    `json:"auth"`
	DefaultIdleTimeoutMs int64           `json:"default_idle_timeout_ms"`
	Error                *ErrorDetail    `json:"error"` // null on success
}

type PreflightParams struct {
	Config       json.RawMessage `json:"config"`
	InstanceName string          `json:"instance_name,omitzero"`
	Auth         AuthSelector    `json:"auth"`
	Workspace    string          `json:"workspace"`
	Policy       Policy          `json:"policy"`
}

type PreflightResult struct {
	Error *ErrorDetail `json:"error"` // null on success
}

type ExecutionDirs struct {
	InstanceConfigDir string `json:"instance_config_dir,omitzero"`
	SessionDataDir    string `json:"session_data_dir,omitzero"`
	StepArtifactDir   string `json:"step_artifact_dir"`
}

type SessionAction string

const (
	SessionNew         SessionAction = "new"
	SessionContinue    SessionAction = "continue"
	SessionRecoverTurn SessionAction = "recover_turn"
)

type SessionRef struct {
	Executor     string        `json:"executor,omitzero"`
	SessionID    string        `json:"session_id,omitzero"`
	EnvID        string        `json:"env_id,omitzero"`
	Action       SessionAction `json:"action"`
	RecoveryKind string        `json:"recovery_kind,omitzero"`
	RecoveryKey  string        `json:"recovery_key,omitzero"`
}

type ExecuteRunParams struct {
	// Set only by a host that launches this execution inside its own sandbox.
	HostSandbox         bool              `json:"host_sandbox,omitzero"`
	Config              json.RawMessage   `json:"config"`
	InstanceName        string            `json:"instance_name,omitzero"`
	Auth                AuthSelector      `json:"auth"`
	StepID              string            `json:"step_id"`
	Workspace           string            `json:"workspace"`
	Prompt              string            `json:"prompt"`
	Dirs                ExecutionDirs     `json:"dirs"`
	Policy              Policy            `json:"policy"`
	Session             SessionRef        `json:"session"`
	Resources           ManagedResources  `json:"resources"`
	SystemInstruction   string            `json:"system_instruction,omitzero"`
	OutputSchema        json.RawMessage   `json:"output_schema,omitzero"`
	RequireOutputSchema bool              `json:"require_output_schema"`
	LaunchEnv           map[string]string `json:"launch_env"` // credentials may be present
}

type AgentOutput struct {
	Text       string          `json:"text,omitzero"`
	Structured json.RawMessage `json:"structured,omitzero"` // explicit null is a JSON value
}

type Artifacts struct {
	StdoutLog  string `json:"stdout_log,omitzero"`
	StderrLog  string `json:"stderr_log,omitzero"`
	OutputFile string `json:"output_file,omitzero"`
}

type Usage struct {
	Known                 bool  `json:"known"`
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
}

// ExecutionReport contains only Plugin-reported facts. The Host derives its
// own process exit code, elapsed time, cancellation and stream event counts.
type ExecutionReport struct {
	TargetExitCode   *int64           `json:"target_exit_code"` // null if unavailable
	DurationMs       int64            `json:"duration_ms,omitzero"`
	StdoutBytes      int64            `json:"stdout_bytes"`
	StderrBytes      int64            `json:"stderr_bytes"`
	StderrTruncated  bool             `json:"stderr_truncated"`
	StderrTail       string           `json:"stderr_tail,omitzero"`
	Artifacts        Artifacts        `json:"artifacts"`
	SecurityBoundary SecurityBoundary `json:"security_boundary"`
	Session          *SessionRef      `json:"session,omitzero"`
	Usage            Usage            `json:"usage"`
}

type ExecuteRunResult struct {
	OK          *bool `json:"ok"`
	ErrorDetail `json:",embed"`
	Output      *AgentOutput     `json:"output"` // null when unavailable
	Reported    *ExecutionReport `json:"reported"`
}

type Timestamp struct{ time.Time }

func (t Timestamp) MarshalJSON() ([]byte, error) {
	return t.UTC().MarshalJSON()
}

func (t *Timestamp) UnmarshalJSON(data []byte) error {
	var value string
	if err := jsonv2.Unmarshal(data, &value); err != nil || !validTimestampFormat(value) {
		return errors.New("expected an RFC3339Nano UTC timestamp")
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return errors.New("invalid RFC3339Nano UTC timestamp")
	}
	t.Time = parsed
	return nil
}

func validTimestampFormat(value string) bool {
	// YYYY-MM-DDTHH:MM:SSZ, optionally with 1–9 fractional digits.
	if len(value) < 20 || len(value) > 30 || value[len(value)-1] != 'Z' {
		return false
	}
	return len(value) == 20 || (len(value) >= 22 && value[19] == '.')
}

type EventKind string

const (
	EventStarted      EventKind = "started"
	EventProgress     EventKind = "progress"
	EventToolActivity EventKind = "tool_activity"
	EventOutputDelta  EventKind = "output_delta"
	EventLog          EventKind = "log"
	EventDiagnostic   EventKind = "diagnostic"
	EventWarning      EventKind = "warning"
	EventCompleted    EventKind = "completed"
)

func (kind EventKind) ProgressEligible() bool {
	return kind == EventProgress || kind == EventToolActivity || kind == EventOutputDelta
}

func (kind EventKind) Valid() bool {
	switch kind {
	case EventStarted, EventProgress, EventToolActivity, EventOutputDelta, EventLog, EventDiagnostic, EventWarning, EventCompleted:
		return true
	}
	return false
}

type ExecuteEventParams struct {
	Timestamp         Timestamp `json:"timestamp"`
	Kind              EventKind `json:"kind"`
	EffectiveProgress bool      `json:"effective_progress"`
	Message           string    `json:"message"`
	RawType           string    `json:"raw_type,omitzero"`
}

type CancelReason string

const (
	CancelTimeout     CancelReason = "timeout"
	CancelIdleTimeout CancelReason = "idle_timeout"
	CancelContext     CancelReason = "canceled"
)

type ExecuteCancelParams struct {
	StepID string       `json:"step_id"`
	Reason CancelReason `json:"reason"`
}
