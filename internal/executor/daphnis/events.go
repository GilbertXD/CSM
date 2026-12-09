package daphnis

import (
	"encoding/json"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
)

type cliUsagePayload struct {
	PromptTokens          int64 `json:"prompt_tokens"`
	CompletionTokens      int64 `json:"completion_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
	Requests              int64 `json:"requests"`
	ReportedRequests      int64 `json:"reported_requests"`
	CachedPromptTokens    int64 `json:"cached_prompt_tokens"`
	CacheReportedRequests int64 `json:"cache_reported_requests"`
}

type cliRecoveryPayload struct {
	Kind         string `json:"kind"`
	MessageIndex int    `json:"message_index"`
	Key          string `json:"key"`
}

type cliResultData struct {
	ProtocolVersion string              `json:"protocol_version"`
	DaphnisVersion  string              `json:"daphnis_version"`
	Status          string              `json:"status"`
	ExitCode        int                 `json:"exit_code"`
	OutputText      string              `json:"output_text"`
	Error           string              `json:"error"`
	Notice          string              `json:"notice"`
	Usage           *cliUsagePayload    `json:"usage"`
	Recovery        *cliRecoveryPayload `json:"recovery"`
}

type eventStream struct {
	session         string
	turnID          string
	sessionMismatch bool
	reasoningTokens int64
	result          *cliResultData
	protocolError   string
	usage           executor.Usage
}

func (s *eventStream) classify(line string) (executor.Event, bool) {
	var envelope struct {
		Type      string          `json:"type"`
		SessionID string          `json:"session_id"`
		TurnID    string          `json:"turn_id"`
		Data      json.RawMessage `json:"data"`
	}
	if json.Unmarshal([]byte(line), &envelope) != nil || envelope.Type == "" {
		return executor.Event{Kind: executor.EventLog, Message: line}, false
	}

	if envelope.SessionID != "" {
		if s.session != "" && envelope.SessionID != s.session {
			s.sessionMismatch = true
		}
		s.session = envelope.SessionID
	}
	if envelope.TurnID != "" {
		s.turnID = envelope.TurnID
	}

	event := executor.Event{Kind: executor.EventLog, RawType: envelope.Type}
	switch envelope.Type {
	case "cli.started":
		var started struct {
			Provider string `json:"provider"`
			ModelID  string `json:"model_id"`
		}
		if json.Unmarshal(envelope.Data, &started) == nil && started.ModelID != "" {
			event.Message = started.Provider + "/" + started.ModelID
		}
		event.Kind = executor.EventStarted
		return event, false
	case "turn.started":
		event.Kind = executor.EventProgress
		return event, false
	case "model.started":
		event.Kind = executor.EventProgress
		return event, true
	case "model.delta":
		var deltaPayload struct {
			Chunk struct {
				Choices []struct {
					Delta struct {
						Content          string `json:"content"`
						ReasoningContent string `json:"reasoning_content"`
						ToolCalls        []struct {
							Function struct {
								Name string `json:"name"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"delta"`
				} `json:"choices"`
			} `json:"chunk"`
		}
		if json.Unmarshal(envelope.Data, &deltaPayload) == nil && len(deltaPayload.Chunk.Choices) > 0 {
			delta := deltaPayload.Chunk.Choices[0].Delta
			switch {
			case delta.Content != "":
				event.Kind = executor.EventOutputDelta
				event.Message = delta.Content
			case delta.ReasoningContent != "":
				event.Kind = executor.EventProgress
				event.Message = delta.ReasoningContent
			case len(delta.ToolCalls) > 0 && delta.ToolCalls[0].Function.Name != "":
				event.Kind = executor.EventToolActivity
				event.Message = delta.ToolCalls[0].Function.Name
			default:
				event.Kind = executor.EventProgress
			}
		} else {
			event.Kind = executor.EventOutputDelta
		}
		return event, true
	case "model.usage":
		var usageEvent struct {
			Usage struct {
				CompletionTokensDetails struct {
					ReasoningTokens int64 `json:"reasoning_tokens"`
				} `json:"completion_tokens_details"`
			} `json:"usage"`
		}
		if json.Unmarshal(envelope.Data, &usageEvent) == nil {
			s.reasoningTokens += usageEvent.Usage.CompletionTokensDetails.ReasoningTokens
		}
		event.Kind = executor.EventProgress
		return event, true
	case "model.finished":
		event.Kind = executor.EventProgress
		return event, true
	case "tool.started", "tool.executing", "tool.finished":
		var toolEvent struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(envelope.Data, &toolEvent) == nil {
			event.Message = toolEvent.Name
		}
		event.Kind = executor.EventToolActivity
		return event, true
	case "context.budget", "compaction.started", "compaction.finished", "compaction.committed",
		"web.activity", "mcp.tools_changed", "attachments.committed", "prompt.committed", "compaction.candidate":
		event.Kind = executor.EventProgress
		return event, true
	case "model.response_error", "mcp.error", "tool.blocked", "context.overflow", "compaction.discarded":
		var diag struct {
			Error  string `json:"error"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal(envelope.Data, &diag) == nil {
			if diag.Error != "" {
				event.Message = diag.Error
			} else {
				event.Message = diag.Reason
			}
		}
		event.Kind = executor.EventDiagnostic
		return event, false
	case "turn.finished":
		var finished struct {
			Status string `json:"status"`
			Error  string `json:"error"`
			Notice string `json:"notice"`
		}
		if json.Unmarshal(envelope.Data, &finished) == nil {
			event.Message = firstNonEmpty(finished.Status, finished.Error, finished.Notice)
		}
		event.Kind = executor.EventProgress
		return event, true
	case "cli.result":
		var res cliResultData
		if err := json.Unmarshal(envelope.Data, &res); err != nil {
			s.protocolError = "Daphnis emitted malformed cli.result payload"
			event.Kind = executor.EventDiagnostic
			return event, false
		}
		s.result = &res
		if res.Usage != nil && res.Usage.ReportedRequests > 0 {
			s.usage = executor.Usage{
				InputTokens:           res.Usage.PromptTokens,
				CachedInputTokens:     res.Usage.CachedPromptTokens,
				OutputTokens:          res.Usage.CompletionTokens,
				TotalTokens:           res.Usage.TotalTokens,
				ReasoningOutputTokens: s.reasoningTokens,
				Known:                 true,
			}
		}
		event.Kind = executor.EventProgress
		event.Message = res.Status
		return event, true
	default:
		return event, false
	}
}

func (s *eventStream) classifyStderr(line string) executor.Event {
	return executor.Event{Kind: executor.EventLog, RawType: "stderr", Message: line}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
