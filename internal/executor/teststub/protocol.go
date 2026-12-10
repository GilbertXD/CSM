package teststub

import (
	"encoding/json"
	"errors"
	"math"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

// Fixture stdout is JSONL. Usage records are per-step snapshots. A usage
// snapshot on the terminal turn event supersedes earlier snapshots.
type eventStream struct {
	session         string
	sessionMismatch bool
	completed       bool
	failure         string
	usage           executor.Usage
}

type usageRecord struct {
	InputTokens           int64  `json:"input_tokens"`
	CachedInputTokens     int64  `json:"cached_input_tokens"`
	OutputTokens          int64  `json:"output_tokens"`
	ReasoningOutputTokens int64  `json:"reasoning_output_tokens"`
	TotalTokens           *int64 `json:"total_tokens"`
}

func (u usageRecord) observed() (executor.Usage, bool) {
	if u.InputTokens < 0 || u.CachedInputTokens < 0 || u.CachedInputTokens > u.InputTokens ||
		u.OutputTokens < 0 || u.ReasoningOutputTokens < 0 || u.ReasoningOutputTokens > u.OutputTokens ||
		u.InputTokens > math.MaxInt64-u.OutputTokens {
		return executor.Usage{}, false
	}
	total := u.InputTokens + u.OutputTokens
	if u.TotalTokens != nil && *u.TotalTokens != total {
		return executor.Usage{}, false
	}
	return executor.Usage{
		InputTokens: u.InputTokens, CachedInputTokens: u.CachedInputTokens, OutputTokens: u.OutputTokens,
		ReasoningOutputTokens: u.ReasoningOutputTokens, TotalTokens: total, Known: true,
	}, true
}

func (s *eventStream) classify(line string) (executor.Event, bool) {
	var entry struct {
		Type      string       `json:"type"`
		Message   string       `json:"message"`
		SessionID string       `json:"session_id"`
		Usage     *usageRecord `json:"usage"`
	}
	if json.Unmarshal([]byte(line), &entry) != nil || entry.Type == "" {
		return executor.Event{Kind: executor.EventLog, Message: line}, false
	}
	event := executor.Event{Kind: executor.EventLog, RawType: entry.Type, Message: entry.Message}
	if !s.completed && s.failure == "" && entry.Usage != nil {
		switch entry.Type {
		case "usage", "turn.completed", "turn.failed":
			if usage, ok := entry.Usage.observed(); ok {
				s.usage = usage
			}
		}
	}
	switch entry.Type {
	case "session.started":
		if s.session != "" && s.session != entry.SessionID {
			s.sessionMismatch = true
		}
		s.session = entry.SessionID
	case "progress":
		event.Kind = executor.EventProgress
		return event, true
	case "output.delta":
		event.Kind = executor.EventOutputDelta
		return event, true
	case "tool.activity":
		event.Kind = executor.EventToolActivity
		return event, true
	case "turn.completed":
		s.completed = true
		event.Kind = executor.EventProgress
		return event, true
	case "turn.failed":
		s.failure = entry.Message
		if strings.TrimSpace(s.failure) == "" {
			s.failure = "fixture reported a failed turn"
		}
		event.Kind = executor.EventDiagnostic
		event.Message = s.failure
	}
	return event, false
}

const outputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "summary", "files_changed", "commands_run", "risks_or_notes"],
  "properties": {
    "status": {"type":"string","enum":["completed","failed","blocked"]},
    "summary": {"type":"string"},
    "files_changed": {"type":"array","items":{"type":"string"}},
    "commands_run": {"type":"array","items":{"type":"string"}},
    "risks_or_notes": {"type":"array","items":{"type":"string"}},
    "error_type": {"type":"string"},
    "error_detail": {"type":"string"}
  }
}
`

func readResult(path string) (executor.OutcomeStatus, executor.ReportedOutcome, error) {
	var report executor.ReportedOutcome
	data, err := readPrivateInput(path, 4<<20, true)
	if err != nil {
		return "", report, errors.New("fixture output.json must be a bounded, private regular file")
	}
	var result struct {
		Status       executor.OutcomeStatus `json:"status"`
		Summary      string                 `json:"summary"`
		FilesChanged []*string              `json:"files_changed"`
		CommandsRun  []*string              `json:"commands_run"`
		RisksOrNotes []*string              `json:"risks_or_notes"`
		ErrorType    string                 `json:"error_type"`
		ErrorDetail  string                 `json:"error_detail"`
	}
	if err := registry.DecodeConfig(data, &result); err != nil {
		return "", report, errors.New("fixture output.json must contain a single result object")
	}
	switch result.Status {
	case executor.OutcomeCompleted, executor.OutcomeFailed, executor.OutcomeBlocked:
	default:
		return "", report, errors.New("fixture output.json has a missing or invalid status")
	}
	if strings.TrimSpace(result.Summary) == "" {
		return "", report, errors.New("fixture output.json requires a summary")
	}
	report.Summary, report.ErrorType, report.ErrorDetail = result.Summary, result.ErrorType, result.ErrorDetail
	for _, field := range []struct {
		source []*string
		dest   *[]string
	}{
		{result.FilesChanged, &report.FilesChanged},
		{result.CommandsRun, &report.CommandsRun},
		{result.RisksOrNotes, &report.RisksOrNotes},
	} {
		if field.source == nil {
			return "", report, errors.New("fixture output.json requires arrays for files_changed, commands_run, and risks_or_notes")
		}
		for _, entry := range field.source {
			if entry == nil {
				return "", report, errors.New("fixture output.json result arrays must contain only strings")
			}
			*field.dest = append(*field.dest, *entry)
		}
	}
	return result.Status, report, nil
}

func protocolError(message string) *executor.ExecutionError {
	return &executor.ExecutionError{Outcome: executor.OutcomeInvalidResult, Kind: executor.FailureProtocolError, Message: message}
}
