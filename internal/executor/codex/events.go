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
	session, failure string
	sessionMismatch  bool
	completed        bool
	usage            executor.Usage
	transportMu      sync.Mutex
	transportErrors  int
	transportLimit   int
	cancel           context.CancelCauseFunc
	turnDone         chan struct{}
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
		Usage struct {
			InputTokens       int64  `json:"input_tokens"`
			CachedInputTokens int64  `json:"cached_input_tokens"`
			OutputTokens      int64  `json:"output_tokens"`
			TotalTokens       *int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal([]byte(line), &entry) != nil || entry.Type == "" {
		s.transport(line)
		return executor.Event{Kind: executor.EventLog, Message: line}, false
	}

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
		s.transportMu.Unlock()
		return event, true
	case "turn.completed":
		s.usage = executor.Usage{
			InputTokens: entry.Usage.InputTokens, CachedInputTokens: entry.Usage.CachedInputTokens, OutputTokens: entry.Usage.OutputTokens,
			TotalTokens: entry.Usage.InputTokens + entry.Usage.OutputTokens,
		}
		if entry.Usage.TotalTokens != nil {
			s.usage.TotalTokens = *entry.Usage.TotalTokens
		}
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
