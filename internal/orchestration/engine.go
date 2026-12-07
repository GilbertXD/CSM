package orchestration

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/cloudwego/eino/compose"
)

const (
	graphName    = "csm_orchestration"
	plannerNode  = "planner"
	builderNode  = "builder"
	verifierNode = "verifier"
	reviewerNode = "reviewer"
	finalizeNode = "finalize"
)

var fixedEdges = [...]struct{ from, to string }{
	{compose.START, plannerNode},
	{plannerNode, builderNode},
	{builderNode, verifierNode},
	{finalizeNode, compose.END},
}

type graphSignal struct {
	From string
}

type runKey struct{}

type runData struct {
	state      workflow.State
	components workflow.Components
	trace      *traceCollector
}

func currentRun(ctx context.Context) *runData {
	return ctx.Value(runKey{}).(*runData)
}

// Engine holds a compiled graph that can serve independent concurrent runs.
type Engine struct {
	runnable compose.Runnable[graphSignal, workflow.State]
}

func NewEngine(ctx context.Context) (*Engine, error) {
	graph := compose.NewGraph[graphSignal, workflow.State](compose.WithGenLocalState(func(ctx context.Context) *workflow.State {
		return &currentRun(ctx).state
	}))
	for _, node := range []struct {
		name string
		body *compose.Lambda
	}{
		{plannerNode, callbackLambda(plan)},
		{builderNode, callbackLambda(build)},
		{verifierNode, callbackLambda(verify)},
		{reviewerNode, callbackLambda(review)},
		{finalizeNode, callbackLambda(finalize)},
	} {
		if err := graph.AddLambdaNode(node.name, node.body, compose.WithNodeName(node.name)); err != nil {
			return nil, fmt.Errorf("add node %s: %w", node.name, err)
		}
	}
	for _, edge := range fixedEdges {
		if err := graph.AddEdge(edge.from, edge.to); err != nil {
			return nil, fmt.Errorf("add edge %s to %s: %w", edge.from, edge.to, err)
		}
	}
	if err := graph.AddBranch(verifierNode, compose.NewGraphBranch(afterVerify, map[string]bool{
		reviewerNode: true, builderNode: true, finalizeNode: true,
	})); err != nil {
		return nil, fmt.Errorf("add verifier branch: %w", err)
	}
	if err := graph.AddBranch(reviewerNode, compose.NewGraphBranch(afterReview, map[string]bool{
		finalizeNode: true, builderNode: true, plannerNode: true,
	})); err != nil {
		return nil, fmt.Errorf("add reviewer branch: %w", err)
	}
	runnable, err := graph.Compile(ctx, compose.WithNodeTriggerMode(compose.AnyPredecessor), compose.WithGraphName(graphName))
	if err != nil {
		return nil, fmt.Errorf("compile orchestration graph: %w", err)
	}
	return &Engine{runnable: runnable}, nil
}

// Run executes the compiled graph with the supplied components and diagnostic
// hook. Stateful component instances, such as mock scripts, belong to one run.
func (engine *Engine) Run(ctx context.Context, req workflow.RunRequest, components workflow.Components, diagnostic func(workflow.TraceEvent)) workflow.RunResult {
	run := &runData{
		state: workflow.State{
			TaskID: req.TaskID, Requirement: req.Requirement,
			Quotas: workflow.Quotas{
				MaxVerifyReworks: req.Limits.MaxVerifyReworks,
				MaxReviewReworks: req.Limits.MaxReviewReworks,
				MaxReplans:       req.Limits.MaxReplans,
			},
			ExecutionMode: workflow.ExecutionModeBuild,
			Status:        workflow.StatusPending,
		},
		components: components,
		trace:      newTraceCollector(diagnostic),
	}
	if run.state.TaskID == "" {
		var id [16]byte
		rand.Read(id[:])
		run.state.TaskID = hex.EncodeToString(id[:])
	}
	if err := req.Validate(); err != nil {
		return run.fail(workflow.StatusFailed, "invalid_request", err.Error(), "")
	}
	if components.Planner == nil || components.Builder == nil || components.Verifier == nil || components.Reviewer == nil {
		return run.fail(workflow.StatusFailed, "invalid_components", "all four workflow components are required", "")
	}
	if err := ctx.Err(); err != nil {
		return run.failInvocation(err)
	}
	run.state.Status = workflow.StatusRunning
	run.recordStateUpdate("", "Workflow started.")
	ctx = context.WithValue(ctx, runKey{}, run)
	state, err := engine.runnable.Invoke(ctx, graphSignal{From: compose.START},
		compose.WithRuntimeMaxSteps(req.Limits.MaxSteps), compose.WithCallbacks(run.trace.handler()))
	if err != nil {
		return run.failInvocation(err)
	}
	run.state = state
	return run.finish()
}

func (run *runData) failInvocation(err error) workflow.RunResult {
	nodeError := run.trace.nodeError()
	status, code := executionFailure(err)
	if nodeError != nil {
		return run.fail(status, nodeError.Code, nodeError.Message, nodeError.Node)
	}
	return run.fail(status, code, err.Error(), "")
}

func executionFailure(err error) (workflow.Status, string) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return workflow.StatusTimedOut, string(workflow.StatusTimedOut)
	case errors.Is(err, context.Canceled):
		return workflow.StatusCanceled, string(workflow.StatusCanceled)
	case errors.Is(err, compose.ErrExceedMaxSteps):
		return workflow.StatusMaxStepsExceeded, string(workflow.StatusMaxStepsExceeded)
	default:
		return workflow.StatusFailed, "graph_error"
	}
}

func (run *runData) fail(status workflow.Status, code, message, node string) workflow.RunResult {
	run.state.Status = status
	run.state.Error = &workflow.ErrorInfo{Code: code, Message: message, Node: node}
	run.recordStateUpdate(node, message)
	return run.finish()
}

func (run *runData) finish() workflow.RunResult {
	state := run.state.Clone()
	summary := "Workflow finished."
	if state.Error != nil {
		summary = state.Error.Message
	}
	run.trace.record(workflow.TraceEvent{
		Type: workflow.TraceRunFinished, PlanVersion: state.PlanVersion, Status: state.Status,
		Summary: summary, Error: state.Error,
	})
	result := workflow.RunResult{
		OK: state.Status == workflow.StatusCompleted, Simulated: run.components.Simulated,
		ExecutorMode: run.components.ExecutorMode, TaskID: state.TaskID, Status: state.Status,
		State: state, Trace: run.trace.result(), Error: state.Error,
	}
	if result.Simulated {
		result.Disclaimer = workflow.SimulatedRunDisclaimer
	}
	return result
}

func plan(ctx context.Context, _ graphSignal) (graphSignal, error) {
	return updateState(ctx, plannerNode, func(state *workflow.State) (string, error) {
		input := workflow.PlannerInput{
			TaskID: state.TaskID, Requirement: state.Requirement,
			PlanVersion: state.PlanVersion + 1, Feedback: state.LastFeedback,
		}
		if state.Plan != nil {
			previous := state.Plan.Clone()
			input.PreviousPlan = &previous
		}
		output, err := currentRun(ctx).components.Planner.Plan(ctx, input)
		if err != nil {
			return "", err
		}
		accepted := output.Plan.Clone()
		accepted.Version = input.PlanVersion
		state.Plan, state.PlanVersion = &accepted, accepted.Version
		state.PlanHistory = append(state.PlanHistory, accepted.Clone())
		state.BuildResult, state.VerifyResult, state.ReviewResult = nil, nil, nil
		return output.Summary, nil
	})
}

func build(ctx context.Context, _ graphSignal) (graphSignal, error) {
	return updateState(ctx, builderNode, func(state *workflow.State) (string, error) {
		output, err := currentRun(ctx).components.Builder.Build(ctx, workflow.BuilderInput{
			TaskID: state.TaskID, Requirement: state.Requirement, Plan: state.Plan.Clone(),
			ExecutionMode: state.ExecutionMode, Feedback: state.LastFeedback,
		})
		if err != nil {
			return "", err
		}
		state.BuildResult = &output
		state.VerifyResult, state.ReviewResult = nil, nil
		return output.Summary, nil
	})
}

func verify(ctx context.Context, _ graphSignal) (graphSignal, error) {
	return updateState(ctx, verifierNode, func(state *workflow.State) (string, error) {
		output, err := currentRun(ctx).components.Verifier.Verify(ctx, workflow.VerifierInput{
			TaskID: state.TaskID, Requirement: state.Requirement, Plan: state.Plan.Clone(), BuildResult: *state.BuildResult,
		})
		if err != nil {
			return "", err
		}
		state.VerifyResult = &output
		return output.Summary, nil
	})
}

func review(ctx context.Context, _ graphSignal) (graphSignal, error) {
	return updateState(ctx, reviewerNode, func(state *workflow.State) (string, error) {
		output, err := currentRun(ctx).components.Reviewer.Review(ctx, workflow.ReviewerInput{
			TaskID: state.TaskID, Requirement: state.Requirement, Plan: state.Plan.Clone(),
			BuildResult: *state.BuildResult, VerifyResult: *state.VerifyResult,
		})
		if err != nil {
			return "", err
		}
		switch output.Decision {
		case workflow.ReviewDecisionApprove, workflow.ReviewDecisionRevise, workflow.ReviewDecisionReplan:
			state.ReviewResult = &output
			return output.Summary, nil
		default:
			return "", fmt.Errorf("invalid review decision %q", output.Decision)
		}
	})
}

func finalize(ctx context.Context, _ graphSignal) (workflow.State, error) {
	var result workflow.State
	_, err := updateState(ctx, finalizeNode, func(state *workflow.State) (string, error) {
		if state.Status == workflow.StatusRunning {
			state.Status = workflow.StatusCompleted
		}
		result = state.Clone()
		return "Final workflow state recorded.", nil
	})
	return result, err
}

func updateState(ctx context.Context, node string, update func(*workflow.State) (string, error)) (graphSignal, error) {
	var event workflow.TraceEvent
	err := compose.ProcessState(ctx, func(_ context.Context, state *workflow.State) error {
		summary, err := update(state)
		if err != nil {
			return err
		}
		event = stateEvent(state, node, summary)
		return nil
	})
	if err != nil {
		return graphSignal{}, err
	}
	currentRun(ctx).trace.record(event)
	return graphSignal{From: node}, nil
}
