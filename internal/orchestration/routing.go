package orchestration

import (
	"context"

	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/cloudwego/eino/compose"
)

func afterVerify(ctx context.Context, signal graphSignal) (string, error) {
	return selectRoute(ctx, signal, func(state *workflow.State) (string, string) {
		if state.VerifyResult.Passed {
			return reviewerNode, "Verification passed."
		}
		if currentRun(ctx).modes.Verifier == workflow.RoleModeCommand &&
			(state.VerifyResult.Report == nil || !state.VerifyResult.Report.Repairable()) {
			const message = "Command verification did not return a repairable result."
			state.Status = workflow.StatusFailed
			state.Error = &workflow.ErrorInfo{Code: "verification_integrity_error", Node: signal.From, Message: message}
			return finalizeNode, message
		}
		state.LastFeedback = state.VerifyResult.Feedback
		if state.Quotas.VerifyReworkCount >= state.Quotas.MaxVerifyReworks {
			return stopForBudget(state, signal.From, workflow.StatusVerifyReworkBudgetExhausted, "Verification rework budget exhausted.")
		}
		state.Quotas.VerifyReworkCount++
		state.Quotas.ReworkCount = state.Quotas.VerifyReworkCount + state.Quotas.ReviewReworkCount
		state.ExecutionMode = workflow.ExecutionModeVerifyRework
		return builderNode, "Verification requested rework."
	})
}

func afterReview(ctx context.Context, signal graphSignal) (string, error) {
	return selectRoute(ctx, signal, func(state *workflow.State) (string, string) {
		switch state.ReviewResult.Decision {
		case workflow.ReviewDecisionRevise:
			state.LastFeedback = state.ReviewResult.Feedback
			if state.Quotas.ReviewReworkCount >= state.Quotas.MaxReviewReworks {
				return stopForBudget(state, signal.From, workflow.StatusReviewReworkBudgetExhausted, "Review rework budget exhausted.")
			}
			state.Quotas.ReviewReworkCount++
			state.Quotas.ReworkCount = state.Quotas.VerifyReworkCount + state.Quotas.ReviewReworkCount
			state.ExecutionMode = workflow.ExecutionModeReviewRework
			return builderNode, "Review requested revisions."
		case workflow.ReviewDecisionReplan:
			state.LastFeedback = state.ReviewResult.Feedback
			if !canReplan(state) {
				return stopForBudget(state, signal.From, workflow.StatusReplanBudgetExhausted, "Replan budget exhausted.")
			}
			state.Quotas.ReplanCount++
			state.ExecutionMode = workflow.ExecutionModeReplan
			return plannerNode, "Review requested a new plan."
		default:
			// The reviewer node accepts only the three workflow decisions.
			return finalizeNode, "Review approved the build."
		}
	})
}

func canReplan(state *workflow.State) bool {
	return state.Quotas.ReplanCount < state.Quotas.MaxReplans
}

func stopForBudget(state *workflow.State, node string, status workflow.Status, message string) (string, string) {
	state.Status = status
	state.Error = &workflow.ErrorInfo{Code: string(status), Message: message, Node: node}
	return finalizeNode, message
}

func selectRoute(ctx context.Context, signal graphSignal, policy func(*workflow.State) (string, string)) (string, error) {
	run := currentRun(ctx)
	var next, reason string
	var event workflow.TraceEvent
	err := compose.ProcessState(ctx, func(_ context.Context, state *workflow.State) error {
		defer run.syncState(state)
		beforeQuotas, beforeStatus := state.Quotas, state.Status
		beforeFeedback := state.LastFeedback
		next, reason = policy(state)
		if state.Quotas != beforeQuotas || state.Status != beforeStatus || state.LastFeedback != beforeFeedback {
			event = stateEvent(state, signal.From, reason)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	trace := run.trace
	if event.Type != "" {
		trace.record(event)
	}
	trace.recordRoute(signal.From, next, reason)
	return next, nil
}

func builderRetryQuota(state *workflow.State, category workflow.FaultCategory) (*int, int, workflow.Status) {
	switch category {
	case workflow.FaultEnvTransient:
		return &state.Quotas.EnvRetryCount, state.Quotas.MaxEnvRetries, workflow.StatusEnvRetryBudgetExhausted
	case workflow.FaultProtocol:
		return &state.Quotas.ProtocolRetryCount, state.Quotas.MaxProtocolRetries, workflow.StatusProtocolRetryBudgetExhausted
	default:
		return nil, 0, ""
	}
}
