package orchestration

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

const GraphVersion = "csm-m01.4-v1"

var errExternalAbort = errors.New("external agent aborted the run")

type nodeInterruptState struct {
	Node        string
	PlanVersion int
}

func init() {
	// CodeCheckpoint and DeliverySummary are concrete fields of State or
	// PendingInterrupt. The serializer infers them from the registered types.
	schema.RegisterName[workflow.State]("csm_workflow_state")
	schema.RegisterName[graphSignal]("csm_graph_signal")
	schema.RegisterName[workflow.PendingInterrupt]("csm_pending_interrupt")
	schema.RegisterName[nodeInterruptState]("csm_node_interrupt_state")
	schema.RegisterName[workflow.ResumePayload]("csm_resume_payload")
}

// BlobStore persists raw checkpoint bytes under a run ID.
type BlobStore interface {
	Get(context.Context, string) ([]byte, bool, error)
	Set(context.Context, string, []byte) error
}

type checkpointStore struct{ BlobStore }

// Only resume reads checkpoints. A miss must fail closed because Eino would
// otherwise initialize a new graph and rerun the earlier nodes.
func (store checkpointStore) Get(ctx context.Context, id string) ([]byte, bool, error) {
	data, found, err := store.BlobStore.Get(ctx, id)
	if err == nil && (!found || len(data) == 0) {
		return nil, false, fmt.Errorf("checkpoint for run %q is missing or empty", id)
	}
	return data, found, err
}

// ResumeRequest carries the last committed snapshot and the external reply.
// ResumeCount is the number of segments previously resumed. State is used as
// a fallback until Eino restores the authoritative LocalState.
type ResumeRequest struct {
	RunID             string
	RoleModes         workflow.RoleModes
	ExecutorSelection workflow.ExecutorSelection
	Limits            workflow.RunLimits
	Pending           workflow.PendingInterrupt
	Payload           workflow.ResumePayload
	State             workflow.State
	Trace             workflow.ExecutionTrace
	ResumeCount       int
}

func (engine *Engine) Resume(ctx context.Context, req ResumeRequest, components workflow.Components, diagnostic func(workflow.TraceEvent)) workflow.RunResult {
	modes := req.RoleModes.WithDefaults()
	run := &runData{
		id: req.RunID, modes: modes, components: components, builderExecutor: req.ExecutorSelection.Builder,
		state: req.State.Clone(), resumeCount: req.ResumeCount, interruptID: req.Pending.InterruptID,
		limits: req.Limits, pending: req.Pending, checkpointEnabled: true,
	}
	if err := engine.validateResume(req, components); err != nil {
		run.trace = newTraceCollector(diagnostic)
		return run.fail(workflow.StatusFailed, "invalid_resume", err.Error(), "")
	}

	run.resumeCount++
	run.trace = newResumeTraceCollector(req.Trace, run.resumeCount, diagnostic)
	run.state.Status, run.state.Error = workflow.StatusRunning, nil
	run.trace.record(workflow.TraceEvent{
		Type: workflow.TraceResumed, Node: req.Pending.Node, InterruptID: req.Pending.InterruptID,
		Status: workflow.StatusRunning, PlanVersion: req.Pending.PlanVersion, Summary: "External response received.",
	})
	remaining := req.Limits.MaxSteps - req.Trace.CompletedSteps
	if remaining <= 0 {
		if !req.Payload.Abort {
			return run.failInvocation(compose.ErrExceedMaxSteps)
		}
		remaining = 1
	}
	if err := ctx.Err(); err != nil {
		return run.failInvocation(err)
	}

	ctx = compose.ResumeWithData(ctx, req.Payload.InterruptID, req.Payload)
	return engine.invoke(ctx, run, remaining, compose.WithCheckPointID(req.RunID),
		compose.WithStateModifier(func(_ context.Context, _ compose.NodePath, restored any) error {
			state, ok := restored.(*workflow.State)
			if !ok || state == nil {
				return fmt.Errorf("unexpected checkpoint state type %T", restored)
			}
			state.ForceNewBuilderSession = state.ForceNewBuilderSession || req.State.ForceNewBuilderSession
			run.syncState(state)
			return nil
		}))
}

func (engine *Engine) validateResume(req ResumeRequest, components workflow.Components) error {
	if !engine.checkpointEnabled {
		return errors.New("resume requires a checkpoint store")
	}
	if err := workflow.ValidateRunID(req.RunID); err != nil {
		return err
	}
	if err := req.RoleModes.Validate(); err != nil {
		return err
	}
	if err := req.Limits.Validate(); err != nil {
		return err
	}
	if req.ResumeCount < 0 || req.ResumeCount == math.MaxInt || req.Trace.CompletedSteps < 0 || !req.Trace.FinishedAt.IsZero() {
		return errors.New("invalid prior resume count or execution trace")
	}
	modes := req.RoleModes.WithDefaults()
	switch req.Pending.Kind {
	case workflow.InterruptBuilderPausedLimit:
		if req.Pending.Node != builderNode || req.Pending.PausedLimit == nil {
			return errors.New("pending usage-limit interrupt must target the Builder")
		}
	case workflow.InterruptPlanRequired:
		if req.Pending.Node != plannerNode || modes.Planner != workflow.RoleModeExternal {
			return errors.New("pending interrupt must target an external planner")
		}
	case workflow.InterruptReviewRequired:
		if req.Pending.Node != reviewerNode || modes.Reviewer != workflow.RoleModeExternal {
			return errors.New("pending interrupt must target an external reviewer")
		}
	}
	if err := workflow.ValidateResumePayload(req.Pending, req.Payload); err != nil {
		return err
	}
	if req.Payload.RollbackTo != "" && components.CodeManager == nil {
		return errors.New("code rollback requires a managed worktree")
	}
	return validateComponents(modes, components)
}

func (run *runData) pause(info *compose.InterruptInfo) workflow.RunResult {
	state, ok := info.State.(*workflow.State)
	if !ok || state == nil {
		return run.fail(workflow.StatusFailed, "graph_error", "interrupted graph did not return a workflow state", "")
	}
	run.syncState(state)
	for _, interrupt := range info.InterruptContexts {
		if interrupt == nil || !interrupt.IsRootCause {
			continue
		}
		pending, ok := interrupt.Info.(workflow.PendingInterrupt)
		if !ok || interrupt.ID == "" {
			break
		}
		pending.InterruptID = interrupt.ID
		run.state.Status, run.state.Error = workflow.StatusInterrupted, nil
		if pending.Kind == workflow.InterruptBuilderPausedLimit {
			run.state.Status = workflow.StatusPausedLimit
		}
		run.trace.record(workflow.TraceEvent{
			Type: workflow.TraceInterrupted, Node: pending.Node, InterruptID: pending.InterruptID,
			Status: run.state.Status, PlanVersion: pending.PlanVersion, Summary: pending.Summary,
		})
		return run.result(&pending)
	}
	return run.fail(workflow.StatusFailed, "graph_error", "interrupted graph did not return a pending interrupt", "")
}

func externalResponse(ctx context.Context, state *workflow.State, pending workflow.PendingInterrupt) (workflow.ResumePayload, nodeInterruptState, error) {
	wasInterrupted, hasState, saved := compose.GetInterruptState[nodeInterruptState](ctx)
	if !wasInterrupted {
		saved = nodeInterruptState{Node: pending.Node, PlanVersion: pending.PlanVersion}
		return workflow.ResumePayload{}, saved, compose.StatefulInterrupt(ctx, pending, saved)
	}
	if !hasState || saved.Node != pending.Node || saved.PlanVersion != pending.PlanVersion {
		return workflow.ResumePayload{}, saved, errors.New("checkpoint interrupt state does not match the external role")
	}
	isResumeFlow, hasData, payload := compose.GetResumeContext[workflow.ResumePayload](ctx)
	if !isResumeFlow || !hasData {
		return workflow.ResumePayload{}, saved, compose.StatefulInterrupt(ctx, pending, saved)
	}

	pending.InterruptID = currentRun(ctx).interruptID
	if err := workflow.ValidateResumePayload(pending, payload); err != nil {
		return workflow.ResumePayload{}, saved, err
	}
	if payload.Abort {
		reason := strings.TrimSpace(payload.AbortReason)
		if reason == "" {
			reason = "Run aborted by the external agent."
		}
		state.Status = workflow.StatusAborted
		state.Error = &workflow.ErrorInfo{Code: "aborted", Message: reason, Node: pending.Node}
		return workflow.ResumePayload{}, saved, errExternalAbort
	}
	return payload, saved, nil
}
