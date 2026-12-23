// Package usage implements CSM's unified attempt-level usage normalization,
// deduplication, four-level aggregation (Attempt, Task, Executor, Run), and
// exact decimal fixed-point cost estimation.
package usage

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	ScopeExecutorOnly    = "executor_only"
	WorkflowCoverageNote = "Covers CSM-invoked executors only; excludes external Planner/Reviewer host model usage unless separately metered."
)

// RawRecord is one execution attempt's raw observed usage input before
// normalization, deduplication, and cumulative delta resolution.
type RawRecord struct {
	Partial                  bool            `json:"partial,omitempty"`
	Observation              string          `json:"observation,omitempty"`
	DispatchID               string          `json:"dispatch_id"`
	TaskID                   string          `json:"task_id,omitempty"`
	Executor                 string          `json:"executor"`
	Mode                     string          `json:"mode,omitempty"`
	ObservedAt               time.Time       `json:"observed_at,omitzero"`
	Known                    bool            `json:"known"`
	InputTokens              *int64          `json:"input_tokens,omitempty"`
	CachedInputTokens        *int64          `json:"cached_input_tokens,omitempty"`
	CacheWriteTokens         *int64          `json:"cache_write_tokens,omitempty"`
	OutputTokens             *int64          `json:"output_tokens,omitempty"`
	ReasoningTokens          *int64          `json:"reasoning_tokens,omitempty"`
	TotalTokens              *int64          `json:"total_tokens,omitempty"`
	ProviderRequests         *int64          `json:"provider_requests,omitempty"`
	ProviderRequestScope     string          `json:"provider_request_scope,omitempty"`
	InputIncludesCached      *bool           `json:"input_includes_cached,omitempty"`
	InputIncludesCacheWrite  *bool           `json:"input_includes_cache_write,omitempty"`
	OutputIncludesReasoning  *bool           `json:"output_includes_reasoning,omitempty"`
	Source                   string          `json:"source,omitempty"` // native_event, structured_receipt, session_log, unknown
	Scope                    string          `json:"scope,omitempty"`  // per_call, session_cumulative, unknown
	SessionID                string          `json:"session_id,omitempty"`
	Provider                 string          `json:"provider,omitempty"`
	Model                    string          `json:"model,omitempty"`
	BillingMode              string          `json:"billing_mode,omitempty"` // api_metered, subscription, local, unknown
	ProviderReportedCost     string          `json:"provider_reported_cost,omitempty"`
	ProviderReportedCurrency string          `json:"provider_reported_currency,omitempty"`
	RawUsage                 json.RawMessage `json:"raw_usage,omitempty"`
	UnknownReason            string          `json:"unknown_reason,omitempty"`
}

// NormalizedAttempt is the authoritative attempt-level usage record after
// deduplication, cumulative delta conversion, and consistency verification.
type NormalizedAttempt struct {
	Partial                  bool            `json:"partial,omitempty"`
	Observation              string          `json:"observation,omitempty"`
	DispatchID               string          `json:"dispatch_id"`
	TaskID                   string          `json:"task_id,omitempty"`
	Executor                 string          `json:"executor"`
	Mode                     string          `json:"mode,omitempty"`
	ObservedAt               time.Time       `json:"observed_at,omitzero"`
	Known                    bool            `json:"known"`
	Inconsistent             bool            `json:"inconsistent,omitempty"`
	InconsistencyReason      string          `json:"inconsistency_reason,omitempty"`
	UnknownReason            string          `json:"unknown_reason,omitempty"`
	InputTokens              *int64          `json:"input_tokens,omitempty"`
	UncachedInputTokens      *int64          `json:"uncached_input_tokens,omitempty"`
	CachedInputTokens        *int64          `json:"cached_input_tokens,omitempty"`
	CacheWriteTokens         *int64          `json:"cache_write_tokens,omitempty"`
	OutputTokens             *int64          `json:"output_tokens,omitempty"`
	ReasoningTokens          *int64          `json:"reasoning_tokens,omitempty"`
	TotalTokens              *int64          `json:"total_tokens,omitempty"`
	SourceTotalTokens        *int64          `json:"source_total_tokens,omitempty"`
	ProviderRequests         *int64          `json:"provider_requests,omitempty"`
	ProviderRequestScope     string          `json:"provider_request_scope,omitempty"`
	InputIncludesCached      *bool           `json:"input_includes_cached,omitempty"`
	InputIncludesCacheWrite  *bool           `json:"input_includes_cache_write,omitempty"`
	OutputIncludesReasoning  *bool           `json:"output_includes_reasoning,omitempty"`
	Source                   string          `json:"source"`
	Scope                    string          `json:"scope"`
	SessionID                string          `json:"session_id,omitempty"`
	Provider                 string          `json:"provider,omitempty"`
	Model                    string          `json:"model,omitempty"`
	BillingMode              string          `json:"billing_mode,omitempty"`
	ProviderReportedCost     string          `json:"provider_reported_cost,omitempty"`
	ProviderReportedCurrency string          `json:"provider_reported_currency,omitempty"`
	RawUsageDigest           string          `json:"raw_usage_digest,omitempty"`
	RawUsage                 json.RawMessage `json:"raw_usage,omitempty"`
}

// FieldCoverage tracks known sum vs unknown count for one metric field so
// unknown values are never coerced to zero.
type FieldCoverage struct {
	KnownSubtotal int64    `json:"known_subtotal"`
	KnownCount    int      `json:"known_count"`
	UnknownCount  int      `json:"unknown_count"`
	TotalKnown    *int64   `json:"total_known,omitempty"` // non-nil only when UnknownCount == 0 and KnownCount > 0
	Reasons       []string `json:"reasons,omitempty"`
}

func (f *FieldCoverage) add(val *int64, unknownReason string) {
	if val == nil {
		f.UnknownCount++
		if unknownReason != "" && !slices.Contains(f.Reasons, unknownReason) {
			f.Reasons = append(f.Reasons, unknownReason)
		}
		return
	}
	f.KnownCount++
	f.KnownSubtotal += *val
}

func (f *FieldCoverage) finalize() {
	if f.UnknownCount == 0 && f.KnownCount > 0 && !slices.Contains(f.Reasons, "incomplete_dispatch") {
		v := f.KnownSubtotal
		f.TotalKnown = &v
	}
}

// Aggregate summarizes normalized attempts at Task, Executor, or Run granularity.
type Aggregate struct {
	PartialAttempts      int           `json:"partial_attempts,omitempty"`
	TotalAttempts        int           `json:"total_attempts"`
	KnownAttempts        int           `json:"known_attempts"`
	UnknownAttempts      int           `json:"unknown_attempts"`
	InconsistentAttempts int           `json:"inconsistent_attempts"`
	Completeness         string        `json:"completeness"` // none, complete, partial, unknown
	ExecutorCoverage     string        `json:"executor_coverage"`
	WorkflowCoverage     string        `json:"workflow_coverage"`
	Note                 string        `json:"note"`
	Input                FieldCoverage `json:"input_tokens"`
	UncachedInput        FieldCoverage `json:"uncached_input_tokens"`
	CachedInput          FieldCoverage `json:"cached_input_tokens"`
	CacheWrite           FieldCoverage `json:"cache_write_tokens"`
	Output               FieldCoverage `json:"output_tokens"`
	Reasoning            FieldCoverage `json:"reasoning_tokens"`
	Total                FieldCoverage `json:"total_tokens"`
	ModelTurns           FieldCoverage `json:"model_turns"`
	RequestsWithRetries  FieldCoverage `json:"requests_with_retries"`
	ProviderRequests     FieldCoverage `json:"provider_requests"`
}

// Summary holds all four aggregation levels produced from the same normalized attempts.
type Summary struct {
	Attempts   []NormalizedAttempt  `json:"attempts"`
	ByTask     map[string]Aggregate `json:"by_task"`
	ByExecutor map[string]Aggregate `json:"by_executor"`
	RunTotal   Aggregate            `json:"run_total"`
}

type cumulativeBaseline struct {
	requestScope            string
	sessionID               string
	source                  string
	inputIncludesCached     *bool
	inputIncludesCacheWrite *bool
	outputIncludesReasoning *bool
	input                   *int64
	cachedInput             *int64
	cacheWrite              *int64
	output                  *int64
	reasoning               *int64
	total                   *int64
	providerRequests        *int64
}

func boolPtrEqual(a, b *bool) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func intPtr(v int64) *int64 { return &v }
func cloneIntPtr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Normalize deduplicates receipts by DispatchID, converts trusted cumulative
// session counters to per-attempt deltas, validates consistency, and returns
// the four-level Summary.
func Normalize(records []RawRecord) Summary {
	seenDispatch := make(map[string]bool, len(records))
	baselines := make(map[string]cumulativeBaseline)
	attempts := make([]NormalizedAttempt, 0, len(records))

	for i, raw := range records {
		dispatchID := strings.TrimSpace(raw.DispatchID)
		if dispatchID == "" {
			dispatchID = fmt.Sprintf("anon-%03d", i+1)
		}
		if seenDispatch[dispatchID] {
			continue
		}
		seenDispatch[dispatchID] = true

		att := normalizeOne(raw, dispatchID, baselines)
		attempts = append(attempts, att)
	}

	byTaskRaw := map[string][]NormalizedAttempt{}
	byExecRaw := map[string][]NormalizedAttempt{}
	for _, a := range attempts {
		taskKey := a.TaskID
		if taskKey == "" {
			taskKey = "default"
		}
		byTaskRaw[taskKey] = append(byTaskRaw[taskKey], a)
		execKey := a.Executor
		if execKey == "" {
			execKey = "unknown"
		}
		byExecRaw[execKey] = append(byExecRaw[execKey], a)
	}

	byTask := make(map[string]Aggregate, len(byTaskRaw))
	for k, list := range byTaskRaw {
		byTask[k] = aggregateAttempts(list)
	}
	byExec := make(map[string]Aggregate, len(byExecRaw))
	for k, list := range byExecRaw {
		byExec[k] = aggregateAttempts(list)
	}
	return Summary{
		Attempts:   attempts,
		ByTask:     byTask,
		ByExecutor: byExec,
		RunTotal:   aggregateAttempts(attempts),
	}
}

func normalizeOne(raw RawRecord, dispatchID string, baselines map[string]cumulativeBaseline) NormalizedAttempt {
	source := raw.Source
	if source == "" {
		source = "unknown"
	}
	scope := raw.Scope
	if scope == "" {
		scope = "unknown"
	}
	att := NormalizedAttempt{
		Partial: raw.Partial, Observation: raw.Observation,
		DispatchID:               dispatchID,
		TaskID:                   raw.TaskID,
		Executor:                 raw.Executor,
		Mode:                     raw.Mode,
		ObservedAt:               raw.ObservedAt,
		Known:                    raw.Known,
		UnknownReason:            raw.UnknownReason,
		InputIncludesCached:      raw.InputIncludesCached,
		InputIncludesCacheWrite:  raw.InputIncludesCacheWrite,
		OutputIncludesReasoning:  raw.OutputIncludesReasoning,
		Source:                   source,
		Scope:                    scope,
		SessionID:                raw.SessionID,
		Provider:                 raw.Provider,
		Model:                    raw.Model,
		BillingMode:              raw.BillingMode,
		ProviderRequestScope:     raw.ProviderRequestScope,
		ProviderReportedCost:     raw.ProviderReportedCost,
		ProviderReportedCurrency: raw.ProviderReportedCurrency,
		RawUsage:                 raw.RawUsage,
	}
	if len(raw.RawUsage) > 0 {
		att.RawUsageDigest = fmt.Sprintf("%x", sha256.Sum256(raw.RawUsage))
	}
	// Request counters are independent of token coverage. Without a
	// cumulative baseline only per-call counts are safe to retain here.
	if scope == "per_call" && raw.ProviderRequests != nil && *raw.ProviderRequests >= 0 {
		att.ProviderRequests = cloneIntPtr(raw.ProviderRequests)
	}
	if !raw.Known {
		if att.UnknownReason == "" {
			att.UnknownReason = "usage_unknown"
		}
		return att
	}
	if raw.InputTokens == nil && raw.OutputTokens == nil && raw.TotalTokens == nil {
		att.Known = false
		if att.UnknownReason == "" {
			att.UnknownReason = "missing_token_fields"
		}
		return att
	}

	inTok := cloneIntPtr(raw.InputTokens)
	cachedTok := cloneIntPtr(raw.CachedInputTokens)
	writeTok := cloneIntPtr(raw.CacheWriteTokens)
	outTok := cloneIntPtr(raw.OutputTokens)
	reasTok := cloneIntPtr(raw.ReasoningTokens)
	totTok := cloneIntPtr(raw.TotalTokens)
	reqCnt := cloneIntPtr(raw.ProviderRequests)
	att.SourceTotalTokens = cloneIntPtr(raw.TotalTokens)

	// Negative numbers are always invalid.
	for name, ptr := range map[string]*int64{
		"input_tokens": inTok, "cached_input_tokens": cachedTok, "cache_write_tokens": writeTok,
		"output_tokens": outTok, "reasoning_tokens": reasTok, "total_tokens": totTok, "provider_requests": reqCnt,
	} {
		if ptr != nil && *ptr < 0 {
			att.Known = false
			att.Inconsistent = true
			att.InconsistencyReason = "negative " + name
			att.UnknownReason = "inconsistent_usage"
			return att
		}
	}

	// Cumulative session delta conversion: ONLY when same session, same source,
	// same inclusion semantics, and monotonic (non-decreasing) counters.
	if scope == "session_cumulative" {
		if raw.SessionID == "" {
			att.Known = false
			att.Inconsistent = true
			att.InconsistencyReason = "session_cumulative usage missing session_id"
			att.UnknownReason = "inconsistent_usage"
			return att
		}
		sessKey := raw.Executor + "::" + raw.SessionID
		if prev, hasPrev := baselines[sessKey]; hasPrev {
			if prev.source != source || prev.requestScope != raw.ProviderRequestScope ||
				!boolPtrEqual(prev.inputIncludesCached, raw.InputIncludesCached) ||
				!boolPtrEqual(prev.inputIncludesCacheWrite, raw.InputIncludesCacheWrite) ||
				!boolPtrEqual(prev.outputIncludesReasoning, raw.OutputIncludesReasoning) {
				att.Known = false
				att.Inconsistent = true
				att.InconsistencyReason = "cumulative usage accounting convention changed mid-session"
				att.UnknownReason = "inconsistent_usage"
				return att
			}
			var err error
			if inTok, err = diffMonotonic("input_tokens", inTok, prev.input); err != nil {
				return markInconsistent(att, err.Error())
			}
			if cachedTok, err = diffMonotonic("cached_input_tokens", cachedTok, prev.cachedInput); err != nil {
				return markInconsistent(att, err.Error())
			}
			if writeTok, err = diffMonotonic("cache_write_tokens", writeTok, prev.cacheWrite); err != nil {
				return markInconsistent(att, err.Error())
			}
			if outTok, err = diffMonotonic("output_tokens", outTok, prev.output); err != nil {
				return markInconsistent(att, err.Error())
			}
			if reasTok, err = diffMonotonic("reasoning_tokens", reasTok, prev.reasoning); err != nil {
				return markInconsistent(att, err.Error())
			}
			if totTok, err = diffMonotonic("total_tokens", totTok, prev.total); err != nil {
				return markInconsistent(att, err.Error())
			}
			if reqCnt, err = diffMonotonic("provider_requests", reqCnt, prev.providerRequests); err != nil {
				return markInconsistent(att, err.Error())
			}
		}
		// Advance trusted cumulative baseline with the raw cumulative readings.
		baselines[sessKey] = cumulativeBaseline{
			requestScope:            raw.ProviderRequestScope,
			sessionID:               raw.SessionID,
			source:                  source,
			inputIncludesCached:     raw.InputIncludesCached,
			inputIncludesCacheWrite: raw.InputIncludesCacheWrite,
			outputIncludesReasoning: raw.OutputIncludesReasoning,
			input:                   cloneIntPtr(raw.InputTokens),
			cachedInput:             cloneIntPtr(raw.CachedInputTokens),
			cacheWrite:              cloneIntPtr(raw.CacheWriteTokens),
			output:                  cloneIntPtr(raw.OutputTokens),
			reasoning:               cloneIntPtr(raw.ReasoningTokens),
			total:                   cloneIntPtr(raw.TotalTokens),
			providerRequests:        cloneIntPtr(raw.ProviderRequests),
		}
	}

	att.InputTokens = inTok
	att.CachedInputTokens = cachedTok
	att.CacheWriteTokens = writeTok
	att.OutputTokens = outTok
	att.ReasoningTokens = reasTok
	att.TotalTokens = totTok
	att.ProviderRequests = reqCnt

	// Derive uncached input ONLY when accounting convention is unambiguous!
	// A zero cached/cache-write count has zero subtraction impact regardless of inclusion flag.
	if inTok != nil {
		uncached := *inTok
		canSplit := true
		if cachedTok != nil && *cachedTok > 0 {
			if raw.InputIncludesCached == nil {
				canSplit = false
			} else if *raw.InputIncludesCached {
				uncached -= *cachedTok
			}
		}
		if writeTok != nil && *writeTok > 0 {
			if raw.InputIncludesCacheWrite == nil {
				canSplit = false
			} else if *raw.InputIncludesCacheWrite {
				uncached -= *writeTok
			}
		}
		if canSplit {
			if uncached < 0 {
				return markInconsistent(att, "cached_input_tokens + cache_write_tokens exceeds input_tokens")
			}
			att.UncachedInputTokens = intPtr(uncached)
		}
	}

	// Verify reasoning subset consistency if declared included in output.
	if outTok != nil && reasTok != nil && raw.OutputIncludesReasoning != nil && *raw.OutputIncludesReasoning {
		if *reasTok > *outTok {
			return markInconsistent(att, "reasoning_tokens exceeds output_tokens")
		}
	}

	// Reconcile total_tokens against component counts when all relevant flags are known.
	if inTok != nil && outTok != nil {
		expectedTotal := *inTok + *outTok
		if cachedTok != nil && raw.InputIncludesCached != nil && !*raw.InputIncludesCached {
			expectedTotal += *cachedTok
		}
		if writeTok != nil && raw.InputIncludesCacheWrite != nil && !*raw.InputIncludesCacheWrite {
			expectedTotal += *writeTok
		}
		if reasTok != nil && raw.OutputIncludesReasoning != nil && !*raw.OutputIncludesReasoning {
			expectedTotal += *reasTok
		}
		if totTok == nil {
			// Only synthesize total when no ambiguous non-zero uncounted components exist.
			if (cachedTok == nil || *cachedTok == 0 || raw.InputIncludesCached != nil) &&
				(writeTok == nil || *writeTok == 0 || raw.InputIncludesCacheWrite != nil) &&
				(reasTok == nil || *reasTok == 0 || raw.OutputIncludesReasoning != nil) {
				att.TotalTokens = intPtr(expectedTotal)
			}
		} else if (cachedTok == nil || *cachedTok == 0 || raw.InputIncludesCached != nil) &&
			(writeTok == nil || *writeTok == 0 || raw.InputIncludesCacheWrite != nil) &&
			(reasTok == nil || *reasTok == 0 || raw.OutputIncludesReasoning != nil) {
			if *totTok != expectedTotal {
				return markInconsistent(att, fmt.Sprintf("total_tokens (%d) conflicts with component sum (%d)", *totTok, expectedTotal))
			}
		}
	}

	return att
}

func diffMonotonic(name string, current, previous *int64) (*int64, error) {
	if current == nil {
		return nil, nil
	}
	if previous == nil {
		return cloneIntPtr(current), nil
	}
	if *current < *previous {
		return nil, fmt.Errorf("cumulative %s decreased (%d < %d): possible session reset or truncation", name, *current, *previous)
	}
	return intPtr(*current - *previous), nil
}

func markInconsistent(att NormalizedAttempt, reason string) NormalizedAttempt {
	att.Known = false
	att.Inconsistent = true
	att.InconsistencyReason = reason
	att.UnknownReason = "inconsistent_usage"
	att.InputTokens = nil
	att.UncachedInputTokens = nil
	att.CachedInputTokens = nil
	att.CacheWriteTokens = nil
	att.OutputTokens = nil
	att.ReasoningTokens = nil
	att.TotalTokens = nil
	return att
}

func aggregateAttempts(list []NormalizedAttempt) Aggregate {
	agg := Aggregate{
		TotalAttempts:    len(list),
		ExecutorCoverage: ScopeExecutorOnly,
		WorkflowCoverage: "partial_external_host_excluded",
		Note:             WorkflowCoverageNote,
	}
	for _, a := range list {
		var turns, requests, retries *int64
		if !a.Inconsistent {
			switch a.ProviderRequestScope {
			case "model_turns":
				turns = a.ProviderRequests
			case "provider_requests":
				requests = a.ProviderRequests
			case "retries_included":
				retries = a.ProviderRequests
			}
		}
		agg.ModelTurns.add(turns, "model_turns_not_observable")
		agg.ProviderRequests.add(requests, "provider_requests_not_observable")
		agg.RequestsWithRetries.add(retries, "retries_included_not_observable")
		if a.Inconsistent {
			agg.InconsistentAttempts++
		}
		if !a.Known {
			agg.UnknownAttempts++
			reason := a.UnknownReason
			if reason == "" {
				reason = "usage_unknown"
			}
			agg.Input.add(nil, reason)
			agg.UncachedInput.add(nil, reason)
			agg.CachedInput.add(nil, reason)
			agg.CacheWrite.add(nil, reason)
			agg.Output.add(nil, reason)
			agg.Reasoning.add(nil, reason)
			agg.Total.add(nil, reason)
			continue
		}
		agg.KnownAttempts++
		if a.Partial {
			agg.PartialAttempts++
		}
		agg.Input.add(a.InputTokens, "missing_input_tokens")
		agg.UncachedInput.add(a.UncachedInputTokens, "ambiguous_cache_accounting")
		agg.CachedInput.add(a.CachedInputTokens, "cached_input_not_reported")
		agg.CacheWrite.add(a.CacheWriteTokens, "cache_write_not_reported")
		agg.Output.add(a.OutputTokens, "missing_output_tokens")
		agg.Reasoning.add(a.ReasoningTokens, "reasoning_tokens_not_reported")
		agg.Total.add(a.TotalTokens, "missing_total_tokens")
	}
	if agg.PartialAttempts > 0 {
		for _, field := range []*FieldCoverage{&agg.Input, &agg.CachedInput, &agg.UncachedInput, &agg.CacheWrite, &agg.Output, &agg.Reasoning, &agg.Total, &agg.ModelTurns} {
			if field.KnownCount > 0 {
				field.Reasons = append(field.Reasons, "incomplete_dispatch")
			}
		}
	}
	agg.Input.finalize()
	agg.UncachedInput.finalize()
	agg.CachedInput.finalize()
	agg.CacheWrite.finalize()
	agg.Output.finalize()
	agg.Reasoning.finalize()
	agg.Total.finalize()
	agg.ProviderRequests.finalize()
	agg.ModelTurns.finalize()
	agg.RequestsWithRetries.finalize()

	switch {
	case agg.TotalAttempts == 0:
		agg.Completeness = "none"
	case agg.KnownAttempts == 0:
		agg.Completeness = "unknown"
	case agg.UnknownAttempts > 0 || agg.PartialAttempts > 0:
		agg.Completeness = "partial"
	default:
		agg.Completeness = "complete"
	}
	return agg
}
