package workflow

import "slices"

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
)

type ErrorInfo struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Node    string `json:"node"`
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
	TaskID        string          `json:"task_id"`
	Requirement   string          `json:"requirement"`
	Plan          *Plan           `json:"plan"`
	PlanVersion   int             `json:"plan_version"`
	PlanHistory   []Plan          `json:"plan_history"`
	BuildResult   *BuilderOutput  `json:"build_result"`
	VerifyResult  *VerifierOutput `json:"verify_result"`
	ReviewResult  *ReviewerOutput `json:"review_result"`
	Quotas        Quotas          `json:"quotas"`
	ExecutionMode ExecutionMode   `json:"execution_mode"`
	LastFeedback  string          `json:"last_feedback"`
	Status        Status          `json:"status"`
	Error         *ErrorInfo      `json:"error"`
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
	cloned.BuildResult = clonePointer(s.BuildResult)
	cloned.VerifyResult = clonePointer(s.VerifyResult)
	cloned.ReviewResult = clonePointer(s.ReviewResult)
	cloned.Error = clonePointer(s.Error)
	return cloned
}

// Clone returns a plan with independent steps and acceptance criteria.
func (p Plan) Clone() Plan {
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
