package workflow

import "context"

type Planner interface {
	Plan(ctx context.Context, in PlannerInput) (PlannerOutput, error)
}

type Builder interface {
	Build(ctx context.Context, in BuilderInput) (BuilderOutput, error)
}

type Verifier interface {
	Verify(ctx context.Context, in VerifierInput) (VerifierOutput, error)
}

type Reviewer interface {
	Review(ctx context.Context, in ReviewerInput) (ReviewerOutput, error)
}

// CodeManager owns Git state independently of the workflow checkpoint.
// Implementations can also expose CheckFailedBuild(context.Context) error
// to check Git ownership when a Builder returns an error.
type CodeManager interface {
	BeforeBuild(ctx context.Context) error
	AfterBuild(ctx context.Context, planVersion int, mode ExecutionMode, stepID string) (*CodeCheckpoint, error)
	// Rollback returns nil for the base commit, which has no active checkpoint.
	Rollback(ctx context.Context, target string, planVersion int) (*CodeCheckpoint, error)
	FinalizeDelivery(ctx context.Context, state State) (*DeliverySummary, error)
}

// VerificationWorktree checks the live checkout around command verification.
type FailedBuildRequest struct {
	Record   FailedAttemptRecord
	Rollback bool
}

// FailedBuildHandler preserves the failed attempt before any requested rollback.
type FailedBuildHandler interface {
	HandleFailedBuild(context.Context, FailedBuildRequest) (*FailedAttemptRecord, error)
}

type VerificationWorktree interface {
	BeforeVerify(context.Context, *CodeCheckpoint) error
	AfterVerify(context.Context) error
}

type Components struct {
	Planner            Planner
	Builder            Builder
	Verifier           Verifier
	Reviewer           Reviewer
	CodeManager        CodeManager
	FailedBuildHandler FailedBuildHandler
	ExecutorMode       string
	Simulated          bool
}
