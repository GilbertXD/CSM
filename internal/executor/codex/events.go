package codex

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
)

var (
	errPostTurn  = errors.New("completed Codex turn reached its exit grace period")
	errTransport = errors.New("consecutive Codex upstream transport failures")
)

type eventStream struct {
	session, failure    string
	sessionMismatch     bool
	completed           bool
	continuing          bool
	turnStarted         bool
	cumulativeInTurn    bool
	turnUsage           usageObservation
	lastUsage           usageObservation
	cumulativeUsage     usageObservation
	cumulativeBaseline  usageObservation
	usage               executor.Usage
	transportMu         sync.Mutex
	transportErrors     int
	structuredTransient string
	transportLimit      int
	cancel              context.CancelCauseFunc
	turnDone            chan struct{}
}

type usagePayload struct {
	InputTokens           int64  `json:"input_tokens"`
	CachedInputTokens     int64  `json:"cached_input_tokens"`
	OutputTokens          int64  `json:"output_tokens"`
	TotalTokens           *int64 `json:"total_tokens"`
	ReasoningOutputTokens *int64 `json:"reasoning_output_tokens"`
	OutputTokensDetails   struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

type usageFields struct {
	Usage           *usagePayload `json:"usage"`
	TotalTokenUsage *usagePayload `json:"total_token_usage"`
	LastTokenUsage  *usagePayload `json:"last_token_usage"`
}

type usageObservation struct {
	tokens       executor.Usage
	hasReasoning bool
}

func (u *usageObservation) update(payload *usagePayload) {
	if payload == nil {
		return
	}
	total := payload.InputTokens + payload.OutputTokens
	if payload.TotalTokens != nil {
		total = *payload.TotalTokens
	}
	reasoning := payload.ReasoningOutputTokens
	if reasoning == nil {
		reasoning = payload.OutputTokensDetails.ReasoningTokens
	}
	u.tokens.Known = true
	u.tokens.InputTokens = max(u.tokens.InputTokens, payload.InputTokens)
	u.tokens.CachedInputTokens = max(u.tokens.CachedInputTokens, payload.CachedInputTokens)
	u.tokens.OutputTokens = max(u.tokens.OutputTokens, payload.OutputTokens)
	u.tokens.TotalTokens = max(u.tokens.TotalTokens, total)
	if reasoning != nil {
		u.hasReasoning = true
		u.tokens.ReasoningOutputTokens = max(u.tokens.ReasoningOutputTokens, *reasoning)
	}
}

func (u usageObservation) since(baseline usageObservation) usageObservation {
	total, base := u.tokens, baseline.tokens
	if !total.Known || !base.Known || total.InputTokens < base.InputTokens ||
		total.CachedInputTokens < base.CachedInputTokens || total.OutputTokens < base.OutputTokens || total.TotalTokens < base.TotalTokens {
		return usageObservation{}
	}
	diff := usageObservation{tokens: executor.Usage{
		InputTokens: total.InputTokens - base.InputTokens, CachedInputTokens: total.CachedInputTokens - base.CachedInputTokens,
		OutputTokens: total.OutputTokens - base.OutputTokens, TotalTokens: total.TotalTokens - base.TotalTokens, Known: true,
	}}
	if u.hasReasoning && baseline.hasReasoning && total.ReasoningOutputTokens >= base.ReasoningOutputTokens {
		diff.tokens.ReasoningOutputTokens = total.ReasoningOutputTokens - base.ReasoningOutputTokens
		diff.hasReasoning = true
	}
	return diff
}

func (s *eventStream) observeUsage(eventType string, fields ...usageFields) {
	for _, usage := range fields {
		if eventType == "turn.completed" || eventType == "turn.failed" {
			s.turnUsage.update(usage.Usage)
		}
		s.lastUsage.update(usage.LastTokenUsage)
		s.cumulativeUsage.update(usage.TotalTokenUsage)
		s.cumulativeInTurn = s.cumulativeInTurn || (s.turnStarted && usage.TotalTokenUsage != nil)
	}
	cumulative := s.cumulativeUsage
	if s.continuing {
		// A continued session can report tokens from earlier invocations.
		// Only use its cumulative counters when a pre-turn baseline exists.
		cumulative = usageObservation{}
		if s.cumulativeInTurn {
			cumulative = s.cumulativeUsage.since(s.cumulativeBaseline)
		}
	}
	// A finalized turn is authoritative. Cumulative snapshots cover multiple
	// upstream requests, and last usage provides a fallback when no total can
	// be attributed to the step.
	for _, usage := range []usageObservation{s.turnUsage, cumulative, s.lastUsage} {
		if usage.tokens.Known {
			s.usage = usage.tokens
			if !usage.hasReasoning {
				for _, other := range []usageObservation{cumulative, s.lastUsage} {
					reasoning := other.tokens.ReasoningOutputTokens
					if other.hasReasoning && reasoning <= s.usage.OutputTokens {
						s.usage.ReasoningOutputTokens = reasoning
						break
					}
				}
			}
			return
		}
	}
	s.usage = executor.Usage{}
}

func (s *eventStream) classify(line string) (executor.Event, bool) {
	var entry struct {
		Type     string `json:"type"`
		ThreadID string `json:"thread_id"`
		Message  string `json:"message"`
		Error    struct {
			Message string `json:"message"`
		} `json:"error"`
		Item struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Command string `json:"command"`
		} `json:"item"`
		usageFields
		Info    usageFields `json:"info"`
		Payload struct {
			usageFields
			Info usageFields `json:"info"`
		} `json:"payload"`
	}
	if json.Unmarshal([]byte(line), &entry) != nil || entry.Type == "" {
		s.transport(line)
		return executor.Event{Kind: executor.EventLog, Message: line}, false
	}

	if entry.Type == "turn.started" && !s.turnStarted {
		s.turnStarted = true
		s.cumulativeBaseline = s.cumulativeUsage
		if s.continuing {
			s.lastUsage = usageObservation{}
		}
	}
	s.observeUsage(entry.Type, entry.usageFields, entry.Info, entry.Payload.usageFields, entry.Payload.Info)
	event := executor.Event{Kind: executor.EventLog, RawType: entry.Type, Message: entry.Message}
	switch entry.Type {
	case "thread.started":
		if s.session != "" && entry.ThreadID != s.session {
			s.sessionMismatch = true
		}
		s.session = entry.ThreadID
	case "turn.started":
		// A turn can start before an upstream request produces progress.
	case "item.started", "item.completed":
		switch entry.Item.Type {
		case "agent_message":
			event.Kind, event.Message = executor.EventOutputDelta, entry.Item.Text
		case "reasoning":
			event.Kind, event.Message = executor.EventProgress, entry.Item.Text
		case "file_change", "command_execution":
			event.Kind, event.Message = executor.EventToolActivity, entry.Item.Command
		case "error":
			event.Kind = executor.EventDiagnostic
			s.transport(entry.Item.Text)
			return event, false
		default:
			return event, false
		}
		event.RawType += "." + entry.Item.Type
		s.transportMu.Lock()
		s.transportErrors = 0
		s.structuredTransient = ""
		s.transportMu.Unlock()
		return event, true
	case "turn.completed":
		s.transportMu.Lock()
		if !s.completed {
			s.completed = true
			close(s.turnDone)
		}
		s.transportMu.Unlock()
		event.Kind = executor.EventProgress
		return event, true
	case "turn.failed", "error":
		if event.Message == "" {
			event.Message = entry.Error.Message
		}
		event.Kind = executor.EventDiagnostic
		if entry.Type == "turn.failed" {
			s.failure = event.Message
			if s.failure == "" {
				s.failure = "Codex reported a failed turn"
			}
		}
		if benignMessage(event.Message) && entry.Type == "error" {
			event.Kind = executor.EventLog
		} else {
			s.observeStructuredTransport(event.Message)
			s.transport(event.Message)
		}
	}
	return event, false
}

func benignMessage(message string) bool {
	message = strings.ToLower(message)
	return strings.Contains(message, "reconnecting") || strings.Contains(message, "falling back from websockets") ||
		strings.Contains(message, "failed to refresh available models")
}

func (s *eventStream) classifyStderr(line string) executor.Event {
	s.transport(line)
	return executor.Event{Kind: executor.EventLog, RawType: "stderr", Message: line}
}

func (s *eventStream) observeStructuredTransport(message string) {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	s.structuredTransient = ""
	if executor.IsTransientUpstreamDiagnostic(message) {
		s.structuredTransient = message
	}
}

func (s *eventStream) transport(message string) {
	if benignMessage(message) {
		return
	}
	message = strings.ToLower(message)
	for _, indicator := range []string{
		"stream disconnected", "connection refused", "connection reset", "connection closed",
		"error sending request", "failed to connect", "transport error", "tls handshake", "dns error",
		"proxy error", "upstream request timeout", "timed out waiting for", "network is unreachable", "broken pipe",
	} {
		if strings.Contains(message, indicator) {
			s.transportMu.Lock()
			defer s.transportMu.Unlock()
			if !s.completed {
				s.transportErrors++
				if s.transportErrors >= s.transportLimit {
					s.cancel(errTransport)
				}
			}
			return
		}
	}
}

func stopAfterTurn(ctx context.Context, completed <-chan struct{}, files runFiles, grace time.Duration, cancel context.CancelCauseFunc) {
	select {
	case <-completed:
	case <-ctx.Done():
		return
	}
	// Codex can write the output immediately after publishing turn.completed.
	// Start the grace period once a complete structured result is visible.
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, _, err := readResult(files.output); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-timer.C:
		cancel(errPostTurn)
	case <-ctx.Done():
	}
}
