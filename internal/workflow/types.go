package workflow

import (
	"encoding/json"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/permission"
	"github.com/GilbertXD/CSM/internal/verifier"
)

// ExecutionMode describes why the builder was invoked.
type ExecutionMode string

const (
	ExecutionModeBuild        ExecutionMode = "build"
	ExecutionModeVerifyRework ExecutionMode = "verify_rework"
	ExecutionModeReviewRework ExecutionMode = "review_rework"
	ExecutionModeReplan       ExecutionMode = "replan"
)

type ReviewDecision string

const (
	ReviewDecisionApprove ReviewDecision = "approve"
	ReviewDecisionRevise  ReviewDecision = "revise"
	ReviewDecisionReplan  ReviewDecision = "replan"
)

type Plan struct {
	VerificationCommands []VerifyCommandSpec `json:"verification_commands,omitempty"`
	Version              int                 `json:"version"`
	Summary              string              `json:"summary"`
	Steps                []string            `json:"steps"`
	AcceptanceCriteria   []string            `json:"acceptance_criteria"`
}

type PlannerInput struct {
	TaskID       string `json:"task_id"`
	Requirement  string `json:"requirement"`
	PlanVersion  int    `json:"plan_version"`
	PreviousPlan *Plan  `json:"previous_plan,omitempty"`
	Feedback     string `json:"feedback"`
}

type PlannerOutput struct {
	Plan      Plan   `json:"plan"`
	Summary   string `json:"summary"`
	Simulated bool   `json:"simulated"`
}

type BuilderInput struct {
	TaskID          string
	Requirement     string
	Plan            Plan
	ExecutionMode   ExecutionMode
	Feedback        string
	Session         SessionRef
	ForceNewSession bool
	RetryHint       string
}

type BuilderOutput struct {
	PlanVersion   int                  `json:"plan_version"`
	ExecutionMode ExecutionMode        `json:"execution_mode"`
	Feedback      string               `json:"feedback"`
	Summary       string               `json:"summary"`
	Simulated     bool                 `json:"simulated"`
	Executor      string               `json:"executor,omitempty"`
	Reported      *SelfReportedSummary `json:"reported,omitempty"`
	Observed      *ObservedSummary     `json:"observed,omitempty"`
}

// SelfReportedSummary contains unverified claims supplied by the builder.
type SelfReportedSummary struct {
	Unverified   bool     `json:"unverified"`
	Summary      string   `json:"summary"`
	FilesChanged []string `json:"files_changed,omitempty"`
	CommandsRun  []string `json:"commands_run,omitempty"`
	RisksOrNotes []string `json:"risks_or_notes,omitempty"`
	ErrorType    string   `json:"error_type,omitempty"`
	ErrorDetail  string   `json:"error_detail,omitempty"`
}

// UsageDetail persists optional step-bound extended usage facts reported by a
// CEPP v2 plugin via usage/detail so summary and cost layers never drop fields
// such as cache_write_tokens, provider_requests, provider/model, or billing_mode.
type UsageDetail struct {
	InputIncludesCached      *bool  `json:"input_includes_cached,omitempty"`
	InputIncludesCacheWrite  *bool  `json:"input_includes_cache_write,omitempty"`
	OutputIncludesReasoning  *bool  `json:"output_includes_reasoning,omitempty"`
	CachedInputTokens        *int64 `json:"cached_input_tokens,omitempty"`
	CacheWriteTokens         *int64 `json:"cache_write_tokens,omitempty"`
	ReasoningTokens          *int64 `json:"reasoning_tokens,omitempty"`
	ProviderRequests         *int64 `json:"provider_requests,omitempty"`
	ProviderRequestScope     string `json:"provider_request_scope,omitempty"`
	Source                   string `json:"source,omitempty"`
	Scope                    string `json:"scope,omitempty"`
	SessionID                string `json:"session_id,omitempty"`
	Provider                 string `json:"provider,omitempty"`
	Model                    string `json:"model,omitempty"`
	BillingMode              string `json:"billing_mode,omitempty"`
	ProviderReportedCost     string `json:"provider_reported_cost,omitempty"`
	ProviderReportedCurrency string `json:"provider_reported_currency,omitempty"`
}

func (d *UsageDetail) Clone() *UsageDetail {
	if d == nil {
		return nil
	}
	out := *d
	out.InputIncludesCached = clonePointer(d.InputIncludesCached)
	out.InputIncludesCacheWrite = clonePointer(d.InputIncludesCacheWrite)
	out.OutputIncludesReasoning = clonePointer(d.OutputIncludesReasoning)
	out.CachedInputTokens = clonePointer(d.CachedInputTokens)
	out.CacheWriteTokens = clonePointer(d.CacheWriteTokens)
	out.ReasoningTokens = clonePointer(d.ReasoningTokens)
	out.ProviderRequests = clonePointer(d.ProviderRequests)
	return &out
}

type TokenUsage struct {
	InputTokens           int64        `json:"input_tokens"`
	CachedInputTokens     int64        `json:"cached_input_tokens"`
	OutputTokens          int64        `json:"output_tokens"`
	TotalTokens           int64        `json:"total_tokens"`
	UncachedInputTokens   int64        `json:"uncached_input_tokens,omitempty"`
	ReasoningOutputTokens int64        `json:"reasoning_output_tokens,omitempty"`
	Known                 bool         `json:"known,omitempty"`
	Detail                *UsageDetail `json:"detail,omitempty"`
}

func (u TokenUsage) Clone() TokenUsage {
	u.Detail = u.Detail.Clone()
	return u
}

// TokenUsageBreakdown reports each counter explicitly, including zero counts.
type TokenUsageBreakdown struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	UncachedInputTokens   int64 `json:"uncached_input_tokens"`
	UncachedInputKnown    bool  `json:"uncached_input_known"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

func (u TokenUsage) Breakdown() TokenUsageBreakdown {
	uncached, ok := (executor.Usage{
		InputTokens: u.InputTokens, CachedInputTokens: u.CachedInputTokens, Known: u.Known,
	}).UncachedInputTokens()
	return TokenUsageBreakdown{
		InputTokens: u.InputTokens, CachedInputTokens: u.CachedInputTokens,
		UncachedInputTokens: uncached, UncachedInputKnown: ok,
		OutputTokens: u.OutputTokens, ReasoningOutputTokens: u.ReasoningOutputTokens, TotalTokens: u.TotalTokens,
	}
}

type ObservedSummary struct {
	StepID                 string           `json:"step_id"`
	ExitCode               int              `json:"exit_code"`
	DurationMs             int64            `json:"duration_ms"`
	EffectiveProgressCount int64            `json:"effective_progress_count"`
	LogEventCount          int64            `json:"log_event_count"`
	StdoutBytes            int64            `json:"stdout_bytes"`
	StderrBytes            int64            `json:"stderr_bytes"`
	StderrTruncated        bool             `json:"stderr_truncated"`
	ArtifactDir            string           `json:"artifact_dir"`
	StdoutLog              string           `json:"stdout_log,omitempty"`
	StderrLog              string           `json:"stderr_log,omitempty"`
	OutputFile             string           `json:"output_file,omitempty"`
	SecurityBoundary       SecurityBoundary `json:"security_boundary"`
	Usage                  TokenUsage       `json:"usage,omitzero"`
	Session                *SessionRef      `json:"session,omitempty"`
}

type SecurityBoundary struct {
	NativeSandboxEnforced bool     `json:"native_sandbox_enforced"`
	SandboxMode           string   `json:"sandbox_mode"`
	NetworkIsolated       bool     `json:"network_isolated"`
	ApprovalMode          string   `json:"approval_mode"`
	WorkspacePath         string   `json:"workspace_path"`
	Notes                 []string `json:"notes,omitempty"`
}

type SessionAction string

const (
	SessionActionNew         SessionAction = "new"
	SessionActionContinue    SessionAction = "continue"
	SessionActionRecoverTurn SessionAction = "recover_turn"
)

type SessionRef struct {
	Executor     string        `json:"executor"`
	SessionID    string        `json:"session_id"`
	EnvID        string        `json:"env_id,omitempty"`
	Action       SessionAction `json:"action"`
	RecoveryKind string        `json:"recovery_kind,omitempty"`
	RecoveryKey  string        `json:"recovery_key,omitempty"`
}

type StepAllocation struct {
	StepSeq           int
	StepID            string
	SessionEnvID      string
	InstanceConfigDir string
	SessionDataDir    string
	StepArtifactDir   string
}

type VerifyCommandSpec = verifier.CommandSpec
type TestStats = verifier.TestStats
type VerifyCommandResult = verifier.CommandResult
type VerificationIntegrity = verifier.IntegrityReport
type VerifierSecurityBoundary = verifier.SecurityBoundary
type VerificationReport = verifier.Report

type VerifierConfig struct {
	Commands                  []VerifyCommandSpec `json:"commands,omitempty"`
	DefaultTimeoutMs          int64               `json:"default_timeout_ms,omitempty"`
	VerifyRepairSessionAction SessionAction       `json:"verify_repair_session_action,omitempty"`
}

type VerificationReportRef struct {
	VerifyID         string `json:"verify_id"`
	CheckpointID     string `json:"checkpoint_id"`
	VerifiedCommit   string `json:"verified_commit"`
	PlanVersion      int    `json:"plan_version"`
	CommandSetSHA256 string `json:"command_set_sha256"`
	ReportSHA256     string `json:"report_sha256"`
}

type VerifierInput struct {
	CodeCheckpoint   *CodeCheckpoint
	ChangedTestFiles []string
	TaskID           string
	Requirement      string
	Plan             Plan
	BuildResult      BuilderOutput
}

type VerifierOutput struct {
	Report       *VerificationReport `json:"report,omitempty"`
	ReportSHA256 string              `json:"report_sha256,omitempty"`
	PlanVersion  int                 `json:"plan_version"`
	Passed       bool                `json:"passed"`
	Feedback     string              `json:"feedback"`
	Summary      string              `json:"summary"`
	Simulated    bool                `json:"simulated"`
}

type ReviewerInput struct {
	TaskID         string          `json:"task_id"`
	Requirement    string          `json:"requirement"`
	Plan           Plan            `json:"plan"`
	BuildResult    BuilderOutput   `json:"build_result"`
	VerifyResult   VerifierOutput  `json:"verify_result"`
	CodeCheckpoint *CodeCheckpoint `json:"code_checkpoint,omitempty"`
}

type ReviewerOutput struct {
	PlanVersion int            `json:"plan_version"`
	Decision    ReviewDecision `json:"decision"`
	Feedback    string         `json:"feedback"`
	Summary     string         `json:"summary"`
	Simulated   bool           `json:"simulated"`
}

type RoleMode string

const (
	RoleModeMock     RoleMode = "mock"
	RoleModeExternal RoleMode = "external"
	RoleModeExecutor RoleMode = "executor"
	RoleModeCommand  RoleMode = "command"
)

type ExecutorSelection struct {
	Builder         string `json:"builder,omitempty"`
	BuilderInstance string `json:"builder_instance,omitempty"`
}

// BuilderPolicy contains only policy settings suitable for persisted metadata.
type BuilderPolicy struct {
	RoleVersion             int                  `json:"role_version,omitempty"`
	Permissions             *permission.Snapshot `json:"effective_permissions,omitempty"`
	Model                   string               `json:"model,omitempty"`
	Effort                  string               `json:"effort,omitempty"`
	SandboxMode             string               `json:"sandbox_mode,omitempty"`
	RequireNativeSandbox    bool                 `json:"require_native_sandbox"`
	RequireNetworkIsolation bool                 `json:"require_network_isolation"`
	NetworkAccess           bool                 `json:"network_access"`
	ApprovalMode            string               `json:"approval_mode,omitempty"`
	IdleTimeoutMs           int64                `json:"idle_timeout_ms,omitempty"`
	SessionAction           SessionAction        `json:"session_action,omitempty"`
}

// AuthSelector identifies credential sources without carrying credential data.
type AuthSelector = registry.AuthSelector

// CLIVersionSnapshot pins the identity reported by the Builder's version probe.
type CLIVersionSnapshot struct {
	BinaryPath        string                       `json:"binary_path"`
	BinarySHA256      string                       `json:"binary_sha256,omitempty"`
	Raw               string                       `json:"raw"`
	Normalized        string                       `json:"normalized"`
	Status            registry.CompatibilityStatus `json:"status"`
	VerifiedVersions  []string                     `json:"verified_versions"`
	UnverifiedAllowed bool                         `json:"unverified_allowed"`
}

// EnvironmentVerification pins admission requirements for all Builder steps.
type EnvironmentVerification struct {
	WeakIsolation       bool `json:"weak_isolation,omitempty"`
	AllowUnverified     bool `json:"allow_unverified,omitempty"`
	RequireLiveVerified bool `json:"require_live_verified,omitempty"`
}

// PluginSnapshot pins the installed CEPP manifest and entry executable.
type PluginSnapshot struct {
	Name            string `json:"name"`
	PluginVersion   string `json:"plugin_version"`
	ProtocolVersion string `json:"protocol_version"`
	ManifestSHA256  string `json:"manifest_sha256"`
	BinaryPath      string `json:"binary_path"`
	BinarySHA256    string `json:"binary_sha256"`
}

func (p PluginSnapshot) IsZero() bool { return p == (PluginSnapshot{}) }

// ResourceSnapshot pins the managed resources copied into the run directory.
type ResourceSnapshot struct {
	AssemblyDigest     string            `json:"assembly_digest,omitempty"`
	InstructionsFile   string            `json:"instructions_file,omitempty"`
	InstructionsDigest string            `json:"instructions_digest,omitempty"`
	RulesDir           string            `json:"rules_dir,omitempty"`
	RuleDigests        map[string]string `json:"rule_digests,omitempty"`
	MCPFile            string            `json:"mcp_file,omitempty"`
	SkillsDir          string            `json:"skills_dir,omitempty"`
	SkillDigests       map[string]string `json:"skill_digests,omitempty"`
	MCPEnabled         bool              `json:"mcp_enabled"`
	MCPServerNames     []string          `json:"mcp_server_names,omitempty"`
	MCPDigest          string            `json:"mcp_digest,omitempty"`
}

type RoleModes struct {
	Planner  RoleMode `json:"planner"`
	Builder  RoleMode `json:"builder"`
	Verifier RoleMode `json:"verifier"`
	Reviewer RoleMode `json:"reviewer"`
}

func DefaultRoleModes() RoleModes {
	return RoleModes{
		Planner: RoleModeMock, Builder: RoleModeMock,
		Verifier: RoleModeMock, Reviewer: RoleModeMock,
	}
}

// WithDefaults fills omitted role modes with mock execution.
func (modes RoleModes) WithDefaults() RoleModes {
	for _, mode := range []*RoleMode{&modes.Planner, &modes.Builder, &modes.Verifier, &modes.Reviewer} {
		if *mode == "" {
			*mode = RoleModeMock
		}
	}
	return modes
}

func (modes RoleModes) AnySimulated() bool {
	return modes.AnySimulatedWithBuilder(false)
}

func (modes RoleModes) AnySimulatedWithBuilder(simulatedBuilder bool) bool {
	modes = modes.WithDefaults()
	return modes.Planner == RoleModeMock || modes.Builder == RoleModeMock ||
		modes.Verifier == RoleModeMock || modes.Reviewer == RoleModeMock ||
		(modes.Builder == RoleModeExecutor && simulatedBuilder)
}

func (modes RoleModes) ExecutorMode() string {
	if modes.Planner == RoleModeExternal || modes.Reviewer == RoleModeExternal {
		return "hybrid"
	}
	if modes.Builder == RoleModeExecutor {
		return "executor"
	}
	return "mock"
}

func (modes RoleModes) SimulationDisclaimer() string {
	return modes.SimulationDisclaimerForBuilder(false)
}

func (modes RoleModes) SimulationDisclaimerForBuilder(realBuilder bool) string {
	modes = modes.WithDefaults()
	if realBuilder && !modes.AnySimulatedWithBuilder(false) {
		return ""
	}
	if modes.Builder == RoleModeExecutor && realBuilder && modes.Verifier == RoleModeMock {
		return "The Builder executor performs real code execution. The Mock Verifier provides simulated verification."
	}
	if modes.Builder == RoleModeExecutor {
		return "This run includes simulated agent work or verification."
	}
	return SimulatedRunDisclaimer
}

type InterruptKind string

const (
	InterruptBuilderPausedLimit InterruptKind = "builder_paused_limit"
	InterruptPlanRequired       InterruptKind = "plan_required"
	InterruptReviewRequired     InterruptKind = "review_required"
)

type FaultCategory string

const (
	FaultEnvTransient FaultCategory = "env_transient"
	FaultProtocol     FaultCategory = "protocol"
	FaultPausedLimit  FaultCategory = "paused_limit"
	FaultNonRetryable FaultCategory = "non_retryable"
)

// ClassifyBuilderFault identifies the applicable budget or pause. It does
// not establish whether repeating an execution is safe.
func ClassifyBuilderFault(code string, retryable bool) FaultCategory {
	switch code {
	case "idle_timeout":
		return FaultEnvTransient
	case "env_error":
		if retryable {
			return FaultEnvTransient
		}
	case "protocol_error":
		return FaultProtocol
	case "paused_limit":
		return FaultPausedLimit
	}
	return FaultNonRetryable
}

type PausedLimitInfo struct {
	Diagnostics        *FailureDiagnostics `json:"diagnostics,omitempty"`
	WorktreeRolledBack bool                `json:"worktree_rolled_back"`
}

type PendingInterrupt struct {
	PausedLimit    *PausedLimitInfo `json:"paused_limit,omitempty"`
	InterruptID    string           `json:"interrupt_id"`
	Node           string           `json:"node"`
	Kind           InterruptKind    `json:"kind"`
	Reason         string           `json:"reason"`
	Summary        string           `json:"summary"`
	AllowedActions []string         `json:"allowed_actions"`
	PlanVersion    int              `json:"plan_version"`
	PlannerInput   *PlannerInput    `json:"planner_input,omitempty"`
	ReviewerInput  *ReviewerInput   `json:"reviewer_input,omitempty"`
}

type ResumePayload struct {
	ResumeBuild  bool            `json:"resume_build,omitempty"`
	InterruptID  string          `json:"interrupt_id"`
	Abort        bool            `json:"abort,omitempty"`
	AbortReason  string          `json:"abort_reason,omitempty"`
	PlanOutput   *PlannerOutput  `json:"plan_output,omitempty"`
	ReviewOutput *ReviewerOutput `json:"review_output,omitempty"`
	RollbackTo   string          `json:"rollback_to,omitempty"`
}

type WorkspaceMode string

const (
	WorkspaceModeDirect   WorkspaceMode = "direct"
	WorkspaceModeWorktree WorkspaceMode = "worktree"
)

// WorkspaceSnapshot records the identity and base of the execution worktree.
type WorkspaceSnapshot struct {
	Mode                 WorkspaceMode `json:"mode"`
	RepoRoot             string        `json:"repo_root,omitempty"`
	BaseBranch           string        `json:"base_branch,omitempty"`
	BaseCommit           string        `json:"base_commit,omitempty"`
	WorktreePath         string        `json:"worktree_path,omitempty"`
	WorktreeGitDir       string        `json:"worktree_git_dir,omitempty"`
	Branch               string        `json:"branch,omitempty"`
	MainRepoDirtyAtStart bool          `json:"main_repo_dirty_at_start"`
	MainRepoDirtyCount   int           `json:"main_repo_dirty_count"`
	IsolationNote        string        `json:"isolation_note,omitempty"`
}

type DiffStat struct {
	FilesChanged int      `json:"files_changed"`
	Insertions   int      `json:"insertions"`
	Deletions    int      `json:"deletions"`
	Files        []string `json:"files"`
}

const (
	CodeCheckpointActive           = "active"
	CodeCheckpointRolledBack       = "rolled_back"
	CodeCheckpointPostBuild        = "post_build"
	CodeCheckpointPostVerifyRepair = "post_verify_repair"
	CodeCheckpointPostReviewRepair = "post_review_repair"
)

type CodeCheckpoint struct {
	ID            string        `json:"id"`
	Kind          string        `json:"kind"`
	Status        string        `json:"status"`
	CommitSHA     string        `json:"commit_sha"`
	ParentSHA     string        `json:"parent_sha"`
	GitRef        string        `json:"git_ref,omitempty"`
	EmptyDiff     bool          `json:"empty_diff"`
	DiffStat      DiffStat      `json:"diff_stat"`
	PlanVersion   int           `json:"plan_version"`
	ExecutionMode ExecutionMode `json:"execution_mode"`
	StepID        string        `json:"step_id,omitempty"`
	CreatedAt     time.Time     `json:"created_at"`
}

// CodeCheckpointRef returns the private Git ref name that pins a code
// checkpoint commit against Git garbage collection.
func CodeCheckpointRef(runID, checkpointID string) string {
	return "refs/csm/" + runID + "/checkpoints/" + checkpointID
}

type CodeRollback struct {
	TargetID      string    `json:"target_id"`
	FromHead      string    `json:"from_head"`
	ToHead        string    `json:"to_head"`
	PlanVersion   int       `json:"plan_version"`
	RolledBackIDs []string  `json:"rolled_back_ids"`
	CreatedAt     time.Time `json:"created_at"`
}

type CodeCheckpointManifest struct {
	RunID       string           `json:"run_id"`
	BaseCommit  string           `json:"base_commit"`
	ActiveHead  string           `json:"active_head"`
	Checkpoints []CodeCheckpoint `json:"checkpoints"`
	Rollbacks   []CodeRollback   `json:"rollbacks"`
}

type DeliverySummary struct {
	VerifiedCommit           string   `json:"verified_commit"`
	VerificationReportID     string   `json:"verification_report_id,omitempty"`
	VerificationReportSHA256 string   `json:"verification_report_sha256,omitempty"`
	GitCommitBound           bool     `json:"git_commit_bound"`
	Branch                   string   `json:"branch"`
	FinalCommit              string   `json:"final_commit"`
	WorktreeClean            bool     `json:"worktree_clean"`
	DiffStat                 DiffStat `json:"diff_stat"`
	VerificationMode         RoleMode `json:"verification_mode"`
	CodeVerified             bool     `json:"code_verified"`
	VerificationNote         string   `json:"verification_note"`
	MainRepoDirtyAtStart     bool     `json:"main_repo_dirty_at_start"`
	MainRepoDirtyCount       int      `json:"main_repo_dirty_count"`
	Limitations              []string `json:"limitations"`
}

type RunLimits struct {
	MaxEnvRetries      int   `json:"max_env_retries"`
	MaxProtocolRetries int   `json:"max_protocol_retries"`
	RetryBackoffMs     int64 `json:"retry_backoff_ms"`
	MaxVerifyReworks   int   `json:"max_verify_reworks"`
	MaxReviewReworks   int   `json:"max_review_reworks"`
	MaxReplans         int   `json:"max_replans"`
	MaxSteps           int   `json:"max_steps"`
}

func DefaultRunLimits() RunLimits {
	return RunLimits{
		MaxVerifyReworks: 4,
		MaxReviewReworks: 3,
		MaxReplans:       2,
		MaxSteps:         64,
	}
}

type RunRequest struct {
	VerifierConfig    VerifierConfig    `json:"verifier_config,omitzero"`
	RunID             string            `json:"run_id"`
	TaskID            string            `json:"task_id"`
	Requirement       string            `json:"requirement"`
	Limits            RunLimits         `json:"limits"`
	RoleModes         RoleModes         `json:"role_modes"`
	ExecutorSelection ExecutorSelection `json:"executor_selection,omitzero"`
	Workspace         string            `json:"workspace,omitempty"`
	WorkspaceMode     WorkspaceMode     `json:"workspace_mode,omitempty"`
	WorkspaceSpec     WorkspaceSnapshot `json:"workspace_spec,omitzero"`
	BuilderPolicy     BuilderPolicy     `json:"builder_policy,omitzero"`
	// BuilderConfig is an adapter-validated, non-sensitive JSON object.
	BuilderConfig json.RawMessage `json:"builder_config,omitempty"`
	// CLI executor runs pin a version. In-process builders may omit the snapshot.
	BuilderCLIVersion  CLIVersionSnapshot      `json:"builder_cli_version,omitzero"`
	BuilderPlugin      PluginSnapshot          `json:"builder_plugin,omitzero"`
	BuilderEnvironment EnvironmentVerification `json:"builder_environment,omitzero"`
	BuilderAuth        AuthSelector            `json:"builder_auth,omitzero"`
	BuilderResources   ResourceSnapshot        `json:"builder_resources,omitzero"`
}

const SimulatedRunDisclaimer = "This run simulates code development with mock agents."

type RunResult struct {
	OK           bool              `json:"ok"`
	Simulated    bool              `json:"simulated"`
	ExecutorMode string            `json:"executor_mode"`
	Disclaimer   string            `json:"disclaimer"`
	RunID        string            `json:"run_id"`
	TaskID       string            `json:"task_id"`
	RoleModes    RoleModes         `json:"role_modes"`
	Status       Status            `json:"status"`
	Interrupt    *PendingInterrupt `json:"interrupt"`
	ResumeCount  int               `json:"resume_count"`
	Delivery     *DeliverySummary  `json:"delivery,omitempty"`
	State        State             `json:"state"`
	Trace        ExecutionTrace    `json:"trace"`
	Error        *ErrorInfo        `json:"error"`
}
