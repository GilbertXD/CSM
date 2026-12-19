package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/usage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func TestExtendedUsageDetailPersistenceAndCostClosure(t *testing.T) {
	cw := int64(200)
	reqs := int64(3)
	inc := true
	detail := &workflow.UsageDetail{
		InputIncludesCached:      &inc,
		InputIncludesCacheWrite:  &inc,
		OutputIncludesReasoning:  &inc,
		CacheWriteTokens:         &cw,
		ProviderRequests:         &reqs,
		ProviderRequestScope:     "model_turns",
		Source:                   "native_event",
		Scope:                    "per_call",
		SessionID:                "sess-1",
		Provider:                 "deepseek",
		Model:                    "deepseek-flash",
		ProviderReportedCost:     "0.0042",
		ProviderReportedCurrency: "USD",
	}

	// 1. Verify storage RecordStepUsage -> SummarizeRunUsage preserves UsageDetail
	store, err := storage.New(t.TempDir(), "csm-test-v1")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.CreateRun("run-usage-detail")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	meta := storage.RunMetadata{
		RunID:             "run-usage-detail",
		TaskID:            "task-1",
		Status:            workflow.StatusRunning,
		Workspace:         t.TempDir(),
		RoleModes:         workflow.RoleModes{Builder: workflow.RoleModeExecutor},
		ExecutorSelection: workflow.ExecutorSelection{Builder: "pi"},
		BuilderConfig:     json.RawMessage(`{}`),
	}
	step, err := store.ReserveTaskStep(workflow.RunRequest{RunID: meta.RunID, Workspace: meta.Workspace, RoleModes: meta.RoleModes, ExecutorSelection: meta.ExecutorSelection}, 1, workflow.ExecutionModeBuild, workflow.SessionActionNew, "")
	if err != nil {
		t.Fatal(err)
	}
	tok := workflow.TokenUsage{
		Known:             true,
		InputTokens:       1000,
		CachedInputTokens: 300,
		OutputTokens:      100,
		TotalTokens:       1100,
		Detail:            detail,
	}
	if err := store.RecordStepUsage("run-usage-detail", step.StepID, "pi", workflow.ExecutionModeBuild, true, tok); err != nil {
		t.Fatal(err)
	}
	legacySummary := store.SummarizeRunUsage("run-usage-detail", meta)
	if len(legacySummary.Steps) != 1 || legacySummary.Steps[0].Detail == nil {
		t.Fatalf("expected persisted UsageDetail in SummarizeRunUsage, got %+v", legacySummary)
	}

	// 2. Verify buildFixedRunUsageSummary and buildTaskPlanUsageSummary preserve extended fields
	fixedSummary := buildFixedRunUsageSummary("run-usage-detail", legacySummary, meta)
	if fixedSummary.RunTotal.CacheWrite.TotalKnown == nil || *fixedSummary.RunTotal.CacheWrite.TotalKnown != 200 {
		t.Fatalf("fixed summary lost cache_write_tokens: %+v", fixedSummary.RunTotal.CacheWrite)
	}
	if fixedSummary.RunTotal.ModelTurns.TotalKnown == nil || *fixedSummary.RunTotal.ModelTurns.TotalKnown != 3 {
		t.Fatalf("fixed summary lost model_turns: %+v", fixedSummary.RunTotal.ModelTurns)
	}
	if fixedSummary.Attempts[0].Provider != "deepseek" || fixedSummary.Attempts[0].Model != "deepseek-flash" {
		t.Fatalf("fixed summary lost provider/model: %+v", fixedSummary.Attempts[0])
	}

	planSummary := buildTaskPlanUsageSummary("run-plan-detail", []taskAttempt{
		{ID: 1, Task: "t1", Executor: "pi", Mode: "build", Usage: &tok},
	}, nil)
	card := usage.RateCard{
		Version: "test-v1",
		Rules: []usage.RateRule{{
			ID:            "pi-deepseek-flash",
			Provider:      "deepseek",
			Model:         "deepseek-flash",
			RateVersion:   "r1",
			Currency:      "USD",
			UnitTokens:    1000,
			UncachedInput: "1.0",
			CachedInput:   "0.5",
			CacheWrite:    "2.0",
			Output:        "4.0",
		}},
	}
	cost, err := usage.EstimateCost(planSummary, card)
	if err != nil {
		t.Fatal(err)
	}
	// uncached = 1000 - 300 - 200 = 500 -> 0.5; cached = 300 -> 0.15; cache_write = 200 -> 0.4; output = 100 -> 0.4; sum = 1.45
	usd := cost.ByCurrency["USD"]
	if usd.EstimatedTotal == nil || *usd.EstimatedTotal != "1.45" {
		t.Fatalf("expected exact EstimatedTotal 1.45 including cache_write, got %+v", usd)
	}
	if usd.ProviderReportedTotal == nil || *usd.ProviderReportedTotal != "0.0042" {
		t.Fatalf("expected separate provider_reported_total 0.0042, got %+v", usd)
	}
	if cost.Attempts[0].RateSnapshot == nil || cost.Attempts[0].RateSnapshot.RuleID != "pi-deepseek-flash" {
		t.Fatalf("expected provider/model rate match, got %+v", cost.Attempts[0].RateSnapshot)
	}

	// 3. Verify partial estimate protection: when cache_write is UNKNOWN on a rule with cache_write > 0,
	// KnownSubtotal is still computed, while EstimatedTotal MUST stay nil (never presented as complete bill).
	legacyOnly := workflow.TokenUsage{Known: true, InputTokens: 1000, CachedInputTokens: 300, OutputTokens: 100, TotalTokens: 1100}
	partialSummary := buildTaskPlanUsageSummary("run-plan-partial", []taskAttempt{
		{ID: 1, Task: "t1", Executor: "pi", Mode: "build", Usage: &legacyOnly},
	}, nil)
	partialCard := usage.RateCard{
		Version: "test-v1",
		Rules: []usage.RateRule{{
			ID:            "pi-fallback",
			Executor:      "pi",
			RateVersion:   "r1",
			Currency:      "USD",
			UnitTokens:    1000,
			UncachedInput: "1.0",
			CachedInput:   "0.5",
			CacheWrite:    "2.0",
			Output:        "4.0",
		}},
	}
	partialCost, err := usage.EstimateCost(partialSummary, partialCard)
	if err != nil {
		t.Fatal(err)
	}
	pUSD := partialCost.ByCurrency["USD"]
	if pUSD.EstimatedTotal != nil {
		t.Fatalf("expected EstimatedTotal=nil when priced cache_write is unknown, got %+v", pUSD)
	}
	if pUSD.IncompleteReason != "unknown_priced_components" || pUSD.KnownSubtotal != "1.25" {
		t.Fatalf("expected KnownSubtotal=1.25 with IncompleteReason=unknown_priced_components, got %+v", pUSD)
	}
}

func TestLoadAndEstimateCostRejectsUnknownTopLevelFields(t *testing.T) {
	badPath := filepath.Join(t.TempDir(), "bad-rates.json")
	if err := os.WriteFile(badPath, []byte(`{"version":"v1","rates":[{"id":"x"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAndEstimateCost(badPath, usage.Summary{}); err == nil {
		t.Fatal("expected unknown top-level field 'rates' in rate card to be rejected")
	}
	emptyPath := filepath.Join(t.TempDir(), "empty-rates.json")
	if err := os.WriteFile(emptyPath, []byte(`{"version":"v1","rules":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAndEstimateCost(emptyPath, usage.Summary{}); err == nil {
		t.Fatal("expected empty rate card rules to be rejected")
	}
}

func TestOptionalUsageUnknownVsExplicitZero(t *testing.T) {
	for _, known := range []bool{false, true} {
		d := &workflow.UsageDetail{Source: "native_event", Scope: "per_call"}
		if known {
			d.CachedInputTokens = i64Ptr(0)
			d.ReasoningTokens = i64Ptr(0)
			d.CacheWriteTokens = i64Ptr(0)
		}
		u := workflow.TokenUsage{Known: true, InputTokens: 80, OutputTokens: 20, TotalTokens: 100, Detail: d}
		s := buildTaskPlanUsageSummary("demo", []taskAttempt{{ID: 1, Task: "task", Executor: "pi", Usage: &u}}, nil)
		a := s.Attempts[0]
		for _, p := range []*int64{a.CachedInputTokens, a.CacheWriteTokens, a.ReasoningTokens} {
			if (p != nil) != known {
				t.Fatalf("known=%v attempt=%+v", known, a)
			}
		}
	}
}

func TestRateCardsRequireOneUnambiguousDecimalDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prices.json")
	const legacy = `{"currency":"TEST","per_million":{"fake":{"uncached_input":0.5,"cached_input":"0","output":2e-3}}}`
	const unified = `{"version":"test","rules":[{"executor":"fake","currency":"TEST","unit_tokens":1000,"uncached_input":"0.5","output":"2e-3"}]}`
	for i, raw := range []string{
		legacy, unified, legacy + "{}",
		`{"currency":"A","currency":"B","per_million":{"fake":{"uncached_input":1,"output":2}}}`,
		`{"currency":"TEST","per_million":{"fake":{"uncached_input":1,"output":2,"output":3}}}`,
		strings.Replace(unified, "0.5", "1/2", 1),
		strings.Replace(unified, "0.5", "0x11", 1),
		strings.Replace(unified, "0.5", "012_345", 1),
	} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := loadAndEstimateCost(path, usage.Summary{})
		if (i < 2) != (err == nil) {
			t.Errorf("case %d: unexpected result: %v", i, err)
		}
	}
}
