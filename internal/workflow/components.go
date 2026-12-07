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

type Components struct {
	Planner      Planner
	Builder      Builder
	Verifier     Verifier
	Reviewer     Reviewer
	ExecutorMode string
	Simulated    bool
}
