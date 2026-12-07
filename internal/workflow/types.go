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
	TaskID       string
	Requirement  string
	PlanVersion  int
	PreviousPlan *Plan
	Feedback     string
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
	TaskID       string
	Requirement  string
	Plan         Plan
	BuildResult  BuilderOutput
	VerifyResult VerifierOutput
}

type ReviewerOutput struct {
	PlanVersion int            `json:"plan_version"`
	Decision    ReviewDecision `json:"decision"`
	Feedback    string         `json:"feedback"`
	Summary     string         `json:"summary"`
	Simulated   bool           `json:"simulated"`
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
	TaskID      string    `json:"task_id"`
	Requirement string    `json:"requirement"`
	Limits      RunLimits `json:"limits"`
}

const SimulatedRunDisclaimer = "This run simulates code development with mock agents."

type RunResult struct {
	OK           bool           `json:"ok"`
	Simulated    bool           `json:"simulated"`
	ExecutorMode string         `json:"executor_mode"`
	Disclaimer   string         `json:"disclaimer"`
	TaskID       string         `json:"task_id"`
	Status       Status         `json:"status"`
	State        State          `json:"state"`
	Trace        ExecutionTrace `json:"trace"`
	Error        *ErrorInfo     `json:"error"`
}
