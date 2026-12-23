// Package executor defines a role-independent contract for running coding agents.
package executor

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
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
	ProviderRequestLimit    bool `json:"provider_request_limit,omitzero"`
	NativeSandbox           bool `json:"native_sandbox"`
	NetworkIsolation        bool `json:"network_isolation"`
	OutputSchema            bool `json:"output_schema"`
	SessionResume           bool `json:"session_resume"`
	InterruptedTurnRecovery bool `json:"interrupted_turn_recovery"`
	StreamingEvents         bool `json:"streaming_events"`
	PausedLimit             bool `json:"paused_limit"` // Reports an execution paused by a usage limit.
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
	WorkspacePath         string   `json:"workspace_path"`
	Notes                 []string `json:"notes,omitempty"`
}

type ExecutionDirs struct {
	InstanceConfigDir string // Immutable configuration snapshot shared by executions of this run.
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
	EnvID        string        `json:"env_id,omitempty"` // Assigned by the Host.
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
	InstructionsFile   string
	InstructionsDigest string
	RulesDir           string
	RuleDigests        map[string]string
	SkillsDir          string
	SkillDigests       map[string]string
	MCPEnabled         bool
	MCPServerNames     []string
	MCPFile            string
	MCPDigest          string
}

type ExecuteRequest struct {
	StepID            string
	Workspace         string
	Prompt            string
	Dirs              ExecutionDirs
	Policy            Policy
	Session           SessionRef
	Resources         ManagedResources
	SystemInstruction string
	// OutputSchema describes the requested output format. Security and sandbox
	// isolation are enforced independently of this schema.
	OutputSchema        json.RawMessage
	RequireOutputSchema bool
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
	FailureModelUnavailable  FailureKind = "model_unavailable"
	FailureAuthRejected      FailureKind = "auth_rejected"
	FailureRequestBudget     FailureKind = "request_budget_exhausted"
	FailureQuotaExhausted    FailureKind = "quota_exhausted"
	FailureNone              FailureKind = "none"
	FailurePolicyUnsupported FailureKind = "policy_unsupported"
	FailureBinaryNotFound    FailureKind = "binary_not_found"
	FailureEnvError          FailureKind = "env_error"
	FailureProtocolError     FailureKind = "protocol_error"
	FailureLockConflict      FailureKind = "lock_conflict"
	FailurePausedLimit       FailureKind = "paused_limit"
	FailureTimeout           FailureKind = "timed_out"
	FailureIdleTimeout       FailureKind = "idle_timeout"
	FailureToolLoop          FailureKind = "tool_loop"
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
	Retryable      bool `json:"retryable,omitempty"`
	Output         *AgentOutput
	Observed       ObservedExecution
}

// AgentOutput is unverified agent output. Callers must independently verify
// any claims in it, even when Structured conforms to the requested schema.
type AgentOutput struct {
	Text       string
	Structured json.RawMessage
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

// UsageDetail carries optional step-bound extended usage facts reported via
// the negotiated usage/detail method without altering legacy cepp/v2 frames.
type UsageDetail struct {
	InputIncludesCached      *bool           `json:"input_includes_cached,omitempty"`
	InputIncludesCacheWrite  *bool           `json:"input_includes_cache_write,omitempty"`
	OutputIncludesReasoning  *bool           `json:"output_includes_reasoning,omitempty"`
	CachedInputTokens        *int64          `json:"cached_input_tokens,omitempty"`
	CacheWriteTokens         *int64          `json:"cache_write_tokens,omitempty"`
	ReasoningTokens          *int64          `json:"reasoning_tokens,omitempty"`
	ProviderRequests         *int64          `json:"provider_requests,omitempty"`
	ProviderRequestScope     string          `json:"provider_request_scope,omitempty"`
	Source                   string          `json:"source,omitempty"`
	Scope                    string          `json:"scope,omitempty"`
	SessionID                string          `json:"session_id,omitempty"`
	Provider                 string          `json:"provider,omitempty"`
	Model                    string          `json:"model,omitempty"`
	BillingMode              string          `json:"billing_mode,omitempty"`
	ProviderReportedCost     string          `json:"provider_reported_cost,omitempty"`
	ProviderReportedCurrency string          `json:"provider_reported_currency,omitempty"`
	RawUsage                 json.RawMessage `json:"raw_usage,omitempty"`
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
	StepID   string
	ExitCode int
	// ReportedTargetExitCode is supplied by an external plugin for its own CLI.
	ReportedTargetExitCode *int64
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
	UsageDetail            *UsageDetail
}

type ExecutionError struct {
	// ReplaySafe is host evidence that the operation never started or had
	// no external effects. Never populate it from a plugin or retry hint.
	ReplaySafe bool `json:"-"`
	Outcome    OutcomeStatus
	Kind       FailureKind
	Message    string
	Cause      error
	Retryable  bool `json:"retryable,omitempty"`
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

var transientHTTPStatus = regexp.MustCompile(`\b(?:http(?:/[0-9.]+)?(?: status)?|status code)[ :=]+(?:429|500|502|503|504)\b`)

// IsTransientUpstreamDiagnostic recognizes known upstream failures in a
// structured provider diagnostic. Callers must exclude arbitrary log text.
func IsTransientUpstreamDiagnostic(message string) bool {
	message = strings.ToLower(message)
	for _, marker := range []string{
		"401", "403", "unauthorized", "forbidden", "api key", "credential",
		"authentication", "certificate", "invalid configuration", "invalid proxy",
	} {
		if strings.Contains(message, marker) {
			return false
		}
	}
	for _, marker := range []string{
		"connection reset", "connection refused", "network is unreachable",
		"tls handshake timeout", "tls handshake eof", "tls handshake: eof",
		"stream disconnected", "stream reset", "upstream request timeout",
		"proxy connection closed", "proxy connect timeout", "temporary failure in name resolution",
		"429 too many requests", "500 internal server error", "502 bad gateway",
		"503 service unavailable", "504 gateway timeout",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return transientHTTPStatus.MatchString(message)
}

func TransientUpstreamError(message string) *ExecutionError {
	return &ExecutionError{Outcome: OutcomeFailed, Kind: FailureEnvError, Message: message, Retryable: true}
}
