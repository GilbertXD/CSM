package mockagent

import (
	"context"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/GilbertXD/CSM/internal/workflow"
)

type scriptedCall struct {
	delay        time.Duration
	outcome      string
	errorMessage string
}

type script struct {
	role        string
	calls       []scriptedCall
	defaultCall scriptedCall
	count       atomic.Uint64
}

func (s *script) next(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var callNumber uint64
	for {
		consumed := s.count.Load()
		if consumed == math.MaxUint64 {
			return "", fmt.Errorf("mock %s call cursor exhausted", s.role)
		}
		callNumber = consumed + 1
		if s.count.CompareAndSwap(consumed, callNumber) {
			break
		}
	}
	call := s.defaultCall
	if callNumber <= uint64(len(s.calls)) {
		call = s.calls[callNumber-1]
	}
	if call.delay > 0 {
		timer := time.NewTimer(call.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if call.errorMessage != "" {
		return "", fmt.Errorf("mock %s call %d: %s", s.role, callNumber, call.errorMessage)
	}
	return call.outcome, nil
}

type MockPlanner struct{ script *script }
type MockBuilder struct{ script *script }
type MockVerifier struct{ script *script }
type MockReviewer struct{ script *script }

func (agent *MockPlanner) Plan(ctx context.Context, in workflow.PlannerInput) (workflow.PlannerOutput, error) {
	if _, err := agent.script.next(ctx); err != nil {
		return workflow.PlannerOutput{}, err
	}
	plan := workflow.Plan{
		Version:            in.PlanVersion,
		Summary:            fmt.Sprintf("Mock plan for requirement %q.", in.Requirement),
		AcceptanceCriteria: []string{"The mock verifier passes and the mock reviewer approves."},
	}
	if in.PreviousPlan != nil {
		plan.Steps = append(plan.Steps, fmt.Sprintf("Simulate revising plan v%d using feedback %q.", in.PreviousPlan.Version, in.Feedback))
	}
	plan.Steps = append(plan.Steps, "Simulate building the requested change.", "Simulate verifying and reviewing the build.")
	return workflow.PlannerOutput{
		Plan:      plan,
		Summary:   fmt.Sprintf("Mock planner prepared simulated plan v%d for task %q.", plan.Version, in.TaskID),
		Simulated: true,
	}, nil
}

func (agent *MockBuilder) Build(ctx context.Context, in workflow.BuilderInput) (workflow.BuilderOutput, error) {
	if _, err := agent.script.next(ctx); err != nil {
		return workflow.BuilderOutput{}, err
	}
	return workflow.BuilderOutput{
		PlanVersion:   in.Plan.Version,
		ExecutionMode: in.ExecutionMode,
		Feedback:      in.Feedback,
		Summary:       fmt.Sprintf("Mock builder simulated %s for plan v%d of task %q.", in.ExecutionMode, in.Plan.Version, in.TaskID),
		Simulated:     true,
	}, nil
}

func (agent *MockVerifier) Verify(ctx context.Context, in workflow.VerifierInput) (workflow.VerifierOutput, error) {
	outcome, err := agent.script.next(ctx)
	if err != nil {
		return workflow.VerifierOutput{}, err
	}
	if in.BuildResult.PlanVersion != in.Plan.Version {
		return workflow.VerifierOutput{}, fmt.Errorf("mock verifier received build for plan v%d while verifying plan v%d", in.BuildResult.PlanVersion, in.Plan.Version)
	}
	result := workflow.VerifierOutput{
		PlanVersion: in.BuildResult.PlanVersion,
		Passed:      outcome == "pass",
		Summary:     fmt.Sprintf("Mock verifier reported %s for the simulated %s of plan v%d.", outcome, in.BuildResult.ExecutionMode, in.BuildResult.PlanVersion),
		Simulated:   true,
	}
	if !result.Passed {
		result.Feedback = fmt.Sprintf("Mock verification requests another simulated build for plan v%d.", result.PlanVersion)
	}
	return result, nil
}

func (agent *MockReviewer) Review(ctx context.Context, in workflow.ReviewerInput) (workflow.ReviewerOutput, error) {
	outcome, err := agent.script.next(ctx)
	if err != nil {
		return workflow.ReviewerOutput{}, err
	}
	if in.BuildResult.PlanVersion != in.Plan.Version || in.VerifyResult.PlanVersion != in.Plan.Version || !in.VerifyResult.Passed {
		return workflow.ReviewerOutput{}, fmt.Errorf("mock reviewer needs a build and passing verification for plan v%d but received build v%d and verification v%d (passed=%t)", in.Plan.Version, in.BuildResult.PlanVersion, in.VerifyResult.PlanVersion, in.VerifyResult.Passed)
	}
	result := workflow.ReviewerOutput{
		PlanVersion: in.Plan.Version,
		Decision:    workflow.ReviewDecision(outcome),
		Summary:     fmt.Sprintf("Mock reviewer chose %s for verified plan v%d after a simulated %s.", outcome, in.VerifyResult.PlanVersion, in.BuildResult.ExecutionMode),
		Simulated:   true,
	}
	switch result.Decision {
	case workflow.ReviewDecisionRevise:
		result.Feedback = fmt.Sprintf("Mock review requests a simulated revision of the build for plan v%d.", result.PlanVersion)
	case workflow.ReviewDecisionReplan:
		result.Feedback = fmt.Sprintf("Mock review requests a new simulated plan after plan v%d.", result.PlanVersion)
	}
	return result, nil
}
