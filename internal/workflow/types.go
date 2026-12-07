package workflow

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
	Version            int      `json:"version"`
	Summary            string   `json:"summary"`
	Steps              []string `json:"steps"`
	AcceptanceCriteria []string `json:"acceptance_criteria"`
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
	TaskID        string
	Requirement   string
	Plan          Plan
	ExecutionMode ExecutionMode
	Feedback      string
}

type BuilderOutput struct {
	PlanVersion   int           `json:"plan_version"`
	ExecutionMode ExecutionMode `json:"execution_mode"`
	Feedback      string        `json:"feedback"`
	Summary       string        `json:"summary"`
	Simulated     bool          `json:"simulated"`
}

type VerifierInput struct {
	TaskID      string
	Requirement string
	Plan        Plan
	BuildResult BuilderOutput
}

type VerifierOutput struct {
	PlanVersion int    `json:"plan_version"`
	Passed      bool   `json:"passed"`
	Feedback    string `json:"feedback"`
	Summary     string `json:"summary"`
	Simulated   bool   `json:"simulated"`
}

type ReviewerInput struct {
	TaskID       string         `json:"task_id"`
	Requirement  string         `json:"requirement"`
	Plan         Plan           `json:"plan"`
	BuildResult  BuilderOutput  `json:"build_result"`
	VerifyResult VerifierOutput `json:"verify_result"`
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
)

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
	modes = modes.WithDefaults()
	return modes.Planner == RoleModeMock || modes.Builder == RoleModeMock ||
		modes.Verifier == RoleModeMock || modes.Reviewer == RoleModeMock
}

func (modes RoleModes) ExecutorMode() string {
	if modes.Planner == RoleModeExternal || modes.Reviewer == RoleModeExternal {
		return "hybrid"
	}
	return "mock"
}

type InterruptKind string

const (
	InterruptPlanRequired   InterruptKind = "plan_required"
	InterruptReviewRequired InterruptKind = "review_required"
)

type PendingInterrupt struct {
	InterruptID    string         `json:"interrupt_id"`
	Node           string         `json:"node"`
	Kind           InterruptKind  `json:"kind"`
	Reason         string         `json:"reason"`
	Summary        string         `json:"summary"`
	AllowedActions []string       `json:"allowed_actions"`
	PlanVersion    int            `json:"plan_version"`
	PlannerInput   *PlannerInput  `json:"planner_input,omitempty"`
	ReviewerInput  *ReviewerInput `json:"reviewer_input,omitempty"`
}

type ResumePayload struct {
	InterruptID  string          `json:"interrupt_id"`
	Abort        bool            `json:"abort,omitempty"`
	AbortReason  string          `json:"abort_reason,omitempty"`
	PlanOutput   *PlannerOutput  `json:"plan_output,omitempty"`
	ReviewOutput *ReviewerOutput `json:"review_output,omitempty"`
}

type RunLimits struct {
	MaxVerifyReworks int `json:"max_verify_reworks"`
	MaxReviewReworks int `json:"max_review_reworks"`
	MaxReplans       int `json:"max_replans"`
	MaxSteps         int `json:"max_steps"`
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
	RunID       string    `json:"run_id"`
	TaskID      string    `json:"task_id"`
	Requirement string    `json:"requirement"`
	Limits      RunLimits `json:"limits"`
	RoleModes   RoleModes `json:"role_modes"`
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
	State        State             `json:"state"`
	Trace        ExecutionTrace    `json:"trace"`
	Error        *ErrorInfo        `json:"error"`
}
