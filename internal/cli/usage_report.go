package cli

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"os"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/usage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func boolPtr(v bool) *bool  { return &v }
func i64Ptr(v int64) *int64 { return &v }

func applyUsageDetail(rec *usage.RawRecord, d *workflow.UsageDetail) {
	if d == nil {
		return
	}
	if d.InputIncludesCached != nil {
		rec.InputIncludesCached = boolPtr(*d.InputIncludesCached)
	}
	if d.InputIncludesCacheWrite != nil {
		rec.InputIncludesCacheWrite = boolPtr(*d.InputIncludesCacheWrite)
	}
	if d.OutputIncludesReasoning != nil {
		rec.OutputIncludesReasoning = boolPtr(*d.OutputIncludesReasoning)
	}
	if d.CachedInputTokens != nil {
		rec.CachedInputTokens = i64Ptr(*d.CachedInputTokens)
	}
	if d.CacheWriteTokens != nil {
		rec.CacheWriteTokens = i64Ptr(*d.CacheWriteTokens)
	}
	if d.ReasoningTokens != nil {
		rec.ReasoningTokens = i64Ptr(*d.ReasoningTokens)
	}
	if d.ProviderRequests != nil {
		rec.ProviderRequests = i64Ptr(*d.ProviderRequests)
	}
	if d.ProviderRequestScope != "" {
		rec.ProviderRequestScope = d.ProviderRequestScope
	}
	if d.Source != "" {
		rec.Source = d.Source
	}
	if d.Scope != "" {
		rec.Scope = d.Scope
	}
	if d.SessionID != "" {
		rec.SessionID = d.SessionID
	}
	if d.Provider != "" {
		rec.Provider = d.Provider
	}
	if d.Model != "" {
		rec.Model = d.Model
	}
	if d.BillingMode != "" {
		rec.BillingMode = d.BillingMode
	}
	if d.ProviderReportedCost != "" {
		rec.ProviderReportedCost = d.ProviderReportedCost
	}
	if d.ProviderReportedCurrency != "" {
		rec.ProviderReportedCurrency = d.ProviderReportedCurrency
	}
}

func buildFixedRunUsageSummary(runID string, legacy workflow.RunTokenUsageSummary, meta storage.RunMetadata) usage.Summary {
	records := make([]usage.RawRecord, 0, len(legacy.Steps))
	model := meta.BuilderPolicy.Model
	for _, step := range legacy.Steps {
		rec := usage.RawRecord{
			DispatchID: runID + ":" + step.StepID,
			TaskID:     meta.TaskID,
			Executor:   step.Executor,
			Mode:       string(step.ExecutionMode),
			ObservedAt: step.RecordedAt,
			Known:      step.Known,
			Model:      model,
			Source:     "structured_receipt",
			Scope:      "per_call",
		}
		if step.Known {
			rec.InputTokens = i64Ptr(step.Usage.InputTokens)
			if step.Usage.CachedInputTokens > 0 {
				rec.CachedInputTokens = i64Ptr(step.Usage.CachedInputTokens)
			}
			rec.OutputTokens = i64Ptr(step.Usage.OutputTokens)
			if step.Usage.ReasoningOutputTokens > 0 {
				rec.ReasoningTokens = i64Ptr(step.Usage.ReasoningOutputTokens)
			}
			rec.TotalTokens = i64Ptr(step.Usage.TotalTokens)
			rec.InputIncludesCached = boolPtr(true)
			rec.OutputIncludesReasoning = boolPtr(true)
		} else {
			rec.UnknownReason = "usage_unknown"
		}
		applyUsageDetail(&rec, step.Detail)
		records = append(records, rec)
	}
	return usage.Normalize(records)
}

func buildTaskPlanUsageSummary(runID string, attempts []taskAttempt, bindings map[string]taskBinding) usage.Summary {
	records := make([]usage.RawRecord, 0, len(attempts))
	for _, att := range attempts {
		if att.Blocked {
			continue
		}
		model := att.Model
		if b, ok := bindings[att.Task]; att.Revision <= 1 && model == "" && ok && b.Resolution != nil {
			if eff, ok := b.Resolution.Effective["model"]; ok {
				model = eff.Value
			}
		}
		obsAt := att.Finished
		if obsAt.IsZero() {
			obsAt = att.Started
		}
		rec := usage.RawRecord{
			DispatchID: fmt.Sprintf("%s:attempt-%d", runID, att.ID),
			TaskID:     att.Task,
			Executor:   att.Executor,
			Mode:       att.Mode,
			ObservedAt: obsAt,
			Model:      model,
			Source:     "structured_receipt",
			Scope:      "per_call",
		}
		if att.Usage != nil && att.Usage.Known {
			rec.Known = true
			rec.InputTokens = i64Ptr(att.Usage.InputTokens)
			if att.Usage.CachedInputTokens > 0 {
				rec.CachedInputTokens = i64Ptr(att.Usage.CachedInputTokens)
			}
			rec.OutputTokens = i64Ptr(att.Usage.OutputTokens)
			if att.Usage.ReasoningOutputTokens > 0 {
				rec.ReasoningTokens = i64Ptr(att.Usage.ReasoningOutputTokens)
			}
			rec.TotalTokens = i64Ptr(att.Usage.TotalTokens)
			rec.InputIncludesCached = boolPtr(true)
			rec.OutputIncludesReasoning = boolPtr(true)
		} else {
			rec.Known = false
			rec.UnknownReason = "usage_unknown"
		}
		if att.Usage != nil {
			applyUsageDetail(&rec, att.Usage.Detail)
		}
		records = append(records, rec)
	}
	return usage.Normalize(records)
}

func loadAndEstimateCost(ratesPath string, summary usage.Summary) (*usage.CostReport, error) {
	if ratesPath == "" {
		return nil, nil
	}
	data, err := os.ReadFile(ratesPath)
	if err != nil {
		return nil, fmt.Errorf("read rate card: %w", err)
	}
	var card usage.RateCard
	strictErr := jsonv2.Unmarshal(data, &card, jsonv2.RejectUnknownMembers(true))
	if strictErr != nil || len(card.Rules) == 0 {
		// Compatibility: also accept legacy estimate.py format {"currency":"USD","per_million":{...}}.
		var legacy struct {
			Currency   string `json:"currency"`
			PerMillion map[string]struct {
				UncachedInput json.Number `json:"uncached_input"`
				CachedInput   json.Number `json:"cached_input"`
				CacheWrite    json.Number `json:"cache_write"`
				Output        json.Number `json:"output"`
			} `json:"per_million"`
		}
		if legacyErr := unmarshalLegacyPrices(data, &legacy); legacyErr == nil && legacy.Currency != "" && len(legacy.PerMillion) > 0 {
			card = usage.RateCard{Version: "legacy-per-million"}
			for execName, row := range legacy.PerMillion {
				card.Rules = append(card.Rules, usage.RateRule{
					ID:            "legacy-" + execName,
					Executor:      execName,
					RateVersion:   "legacy",
					Currency:      legacy.Currency,
					UnitTokens:    1_000_000,
					UncachedInput: row.UncachedInput.String(),
					CachedInput:   row.CachedInput.String(),
					CacheWrite:    row.CacheWrite.String(),
					Output:        row.Output.String(),
				})
			}
		} else if strictErr != nil {
			return nil, fmt.Errorf("parse rate card JSON: %w", strictErr)
		} else {
			return nil, fmt.Errorf("parse rate card JSON: rate card must define at least one rule in \"rules\" (or legacy \"currency\" + \"per_million\")")
		}
	}
	report, err := usage.EstimateCost(summary, card)
	if err != nil {
		return nil, err
	}
	return &report, nil
}

func unmarshalLegacyPrices(data []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}
