package orchestration

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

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
	builderExecutor   string
	id                string
	modes             workflow.RoleModes
	state             workflow.State
	components        workflow.Components
	trace             *traceCollector
	resumeCount       int
	interruptID       string
	checkpointEnabled bool
	limits            workflow.RunLimits
	pending           workflow.PendingInterrupt
}

func currentRun(ctx context.Context) *runData {
	return ctx.Value(runKey{}).(*runData)
}

func (run *runData) syncState(state *workflow.State) {
	run.state = state.Clone()
}

// Engine holds a compiled graph that can serve independent concurrent runs.
type Engine struct {
	runnable          compose.Runnable[graphSignal, workflow.State]
	checkpointEnabled bool
}

func NewEngine(ctx context.Context) (*Engine, error) {
	return newEngine(ctx, nil)
}

func NewEngineWithStore(ctx context.Context, blobs BlobStore) (*Engine, error) {
	if blobs == nil {
		return nil, errors.New("checkpoint store is required")
	}
	return newEngine(ctx, blobs)
}

func newEngine(ctx context.Context, blobs BlobStore) (*Engine, error) {
	graph := compose.NewGraph[graphSignal, workflow.State](compose.WithGenLocalState(func(ctx context.Context) *workflow.State {
		state := currentRun(ctx).state.Clone()
		return &state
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
	options := []compose.GraphCompileOption{
		compose.WithNodeTriggerMode(compose.AnyPredecessor), compose.WithGraphName(graphName),
	}
	if blobs != nil {
		options = append(options, compose.WithCheckPointStore(checkpointStore{BlobStore: blobs}))
	}
	runnable, err := graph.Compile(ctx, options...)
	if err != nil {
		return nil, fmt.Errorf("compile orchestration graph: %w", err)
	}
	return &Engine{runnable: runnable, checkpointEnabled: blobs != nil}, nil
}

// Run executes the compiled graph with the supplied components and diagnostic
// hook. Stateful component instances, such as mock scripts, belong to one run.
func (engine *Engine) Run(ctx context.Context, req workflow.RunRequest, components workflow.Components, diagnostic func(workflow.TraceEvent)) workflow.RunResult {
	run := &runData{
		id: req.RunID, modes: req.RoleModes.WithDefaults(), builderExecutor: req.ExecutorSelection.Builder,
		limits: req.Limits, checkpointEnabled: engine.checkpointEnabled && req.RunID != "",
		state: workflow.State{
			TaskID: req.TaskID, Requirement: req.Requirement,
			Quotas: workflow.Quotas{
				MaxVerifyReworks: req.Limits.MaxVerifyReworks,
				MaxReviewReworks: req.Limits.MaxReviewReworks,
				MaxReplans:       req.Limits.MaxReplans,
				MaxEnvRetries:    req.Limits.MaxEnvRetries, MaxProtocolRetries: req.Limits.MaxProtocolRetries,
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
	if run.modes.ExecutorMode() == "hybrid" && (!engine.checkpointEnabled || req.RunID == "") {
		return run.fail(workflow.StatusFailed, "invalid_request", "external roles require a run ID and checkpoint store", "")
	}
	if err := validateComponents(run.modes, components); err != nil {
		return run.fail(workflow.StatusFailed, "invalid_components", err.Error(), "")
	}
	if (req.WorkspaceMode == workflow.WorkspaceModeWorktree || req.WorkspaceSpec.Mode == workflow.WorkspaceModeWorktree) &&
		components.CodeManager == nil {
		return run.fail(workflow.StatusFailed, "invalid_components", "worktree mode requires a code manager", "")
	}
	if err := ctx.Err(); err != nil {
		return run.failInvocation(err)
	}
	run.state.Status = workflow.StatusRunning
	run.recordStateUpdate("", "Workflow started.")
	if engine.checkpointEnabled && req.RunID != "" {
		return engine.invoke(ctx, run, req.Limits.MaxSteps, compose.WithWriteToCheckPointID(req.RunID))
	}
	return engine.invoke(ctx, run, req.Limits.MaxSteps)
}

func validateComponents(modes workflow.RoleModes, components workflow.Components) error {
	if components.Builder == nil || components.Verifier == nil ||
		(modes.Planner == workflow.RoleModeMock && components.Planner == nil) ||
		(modes.Reviewer == workflow.RoleModeMock && components.Reviewer == nil) {
		if modes.ExecutorMode() == "mock" {
			return errors.New("all four workflow components are required")
		}
		return errors.New("mock components are required for each role in mock mode")
	}
	return nil
}

func (engine *Engine) invoke(ctx context.Context, run *runData, maxSteps int, options ...compose.Option) workflow.RunResult {
	ctx = context.WithValue(ctx, runKey{}, run)
	options = append(options, compose.WithRuntimeMaxSteps(maxSteps), compose.WithCallbacks(run.trace.handler()))
	state, err := engine.runnable.Invoke(ctx, graphSignal{From: compose.START}, options...)
	switch info, interrupted := compose.ExtractInterruptInfo(err); {
	case interrupted:
		return run.pause(info)
	case errors.Is(err, errExternalAbort) && run.state.Status == workflow.StatusAborted:
		run.recordStateUpdate(run.state.Error.Node, run.state.Error.Message)
		return run.finish()
	case err != nil:
		return run.failInvocation(err)
	default:
		run.syncState(&state)
		return run.finish()
	}
}

func (run *runData) failInvocation(err error) workflow.RunResult {
	nodeError := run.trace.nodeError()
	if nodeError != nil {
		if run.state.Error != nil && run.state.Error.Node == nodeError.Node {
			nodeError.Diagnostics = run.state.Error.Diagnostics
		}
		return run.fail(failureStatus(nodeError.Code), nodeError.Code, nodeError.Message, nodeError.Node)
	}
	status, code := executionFailure(err, "graph_error")
	return run.fail(status, code, err.Error(), "")
}

func executionFailure(err error, fallback string) (workflow.Status, string) {
	var coded workflow.CodedError
	code := fallback
	switch {
	case errors.As(err, &coded) && coded.ErrorCode() != "":
		code = coded.ErrorCode()
	case errors.Is(err, context.DeadlineExceeded):
		code = "timed_out"
	case errors.Is(err, context.Canceled):
		code = "canceled"
	case errors.Is(err, compose.ErrExceedMaxSteps):
		code = string(workflow.StatusMaxStepsExceeded)
	}
	return failureStatus(code), code
}

func failureStatus(code string) workflow.Status {
	switch code {
	case "timed_out", "idle_timeout":
		return workflow.StatusTimedOut
	case "canceled":
		return workflow.StatusCanceled
	case string(workflow.StatusEnvRetryBudgetExhausted):
		return workflow.StatusEnvRetryBudgetExhausted
	case string(workflow.StatusProtocolRetryBudgetExhausted):
		return workflow.StatusProtocolRetryBudgetExhausted
	case string(workflow.StatusMaxStepsExceeded):
		return workflow.StatusMaxStepsExceeded
	default:
		return workflow.StatusFailed
	}
}

func (run *runData) fail(status workflow.Status, code, message, node string) workflow.RunResult {
	run.state.Status = status
	var diagnostics *workflow.FailureDiagnostics
	if run.state.Error != nil && run.state.Error.Node == node {
		diagnostics = run.state.Error.Diagnostics
	}
	run.state.Error = &workflow.ErrorInfo{Code: code, Message: message, Node: node, Diagnostics: diagnostics}
	run.recordStateUpdate(node, message)
	return run.finish()
}

func (run *runData) finish() workflow.RunResult {
	summary := "Workflow finished."
	if run.state.Error != nil {
		summary = run.state.Error.Message
	}
	run.trace.record(workflow.TraceEvent{
		Type: workflow.TraceRunFinished, PlanVersion: run.state.PlanVersion, Status: run.state.Status,
		Summary: summary, Error: run.state.Error,
	})
	return run.result(nil)
}

func (run *runData) result(pending *workflow.PendingInterrupt) workflow.RunResult {
	state := run.state.Clone()
	result := workflow.RunResult{
		OK: state.Status == workflow.StatusCompleted, Simulated: run.modes.AnySimulatedWithBuilder(false),
		ExecutorMode: run.components.ExecutorMode, TaskID: state.TaskID, Status: state.Status,
		RunID: run.id, RoleModes: run.modes, Interrupt: pending, ResumeCount: run.resumeCount,
		State: state, Trace: run.trace.result(), Error: state.Error, Delivery: state.Delivery,
	}
	if run.modes.ExecutorMode() != "mock" {
		result.ExecutorMode = run.modes.ExecutorMode()
		result.Simulated = result.Simulated || run.modes.AnySimulatedWithBuilder(state.BuildResult != nil && state.BuildResult.Simulated)
	}
	if builder, ok := run.components.Builder.(interface{ IsSimulated() bool }); ok && builder.IsSimulated() {
		result.Simulated = true
	}
	if state.BuildResult != nil && state.BuildResult.Simulated {
		result.Simulated = true
	}
	if result.Simulated {
		realBuilder := run.builderExecutor != ""
		if builder, ok := run.components.Builder.(interface{ IsSimulated() bool }); ok {
			realBuilder = !builder.IsSimulated()
		}
		if state.BuildResult != nil {
			realBuilder = !state.BuildResult.Simulated
		}
		result.Disclaimer = run.modes.SimulationDisclaimerForBuilder(realBuilder)
	}
	return result
}

func plan(ctx context.Context, _ graphSignal) (graphSignal, error) {
	return updateState(ctx, plannerNode, func(state *workflow.State) (string, error) {
		state.VerifyResult = nil
		input := workflow.PlannerInput{
			TaskID: state.TaskID, Requirement: state.Requirement,
			PlanVersion: state.PlanVersion + 1, Feedback: state.LastFeedback,
		}
		if state.Plan != nil {
			previous := state.Plan.Clone()
			input.PreviousPlan = &previous
		}
		run := currentRun(ctx)
		var output workflow.PlannerOutput
		if run.modes.Planner == workflow.RoleModeExternal {
			payload, saved, err := externalResponse(ctx, state, workflow.PendingInterrupt{
				Node: plannerNode, Kind: workflow.InterruptPlanRequired, PlanVersion: input.PlanVersion,
				Reason: "external_planner", Summary: "A plan is required from the external planner.",
				AllowedActions: []string{"plan", "abort"}, PlannerInput: &input,
			})
			if err != nil {
				return "", err
			}
			output = *payload.PlanOutput
			output.Plan.Version = saved.PlanVersion
			output.Simulated = false
		} else {
			var err error
			output, err = run.components.Planner.Plan(ctx, input)
			if err != nil {
				return "", err
			}
			output.Plan.Version = input.PlanVersion
		}
		if err := output.Plan.ValidateVerificationCommands(); err != nil {
			return "", err
		}
		accepted := output.Plan.Clone()
		state.Plan, state.PlanVersion = &accepted, accepted.Version
		state.PlanHistory = append(state.PlanHistory, accepted.Clone())
		state.BuildResult, state.VerifyResult, state.ReviewResult = nil, nil, nil
		return output.Summary, nil
	})
}

func build(ctx context.Context, _ graphSignal) (graphSignal, error) {
	return updateState(ctx, builderNode, func(state *workflow.State) (string, error) {
		run := currentRun(ctx)
		if run.pending.Kind == workflow.InterruptBuilderPausedLimit {
			wasInterrupted, hasState, _ := compose.GetInterruptState[nodeInterruptState](ctx)
			if !wasInterrupted || !hasState {
				return "", errors.New("Builder pause is missing its Eino interrupt state")
			}
			if _, _, err := externalResponse(ctx, state, run.pending); err != nil {
				return "", err
			}
			state.ForceNewBuilderSession = true
			run.pending = workflow.PendingInterrupt{}
		}
		state.VerifyResult = nil
		input := workflow.BuilderInput{
			TaskID: state.TaskID, Requirement: state.Requirement, Plan: state.Plan.Clone(),
			ExecutionMode: state.ExecutionMode, Feedback: state.LastFeedback,
			ForceNewSession: state.ForceNewBuilderSession,
		}
		if state.BuilderSession != nil && !input.ForceNewSession {
			input.Session = *state.BuilderSession
		}
		manager := run.components.CodeManager
		var output workflow.BuilderOutput
		for {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if run.stepLimitReached(state) {
				return "", compose.ErrExceedMaxSteps
			}
			if manager != nil {
				if err := manager.BeforeBuild(ctx); err != nil {
					state.BuildResult, state.VerifyResult, state.ReviewResult = nil, nil, nil
					return "", err
				}
			}
			state.ForceNewBuilderSession = false
			var err error
			output, err = run.components.Builder.Build(ctx, input)
			if err == nil {
				state.Error = nil
				break
			}
			retry, err := run.handleFailedBuild(ctx, state, &input, err)
			if !retry {
				return "", err
			}
		}
		if manager != nil {
			var stepID string
			if output.Observed != nil {
				stepID = output.Observed.StepID
			}
			checkpoint, err := manager.AfterBuild(ctx, state.PlanVersion, state.ExecutionMode, stepID)
			if err != nil {
				state.BuildResult, state.VerifyResult, state.ReviewResult = nil, nil, nil
				return "", err
			}
			state.CodeCheckpoint = checkpoint.Clone()
		}
		state.BuildResult = &output
		if output.Observed != nil && output.Observed.Session != nil {
			session := *output.Observed.Session
			state.BuilderSession = &session
		} else if run.modes.Builder == workflow.RoleModeExecutor {
			state.BuilderSession = nil
		}
		state.VerifyResult, state.ReviewResult = nil, nil
		return output.Summary, nil
	})
}

type builderControlError struct {
	code    string
	message string
}

func (e *builderControlError) Error() string     { return e.message }
func (e *builderControlError) ErrorCode() string { return e.code }

func (run *runData) stepLimitReached(state *workflow.State) bool {
	return run.trace.result().CompletedSteps >= run.limits.MaxSteps-state.FailedBuilderSteps
}

func (run *runData) handleFailedBuild(ctx context.Context, state *workflow.State, input *workflow.BuilderInput, buildErr error) (bool, error) {
	_, code := executionFailure(buildErr, "node_error")
	category := workflow.ClassifyBuilderFault(code, false)
	var classified interface{ FaultCategory() workflow.FaultCategory }
	if errors.As(buildErr, &classified) {
		category = classified.FaultCategory()
	}
	var diagnostic workflow.DiagnosticError
	var evidence *workflow.FailureDiagnostics
	if errors.As(buildErr, &diagnostic) {
		evidence = diagnostic.FailureDiagnostics()
	}
	if run.modes.Builder == workflow.RoleModeExecutor {
		state.BuildResult, state.VerifyResult, state.ReviewResult = nil, nil, nil
	}
	state.Error = &workflow.ErrorInfo{Code: code, Node: builderNode, Message: buildErr.Error(), Diagnostics: evidence}
	if evidence != nil && evidence.StepID != "" {
		state.FailedBuilderSteps++
	}
	quota, maxRetries, exhausted := builderRetryQuota(state, category)
	handler := run.components.FailedBuildHandler
	if handler == nil {
		handler, _ = run.components.CodeManager.(workflow.FailedBuildHandler)
	}
	hasAttempt := evidence != nil && evidence.StepID != ""
	canRetry := quota != nil && hasAttempt && handler != nil && run.components.CodeManager != nil && ctx.Err() == nil
	willRetry := canRetry && *quota < maxRetries && !run.stepLimitReached(state)
	willPause := category == workflow.FaultPausedLimit && run.checkpointEnabled && ctx.Err() == nil
	var record *workflow.FailedAttemptRecord
	if handler != nil && hasAttempt && code != "git_state_violation" {
		var err error
		record, err = handler.HandleFailedBuild(ctx, workflow.FailedBuildRequest{
			Record: workflow.FailedAttemptRecord{
				StepID: evidence.StepID, PlanVersion: state.PlanVersion, ExecutionMode: state.ExecutionMode,
				FailureCategory: category, FailureCode: code, Message: buildErr.Error(),
			},
			Rollback: willRetry || (willPause && run.components.CodeManager != nil),
		})
		evidence.FailedAttempt = record
		if err != nil {
			return false, err
		}
	} else if checker, ok := run.components.CodeManager.(interface{ CheckFailedBuild(context.Context) error }); ok && code != "git_state_violation" {
		if err := checker.CheckFailedBuild(ctx); err != nil {
			return false, err
		}
	}
	if record != nil && record.WorktreeRolledBack {
		run.trace.record(workflow.TraceEvent{
			Type: workflow.TraceWorktreeRolledBack, Node: builderNode, Summary: "Failed Builder changes rolled back.",
			Details: map[string]any{"step_id": record.StepID, "base_commit": record.BaseCommit},
		})
	}
	if err := ctx.Err(); err != nil && (willRetry || willPause || category == workflow.FaultEnvTransient) {
		return false, err
	}
	if willPause {
		if run.components.CodeManager != nil && (record == nil || !record.WorktreeRolledBack) {
			return false, &builderControlError{"failed_attempt_capture_failed", "Builder pause requires verified worktree rollback"}
		}
		if evidence != nil && evidence.Session != nil {
			session := *evidence.Session
			state.BuilderSession = &session
		}
		state.Error = nil
		pending := workflow.PendingInterrupt{
			Kind: workflow.InterruptBuilderPausedLimit, Node: builderNode, PlanVersion: state.PlanVersion,
			Reason: code, Summary: buildErr.Error(), AllowedActions: []string{"resume_build", "abort"},
			PausedLimit: &workflow.PausedLimitInfo{Diagnostics: evidence, WorktreeRolledBack: record != nil && record.WorktreeRolledBack},
		}
		return false, compose.StatefulInterrupt(ctx, pending, nodeInterruptState{Node: builderNode, PlanVersion: state.PlanVersion})
	}
	if !willRetry {
		if canRetry && maxRetries > 0 {
			if *quota >= maxRetries {
				return false, &builderControlError{string(exhausted), buildErr.Error()}
			}
			if run.stepLimitReached(state) {
				return false, compose.ErrExceedMaxSteps
			}
		}
		return false, buildErr
	}
	(*quota)++
	run.trace.record(workflow.TraceEvent{
		Type: workflow.TraceRetryScheduled, Node: builderNode, Summary: "Builder retry scheduled with a new session.",
		Details: map[string]any{"step_id": evidence.StepID, "fault_category": category, "retry_count": *quota, "max_retries": maxRetries},
	})
	input.ForceNewSession = true
	input.Session = workflow.SessionRef{}
	input.RetryHint = ""
	if category == workflow.FaultProtocol {
		input.RetryHint = "Follow the required CLI result format and provide the complete structured result."
	}
	if category == workflow.FaultEnvTransient && run.limits.RetryBackoffMs > 0 {
		timer := time.NewTimer(time.Duration(run.limits.RetryBackoffMs) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
		}
	}
	return true, nil
}

func verify(ctx context.Context, _ graphSignal) (graphSignal, error) {
	return updateState(ctx, verifierNode, func(state *workflow.State) (string, error) {
		output, err := currentRun(ctx).components.Verifier.Verify(ctx, workflow.VerifierInput{
			TaskID: state.TaskID, Requirement: state.Requirement, Plan: state.Plan.Clone(), BuildResult: state.BuildResult.Clone(),
			CodeCheckpoint: state.CodeCheckpoint.Clone(),
		})
		if err != nil {
			state.VerifyResult = nil
			return "", err
		}
		state.VerifyResult = &output
		return output.Summary, nil
	})
}

func review(ctx context.Context, _ graphSignal) (graphSignal, error) {
	return updateState(ctx, reviewerNode, func(state *workflow.State) (string, error) {
		input := workflow.ReviewerInput{
			TaskID: state.TaskID, Requirement: state.Requirement, Plan: state.Plan.Clone(),
			BuildResult: state.BuildResult.Clone(), VerifyResult: state.VerifyResult.Clone(),
			CodeCheckpoint: state.CodeCheckpoint.Clone(),
		}
		run := currentRun(ctx)
		var output workflow.ReviewerOutput
		if run.modes.Reviewer == workflow.RoleModeExternal {
			payload, saved, err := externalResponse(ctx, state, workflow.PendingInterrupt{
				Node: reviewerNode, Kind: workflow.InterruptReviewRequired, PlanVersion: input.Plan.Version,
				Reason: "external_reviewer", Summary: "A decision is required from the external reviewer.",
				AllowedActions: []string{"approve", "revise", "replan", "abort"}, ReviewerInput: &input,
			})
			if err != nil {
				return "", err
			}
			output = *payload.ReviewOutput
			output.PlanVersion = saved.PlanVersion
			output.Simulated = false
			if payload.RollbackTo != "" && canReplan(state) {
				checkpoint, err := run.components.CodeManager.Rollback(ctx, payload.RollbackTo, state.PlanVersion)
				if err != nil {
					return "", err
				}
				state.CodeCheckpoint = checkpoint.Clone()
			}
		} else {
			var err error
			output, err = run.components.Reviewer.Review(ctx, input)
			if err != nil {
				return "", err
			}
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
			run := currentRun(ctx)
			if manager := run.components.CodeManager; manager != nil {
				delivery, err := manager.FinalizeDelivery(ctx, state.Clone())
				if err != nil {
					return "", err
				}
				state.Delivery = delivery
			} else if run.modes.Verifier == workflow.RoleModeCommand && state.VerifyResult.Report != nil {
				report := state.VerifyResult.Report
				state.Delivery = &workflow.DeliverySummary{
					VerificationMode: workflow.RoleModeCommand, CodeVerified: report.Passed,
					VerificationReportID: report.VerifyID, VerificationReportSHA256: state.VerifyResult.ReportSHA256,
					VerificationNote: "Command verification passed in direct mode. Direct mode has no Git commit binding or final delivery gate.",
					Limitations:      report.SecurityBoundary.Notes,
				}
			}
			state.Status = workflow.StatusCompleted
		}
		result = state.Clone()
		return "Final workflow state recorded.", nil
	})
	return result, err
}

func updateState(ctx context.Context, node string, update func(*workflow.State) (string, error)) (graphSignal, error) {
	run := currentRun(ctx)
	var event workflow.TraceEvent
	err := compose.ProcessState(ctx, func(_ context.Context, state *workflow.State) error {
		defer run.syncState(state)
		if node != builderNode && state.FailedBuilderSteps > 0 && run.stepLimitReached(state) {
			return compose.ErrExceedMaxSteps
		}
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
	run.trace.record(event)
	return graphSignal{From: node}, nil
}
