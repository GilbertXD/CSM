// Package executor defines a role-independent contract for running coding agents.
package executor

import (
	"context"
	"time"
)

// Executor implementations must return a completed result with a nil error, or
// a non-success result with a matching *ExecutionError.
type Executor interface {
	Name() string
	Capabilities() Capabilities
	Preflight(context.Context, PreflightRequest) error
	Execute(context.Context, ExecuteRequest) (ExecuteResult, error)
}

type Capabilities struct {
	NativeSandbox           bool `json:"native_sandbox"`
	NetworkIsolation        bool `json:"network_isolation"`
	OutputSchema            bool `json:"output_schema"`
	SessionResume           bool `json:"session_resume"`
	InterruptedTurnRecovery bool `json:"interrupted_turn_recovery"`
	StreamingEvents         bool `json:"streaming_events"`
	PausedLimit             bool `json:"paused_limit"` // Reports an execution paused by a usage limit.
	ManagedSkills           bool `json:"managed_skills"`
	ManagedMCP              bool `json:"managed_mcp"`
}

type SecurityBoundary struct {
	NativeSandboxEnforced bool     `json:"native_sandbox_enforced"`
	SandboxMode           string   `json:"sandbox_mode"`
	NetworkIsolated       bool     `json:"network_isolated"`
	ApprovalMode          string   `json:"approval_mode"`
	WorkspacePath         string   `json:"workspace_path"`
	Notes                 []string `json:"notes,omitempty"`
}

type ExecutionDirs struct {
	InstanceConfigDir string // Configuration shared by executions of this instance.
	SessionDataDir    string // Session data retained across executions and resumes.
	StepArtifactDir   string // Private artifacts for a single invocation.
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
	Action       SessionAction `json:"action"`
	RecoveryKind string        `json:"recovery_kind,omitempty"`
	RecoveryKey  string        `json:"recovery_key,omitempty"`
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

type Event struct {
	Timestamp         time.Time
	Kind              EventKind
	EffectiveProgress bool
	Message           string
	RawType           string
}

type PreflightRequest struct {
	Workspace string
	Policy    Policy
}

// ManagedResources describes the resources pinned to a run. SkillDigests
// maps slash-separated paths under SkillsDir to their hex SHA-256 digests.
type ManagedResources struct {
	SkillsDir      string
	SkillDigests   map[string]string
	MCPEnabled     bool
	MCPServerNames []string
}

type ExecuteRequest struct {
	StepID    string
	Workspace string
	Prompt    string
	Dirs      ExecutionDirs
	Policy    Policy
	Session   SessionRef
	Resources ManagedResources
	// OnEvent receives best-effort notifications. Callbacks may outlive
	// Execute, so access to shared state must be synchronized by the caller.
	OnEvent func(Event) `json:"-"`
}

type OutcomeStatus string

const (
	OutcomeCompleted         OutcomeStatus = "completed"
	OutcomeBlocked           OutcomeStatus = "blocked"
	OutcomeFailed            OutcomeStatus = "failed"
	OutcomeTimedOut          OutcomeStatus = "timed_out"
	OutcomeIdleTimedOut      OutcomeStatus = "idle_timed_out"
	OutcomeCanceled          OutcomeStatus = "canceled"
	OutcomePausedLimit       OutcomeStatus = "paused_limit"
	OutcomeInvalidResult     OutcomeStatus = "invalid_result"
	OutcomePolicyUnsupported OutcomeStatus = "policy_unsupported"
)

type FailureKind string

const (
	FailureNone              FailureKind = "none"
	FailurePolicyUnsupported FailureKind = "policy_unsupported"
	FailureBinaryNotFound    FailureKind = "binary_not_found"
	FailureEnvError          FailureKind = "env_error"
	FailureProtocolError     FailureKind = "protocol_error"
	FailureLockConflict      FailureKind = "lock_conflict"
	FailurePausedLimit       FailureKind = "paused_limit"
	FailureTimeout           FailureKind = "timed_out"
	FailureIdleTimeout       FailureKind = "idle_timeout"
	FailureCanceled          FailureKind = "canceled"
	FailureExecutionError    FailureKind = "execution_error"
)

type ExecuteResult struct {
	OK             bool
	Simulated      bool
	Executor       string
	Outcome        OutcomeStatus
	FailureKind    FailureKind
	FailureMessage string
	Reported       *ReportedOutcome
	Observed       ObservedExecution
}

// ReportedOutcome is an unverified agent self-report. Its claims are not
// independent verification evidence.
type ReportedOutcome struct {
	Summary      string
	FilesChanged []string
	CommandsRun  []string
	RisksOrNotes []string
	ErrorType    string
	ErrorDetail  string
}

type Artifacts struct {
	Dir        string
	StdoutLog  string
	StderrLog  string
	OutputFile string
}

type Usage struct {
	InputTokens           int64
	CachedInputTokens     int64
	OutputTokens          int64
	TotalTokens           int64
	ReasoningOutputTokens int64
	Known                 bool
}

// UncachedInputTokens returns the observed input less cached input when both
// counts are consistent.
func (u Usage) UncachedInputTokens() (int64, bool) {
	if !u.Known || u.CachedInputTokens < 0 || u.InputTokens < u.CachedInputTokens {
		return 0, false
	}
	return u.InputTokens - u.CachedInputTokens, true
}

// ObservedExecution describes execution facts collected by the framework.
// ExitCode is -1 when no numeric exit code was observed.
type ObservedExecution struct {
	StepID                 string
	ExitCode               int
	DurationMs             int64
	TimedOut               bool
	IdleTimedOut           bool
	Canceled               bool
	EffectiveProgressCount int64
	LogEventCount          int64
	StdoutBytes            int64
	StderrBytes            int64
	StderrTruncated        bool
	StderrTail             string
	Artifacts              Artifacts
	SecurityBoundary       SecurityBoundary
	Session                SessionRef
	Usage                  Usage
}

type ExecutionError struct {
	Outcome OutcomeStatus
	Kind    FailureKind
	Message string
	Cause   error
}

func (e *ExecutionError) Error() string {
	if e.Message == "" {
		return e.ErrorCode()
	}
	return e.Message
}

func (e *ExecutionError) ErrorCode() string { return string(e.Kind) }

func (e *ExecutionError) Unwrap() error {
	switch e.Kind {
	case FailureTimeout, FailureIdleTimeout:
		return context.DeadlineExceeded
	case FailureCanceled:
		return context.Canceled
	}
	return e.Cause
}
