package workflow

import (
	"maps"
	"slices"
)

func (v CLIVersionSnapshot) Clone() CLIVersionSnapshot {
	v.VerifiedVersions = slices.Clone(v.VerifiedVersions)
	return v
}

func (v CLIVersionSnapshot) IsZero() bool {
	return v.BinaryPath == "" && v.BinarySHA256 == "" && v.Raw == "" && v.Normalized == "" &&
		v.Status == "" && len(v.VerifiedVersions) == 0 && !v.UnverifiedAllowed
}

func (r ResourceSnapshot) Clone() ResourceSnapshot {
	r.SkillDigests = maps.Clone(r.SkillDigests)
	r.MCPServerNames = slices.Clone(r.MCPServerNames)
	return r
}

func (r ResourceSnapshot) IsZero() bool {
	return r.SkillsDir == "" && len(r.SkillDigests) == 0 && !r.MCPEnabled && len(r.MCPServerNames) == 0 && r.MCPDigest == ""
}

// Clone copies the checkpoint and its list of changed files.
func (c *CodeCheckpoint) Clone() *CodeCheckpoint {
	cloned := clonePointer(c)
	if cloned != nil {
		cloned.DiffStat.Files = slices.Clone(c.DiffStat.Files)
	}
	return cloned
}

// LastActiveCheckpoint returns the active tip, or nil at the base commit.
func (m CodeCheckpointManifest) LastActiveCheckpoint() *CodeCheckpoint {
	for i := len(m.Checkpoints) - 1; i >= 0; i-- {
		if m.Checkpoints[i].Status == CodeCheckpointActive {
			return m.Checkpoints[i].Clone()
		}
	}
	return nil
}

type Status string

const (
	StatusPending                     Status = "pending"
	StatusRunning                     Status = "running"
	StatusInterrupted                 Status = "interrupted"
	StatusCompleted                   Status = "completed"
	StatusAborted                     Status = "aborted"
	StatusVerifyReworkBudgetExhausted Status = "verify_rework_budget_exhausted"
	StatusReviewReworkBudgetExhausted Status = "review_rework_budget_exhausted"
	StatusReplanBudgetExhausted       Status = "replan_budget_exhausted"
	StatusMaxStepsExceeded            Status = "max_steps_exceeded"
	StatusFailed                      Status = "failed"
	StatusTimedOut                    Status = "timed_out"
	StatusCanceled                    Status = "canceled"
	StatusPausedLimit                 Status = "paused_limit"
)

// AllowsWorktreeCleanup reports whether a run in this status has reached a
// terminal state whose managed worktree may be removed.
func (s Status) AllowsWorktreeCleanup() bool {
	switch s {
	case StatusCompleted,
		StatusAborted,
		StatusVerifyReworkBudgetExhausted,
		StatusReviewReworkBudgetExhausted,
		StatusReplanBudgetExhausted,
		StatusMaxStepsExceeded,
		StatusFailed,
		StatusTimedOut,
		StatusCanceled,
		StatusPausedLimit:
		return true
	default:
		return false
	}
}

// CodedError carries a stable workflow error code across integration layers.
type CodedError interface {
	error
	ErrorCode() string
}

type DiagnosticError interface {
	error
	FailureDiagnostics() *FailureDiagnostics
}

type FailureDiagnostics struct {
	StepID      string      `json:"step_id"`
	ExitCode    int         `json:"exit_code"`
	StderrTail  string      `json:"stderr_tail,omitempty"`
	ArtifactDir string      `json:"artifact_dir"`
	StdoutLog   string      `json:"stdout_log,omitempty"`
	StderrLog   string      `json:"stderr_log,omitempty"`
	OutputFile  string      `json:"output_file,omitempty"`
	Usage       TokenUsage  `json:"usage,omitzero"`
	Session     *SessionRef `json:"session,omitempty"`
}

// StepTokenUsage records the outcome and usage of one allocated executor step.
type StepTokenUsage struct {
	StepID        string              `json:"step_id"`
	Executor      string              `json:"executor"`
	ExecutionMode ExecutionMode       `json:"execution_mode"`
	OK            bool                `json:"ok"`
	Known         bool                `json:"known"`
	Usage         TokenUsageBreakdown `json:"usage"`
}

// RunTokenUsageSummary is derived from per-step artifacts at inspection time.
type RunTokenUsageSummary struct {
	LastStep *StepTokenUsage    `json:"last_step"`
	Steps    []StepTokenUsage   `json:"steps"`
	RunTotal ExecutorTokenTotal `json:"run_total"`
}

type ExecutorTokenTotal struct {
	Scope                 string `json:"scope"`
	ExcludesExternalRoles bool   `json:"excludes_external_roles"`
	Note                  string `json:"note"`
	KnownSteps            int    `json:"known_steps"`
	UnknownSteps          int    `json:"unknown_steps"`
	TotalSteps            int    `json:"total_steps"`
	Completeness          string `json:"completeness"`
	TokenUsageBreakdown
}

type ErrorInfo struct {
	Code        string              `json:"code"`
	Message     string              `json:"message"`
	Node        string              `json:"node"`
	Diagnostics *FailureDiagnostics `json:"diagnostics,omitempty"`
}

type Quotas struct {
	VerifyReworkCount int `json:"verify_rework_count"`
	MaxVerifyReworks  int `json:"max_verify_reworks"`
	ReviewReworkCount int `json:"review_rework_count"`
	MaxReviewReworks  int `json:"max_review_reworks"`
	ReworkCount       int `json:"rework_count"`
	ReplanCount       int `json:"replan_count"`
	MaxReplans        int `json:"max_replans"`
}

// State holds business data for one workflow run. It can be serialized as JSON.
type State struct {
	TaskID         string           `json:"task_id"`
	Requirement    string           `json:"requirement"`
	Plan           *Plan            `json:"plan"`
	PlanVersion    int              `json:"plan_version"`
	PlanHistory    []Plan           `json:"plan_history"`
	BuildResult    *BuilderOutput   `json:"build_result"`
	BuilderSession *SessionRef      `json:"builder_session,omitempty"`
	VerifyResult   *VerifierOutput  `json:"verify_result"`
	ReviewResult   *ReviewerOutput  `json:"review_result"`
	CodeCheckpoint *CodeCheckpoint  `json:"code_checkpoint,omitempty"`
	Delivery       *DeliverySummary `json:"delivery,omitempty"`
	Quotas         Quotas           `json:"quotas"`
	ExecutionMode  ExecutionMode    `json:"execution_mode"`
	LastFeedback   string           `json:"last_feedback"`
	Status         Status           `json:"status"`
	Error          *ErrorInfo       `json:"error"`
}

// Clone returns a snapshot whose pointers and slices can be changed independently.
func (s State) Clone() State {
	cloned := s
	if s.Plan != nil {
		plan := s.Plan.Clone()
		cloned.Plan = &plan
	}
	cloned.PlanHistory = slices.Clone(s.PlanHistory)
	for index := range cloned.PlanHistory {
		cloned.PlanHistory[index] = s.PlanHistory[index].Clone()
	}
	if s.BuildResult != nil {
		output := s.BuildResult.Clone()
		cloned.BuildResult = &output
	}
	cloned.BuilderSession = clonePointer(s.BuilderSession)
	if s.VerifyResult != nil {
		output := s.VerifyResult.Clone()
		cloned.VerifyResult = &output
	}
	cloned.ReviewResult = clonePointer(s.ReviewResult)
	cloned.CodeCheckpoint = s.CodeCheckpoint.Clone()
	cloned.Delivery = clonePointer(s.Delivery)
	if cloned.Delivery != nil {
		cloned.Delivery.DiffStat.Files = slices.Clone(s.Delivery.DiffStat.Files)
		cloned.Delivery.Limitations = slices.Clone(s.Delivery.Limitations)
	}
	cloned.Error = clonePointer(s.Error)
	if cloned.Error != nil {
		cloned.Error.Diagnostics = clonePointer(s.Error.Diagnostics)
		if cloned.Error.Diagnostics != nil {
			cloned.Error.Diagnostics.Session = clonePointer(s.Error.Diagnostics.Session)
		}
	}
	return cloned
}

// Clone copies the builder output and its nested execution metadata.
func (o BuilderOutput) Clone() BuilderOutput {
	o.Reported = clonePointer(o.Reported)
	if o.Reported != nil {
		o.Reported.FilesChanged = slices.Clone(o.Reported.FilesChanged)
		o.Reported.CommandsRun = slices.Clone(o.Reported.CommandsRun)
		o.Reported.RisksOrNotes = slices.Clone(o.Reported.RisksOrNotes)
	}
	o.Observed = clonePointer(o.Observed)
	if o.Observed != nil {
		o.Observed.Session = clonePointer(o.Observed.Session)
		o.Observed.SecurityBoundary.Notes = slices.Clone(o.Observed.SecurityBoundary.Notes)
	}
	return o
}

// Clone returns a plan with independent steps and acceptance criteria.
func (p Plan) Clone() Plan {
	p.VerificationCommands = cloneVerifyCommands(p.VerificationCommands)
	p.Steps = slices.Clone(p.Steps)
	p.AcceptanceCriteria = slices.Clone(p.AcceptanceCriteria)
	return p
}

func clonePointer[T any](source *T) *T {
	if source == nil {
		return nil
	}
	cloned := *source
	return &cloned
}

func (o VerifierOutput) Clone() VerifierOutput {
	if o.Report != nil {
		report := o.Report.Clone()
		o.Report = &report
	}
	return o
}

func (c VerifierConfig) Clone() VerifierConfig {
	c.Commands = cloneVerifyCommands(c.Commands)
	return c
}

func (c VerifierConfig) IsZero() bool {
	return len(c.Commands) == 0 && c.DefaultTimeoutMs == 0 && c.VerifyRepairSessionAction == ""
}

func cloneVerifyCommands(commands []VerifyCommandSpec) []VerifyCommandSpec {
	commands = slices.Clone(commands)
	for i := range commands {
		commands[i] = commands[i].Clone()
	}
	return commands
}
