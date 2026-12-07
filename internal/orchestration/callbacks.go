package orchestration

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/compose"
)

type traceCollector struct {
	mu          sync.Mutex
	trace       workflow.ExecutionTrace
	nodeStarts  map[string]time.Time
	lastError   *workflow.ErrorInfo
	planVersion int
	status      workflow.Status
	segment     int
	diagnostic  func(workflow.TraceEvent)
}

func newTraceCollector(diagnostic func(workflow.TraceEvent)) *traceCollector {
	return &traceCollector{
		trace: workflow.ExecutionTrace{
			StartedAt: time.Now(), NodeSequence: []string{}, Events: []workflow.TraceEvent{},
		},
		nodeStarts: make(map[string]time.Time), status: workflow.StatusPending, diagnostic: diagnostic,
	}
}

func newResumeTraceCollector(prior workflow.ExecutionTrace, segment int, diagnostic func(workflow.TraceEvent)) *traceCollector {
	trace := newTraceCollector(diagnostic)
	if prior.StartedAt.IsZero() {
		prior.StartedAt = trace.trace.StartedAt
	}
	prior.Events = slices.Clone(prior.Events)
	prior.NodeSequence = slices.Clone(prior.NodeSequence)
	trace.trace = prior
	trace.segment = segment
	return trace
}

func callbackLambda[O any](body func(context.Context, graphSignal) (O, error)) *compose.Lambda {
	// Eino's opt-in flag tells the graph that the lambda emits its own callbacks.
	return compose.InvokableLambda(func(ctx context.Context, signal graphSignal) (O, error) {
		ctx = callbacks.OnStart(ctx, signal)
		output, err := body(ctx, signal)
		if err == nil {
			callbacks.OnEnd(ctx, output)
		} else if !isRunControlError(err) {
			callbacks.OnError(ctx, err)
		}
		return output, err
	}, compose.WithLambdaCallbackEnable(true))
}

func isRunControlError(err error) bool {
	if errors.Is(err, errExternalAbort) {
		return true
	}
	if _, ok := compose.IsInterruptRerunError(err); ok {
		return true
	}
	_, ok := compose.ExtractInterruptInfo(err)
	return ok
}

func (trace *traceCollector) handler() callbacks.Handler {
	return callbacks.NewHandlerBuilder().
		OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, input callbacks.CallbackInput) context.Context {
			if isGraphCallback(info) {
				if trace.segment == 0 {
					trace.recordFixedRoute(compose.START)
				}
			} else if isNodeCallback(info) {
				event := workflow.TraceEvent{Type: workflow.TraceNodeStarted, Node: info.Name}
				if signal, ok := input.(graphSignal); ok {
					event.FromNode = signal.From
				}
				trace.record(event)
			}
			return ctx
		}).
		OnEndFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackOutput) context.Context {
			if isNodeCallback(info) {
				trace.record(workflow.TraceEvent{Type: workflow.TraceNodeFinished, Node: info.Name})
				trace.recordFixedRoute(info.Name)
			}
			return ctx
		}).
		OnErrorFn(func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
			if isRunControlError(err) {
				return ctx
			}
			if isNodeCallback(info) {
				trace.recordNodeError(info.Name, err)
			} else if isGraphCallback(info) {
				// Eino recovers component panics after the lambda has unwound.
				if node := trace.unfinishedNode(); node != "" {
					trace.recordNodeError(node, err)
				}
			}
			return ctx
		}).Build()
}

func isGraphCallback(info *callbacks.RunInfo) bool {
	return info != nil && info.Component == compose.ComponentOfGraph && info.Name == graphName
}

func isNodeCallback(info *callbacks.RunInfo) bool {
	return info != nil && info.Component == compose.ComponentOfLambda
}

func (trace *traceCollector) unfinishedNode() string {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	// Each CSM graph step schedules one node.
	for node := range trace.nodeStarts {
		return node
	}
	return ""
}

func (trace *traceCollector) recordNodeError(node string, err error) {
	status, code := executionFailure(err)
	if status == workflow.StatusFailed {
		code = "node_error"
	}
	message := err.Error()
	trace.record(workflow.TraceEvent{
		Type: workflow.TraceNodeError, Node: node, Status: status,
		Summary: message, Error: &workflow.ErrorInfo{Code: code, Message: message, Node: node},
	})
}

func (trace *traceCollector) recordFixedRoute(node string) {
	for _, edge := range fixedEdges {
		if edge.from == node {
			trace.recordRoute(edge.from, edge.to, "")
			return
		}
	}
}

func (trace *traceCollector) recordRoute(from, to, summary string) {
	trace.record(workflow.TraceEvent{Type: workflow.TraceRouteSelected, Node: from, FromNode: from, ToNode: to, Summary: summary})
}

func stateEvent(state *workflow.State, node, summary string) workflow.TraceEvent {
	return workflow.TraceEvent{
		Type: workflow.TraceStateUpdated, Node: node, Summary: summary, PlanVersion: state.PlanVersion,
		Status: state.Status, Error: state.Error,
		Details: map[string]any{
			"execution_mode": state.ExecutionMode, "verify_rework_count": state.Quotas.VerifyReworkCount,
			"review_rework_count": state.Quotas.ReviewReworkCount, "rework_count": state.Quotas.ReworkCount,
			"replan_count": state.Quotas.ReplanCount,
		},
	}
}

func (run *runData) recordStateUpdate(node, summary string) {
	run.trace.record(stateEvent(&run.state, node, summary))
}

func (trace *traceCollector) record(event workflow.TraceEvent) {
	trace.mu.Lock()
	if !trace.trace.FinishedAt.IsZero() {
		trace.mu.Unlock()
		return
	}
	now := time.Now()
	event.Sequence = len(trace.trace.Events) + 1
	event.Timestamp = now
	event.Segment = trace.segment
	switch event.Type {
	case workflow.TraceStateUpdated, workflow.TraceInterrupted, workflow.TraceResumed, workflow.TraceRunFinished:
		trace.planVersion, trace.status = event.PlanVersion, event.Status
	default:
		event.PlanVersion = trace.planVersion
		if event.Status == "" {
			event.Status = trace.status
		}
	}
	switch event.Type {
	case workflow.TraceNodeStarted:
		trace.trace.NodeSequence = append(trace.trace.NodeSequence, event.Node)
		trace.trace.StepsExecuted++
		trace.nodeStarts[event.Node] = now
	case workflow.TraceNodeFinished, workflow.TraceNodeError, workflow.TraceInterrupted:
		if event.Type == workflow.TraceNodeFinished {
			trace.trace.CompletedSteps++
		}
		if start, ok := trace.nodeStarts[event.Node]; ok {
			event.DurationMs = now.Sub(start).Milliseconds()
			delete(trace.nodeStarts, event.Node)
		}
		if event.Error != nil {
			trace.lastError = event.Error
		}
	case workflow.TraceRunFinished:
		event.DurationMs = now.Sub(trace.trace.StartedAt).Milliseconds()
		trace.trace.FinishedAt = now
		trace.trace.DurationMs = event.DurationMs
	}
	trace.trace.Events = append(trace.trace.Events, event)
	trace.mu.Unlock()
	if trace.diagnostic != nil {
		event.Details = maps.Clone(event.Details)
		if event.Error != nil {
			info := *event.Error
			event.Error = &info
		}
		trace.diagnostic(event)
	}
}

func (trace *traceCollector) result() workflow.ExecutionTrace {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	return trace.trace
}

func (trace *traceCollector) nodeError() *workflow.ErrorInfo {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	return trace.lastError
}
