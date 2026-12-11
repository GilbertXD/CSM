package teststub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/internal/executor"
)

func scrubArtifact(path string, redactor executor.Redactor) error {
	if path == "" {
		return nil
	}
	data, err := readPrivateInput(path, 8<<20, true)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.Join(err, os.Remove(path))
	}
	clean := []byte(redactor.String(string(data)))
	if bytes.Equal(clean, data) {
		return nil
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".redacted-")
	if err != nil {
		return errors.Join(err, os.Remove(path))
	}
	defer os.Remove(file.Name())
	_, err = file.Write(clean)
	if err = errors.Join(err, file.Close()); err == nil {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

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

func readResult(path string, schema json.RawMessage) (executor.AgentOutput, error) {
	const maxOutputBytes = 4 << 20
	data, err := readPrivateInput(path, maxOutputBytes, true)
	if err != nil {
		return executor.AgentOutput{}, errors.New("fixture output.json must be a bounded, private regular file")
	}
	if len(schema) == 0 {
		if !utf8.Valid(data) || strings.TrimSpace(string(data)) == "" {
			return executor.AgentOutput{}, errors.New("fixture output.json must contain non-empty UTF-8 text")
		}
		return executor.AgentOutput{Text: string(data)}, nil
	}
	payload, err := executor.ValidateJSONPayload(data, maxOutputBytes)
	if err != nil {
		return executor.AgentOutput{}, fmt.Errorf("fixture structured output format: %w", err)
	}
	if err := executor.ValidateStructuredOutput(schema, payload); err != nil {
		return executor.AgentOutput{}, fmt.Errorf("fixture structured output schema: %w", err)
	}
	return executor.AgentOutput{Structured: payload}, nil
}

func protocolError(message string) *executor.ExecutionError {
	return &executor.ExecutionError{Outcome: executor.OutcomeInvalidResult, Kind: executor.FailureProtocolError, Message: message}
}
