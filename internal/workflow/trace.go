package workflow

import "time"

type TraceEventType string

const (
	TraceNodeStarted        TraceEventType = "node_started"
	TraceNodeFinished       TraceEventType = "node_finished"
	TraceNodeError          TraceEventType = "node_error"
	TraceRouteSelected      TraceEventType = "route_selected"
	TraceStateUpdated       TraceEventType = "state_updated"
	TraceInterrupted        TraceEventType = "interrupted"
	TraceRetryScheduled     TraceEventType = "retry_scheduled"
	TraceWorktreeRolledBack TraceEventType = "worktree_rolled_back"
	TraceCrashRecovered     TraceEventType = "crash_recovered"
	TraceResumed            TraceEventType = "resumed"
	TraceRunFinished        TraceEventType = "run_finished"
)

type TraceEvent struct {
	Sequence    int            `json:"sequence"`
	Timestamp   time.Time      `json:"timestamp"`
	Type        TraceEventType `json:"type"`
	Node        string         `json:"node,omitempty"`
	FromNode    string         `json:"from_node,omitempty"`
	ToNode      string         `json:"to_node,omitempty"`
	InterruptID string         `json:"interrupt_id,omitempty"`
	Segment     int            `json:"segment,omitempty"`
	PlanVersion int            `json:"plan_version"`
	Status      Status         `json:"status"`
	DurationMs  int64          `json:"duration_ms"`
	Summary     string         `json:"summary,omitempty"`
	Details     map[string]any `json:"details,omitempty"`
	Error       *ErrorInfo     `json:"error,omitempty"`
}

type ExecutionTrace struct {
	NodeSequence   []string     `json:"node_sequence"`
	Events         []TraceEvent `json:"events"`
	StepsExecuted  int          `json:"steps_executed"`
	CompletedSteps int          `json:"completed_steps"`
	StartedAt      time.Time    `json:"started_at"`
	FinishedAt     time.Time    `json:"finished_at"`
	DurationMs     int64        `json:"duration_ms"`
}
