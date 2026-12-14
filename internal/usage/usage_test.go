package usage_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/usage"
)

func i64(v int64) *int64 { return &v }
func bptr(v bool) *bool  { return &v }

// Section 5 Reconciliation Sample:
// Input 1,000 (includes cached_input 400 and cache_write 100),
// Output 200 (includes reasoning 80), Total 1,200.
// Synthetic per-1k rates: uncached=2, cached=0.5, cache_write=3, output=5.
// Expected: (500*2 + 400*0.5 + 100*3 + 200*5) / 1000 = 2.5.
// Duplicate receipt -> still 2.5.
// Adding one unknown-usage dispatch -> known_subtotal=2.5, estimated_total=nil.
func TestSection5ReconciliationSample(t *testing.T) {
	receipt := usage.RawRecord{
		DispatchID:              "run-1:step-001",
		TaskID:                  "api",
		Executor:                "synth",
		Mode:                    "build",
		Known:                   true,
		InputTokens:             i64(1000),
		CachedInputTokens:       i64(400),
		CacheWriteTokens:        i64(100),
		OutputTokens:            i64(200),
		ReasoningTokens:         i64(80),
		TotalTokens:             i64(1200),
		InputIncludesCached:     bptr(true),
		InputIncludesCacheWrite: bptr(true),
		OutputIncludesReasoning: bptr(true),
		Source:                  "structured_receipt",
		Scope:                   "per_call",
		Provider:                "synthetic",
		Model:                   "synth-model-v1",
		BillingMode:             "api_metered",
		RawUsage:                json.RawMessage(`{"in":1000,"out":200}`),
	}
	card := usage.RateCard{
		Version: "test-rates-v1",
		Rules: []usage.RateRule{{
			ID:            "synth-v1",
			Provider:      "synthetic",
			Model:         "synth-model-v1",
			RateVersion:   "2026-12-13",
			EffectiveFrom: "2026-12-01",
			Currency:      "TEST",
			UnitTokens:    1000,
			UncachedInput: "2",
			CachedInput:   "0.5",
			CacheWrite:    "3",
			Output:        "5",
		}},
	}

	// 1. Single receipt + duplicate of exact same dispatch ID -> deduplicated to 2.5.
	sum := usage.Normalize([]usage.RawRecord{receipt, receipt})
	if len(sum.Attempts) != 1 {
		t.Fatalf("expected 1 deduplicated attempt, got %d", len(sum.Attempts))
	}
	if sum.RunTotal.Total.TotalKnown == nil || *sum.RunTotal.Total.TotalKnown != 1200 {
		t.Fatalf("expected total 1200, got %+v", sum.RunTotal.Total)
	}
	if sum.RunTotal.UncachedInput.TotalKnown == nil || *sum.RunTotal.UncachedInput.TotalKnown != 500 {
		t.Fatalf("expected uncached input 500, got %+v", sum.RunTotal.UncachedInput)
	}
	cost, err := usage.EstimateCost(sum, card)
	if err != nil {
		t.Fatal(err)
	}
	tc := cost.ByCurrency["TEST"]
	if tc.KnownSubtotal != "2.5" || tc.EstimatedTotal == nil || *tc.EstimatedTotal != "2.5" {
		t.Fatalf("expected exact 2.5 total, got %+v", tc)
	}
	if cost.Attempts[0].RateSnapshot == nil || cost.Attempts[0].RateSnapshot.RateVersion != "2026-12-13" {
		t.Fatalf("expected pinned rate snapshot, got %+v", cost.Attempts[0])
	}

	// 2. Add one unknown-usage dispatch -> known_subtotal stays 2.5, estimated_total becomes nil.
	unknown := usage.RawRecord{
		DispatchID:    "run-1:step-002",
		TaskID:        "ui",
		Executor:      "synth",
		Mode:          "build",
		Known:         false,
		UnknownReason: "provider_omitted_usage",
	}
	sum2 := usage.Normalize([]usage.RawRecord{receipt, receipt, unknown})
	if sum2.RunTotal.Completeness != "partial" || sum2.RunTotal.KnownAttempts != 1 || sum2.RunTotal.UnknownAttempts != 1 {
		t.Fatalf("expected partial completeness, got %+v", sum2.RunTotal)
	}
	cost2, err := usage.EstimateCost(sum2, card)
	if err != nil {
		t.Fatal(err)
	}
	tc2 := cost2.ByCurrency["TEST"]
	if tc2.KnownSubtotal != "2.5" || tc2.EstimatedTotal != nil {
		t.Fatalf("expected known_subtotal=2.5 and estimated_total=nil, got %+v", tc2)
	}
}

func TestT08CumulativeDeltaRollbackAmbiguityAndFourLevels(t *testing.T) {
	// Session cumulative turn 1 (100 in, 50 out) -> turn 2 (260 in, 110 out -> delta 160 in, 60 out)
	// -> turn 3 reset/rollback (90 in < 260 -> inconsistent, never negative!).
	t1 := usage.RawRecord{
		DispatchID: "d1", TaskID: "t1", Executor: "ex-a", Known: true,
		InputTokens: i64(100), CachedInputTokens: i64(0), OutputTokens: i64(50), TotalTokens: i64(150),
		InputIncludesCached: bptr(true), OutputIncludesReasoning: bptr(true),
		Source: "session_log", Scope: "session_cumulative", SessionID: "sess-1",
	}
	t2 := usage.RawRecord{
		DispatchID: "d2", TaskID: "t1", Executor: "ex-a", Known: true,
		InputTokens: i64(260), CachedInputTokens: i64(60), OutputTokens: i64(110), TotalTokens: i64(370),
		InputIncludesCached: bptr(true), OutputIncludesReasoning: bptr(true),
		Source: "session_log", Scope: "session_cumulative", SessionID: "sess-1",
	}
	t3Rollback := usage.RawRecord{
		DispatchID: "d3", TaskID: "t1", Executor: "ex-a", Known: true,
		InputTokens: i64(90), CachedInputTokens: i64(0), OutputTokens: i64(20), TotalTokens: i64(110),
		InputIncludesCached: bptr(true), OutputIncludesReasoning: bptr(true),
		Source: "session_log", Scope: "session_cumulative", SessionID: "sess-1",
	}
	// Ambiguous cache accounting (CachedInputTokens set, InputIncludesCached nil -> UncachedInput must be nil!).
	ambig := usage.RawRecord{
		DispatchID: "d4", TaskID: "t2", Executor: "ex-b", Known: true,
		InputTokens: i64(500), CachedInputTokens: i64(100), OutputTokens: i64(100), TotalTokens: i64(600),
		Source: "native_event", Scope: "per_call",
	}

	sum := usage.Normalize([]usage.RawRecord{t1, t2, t3Rollback, ambig})
	if len(sum.Attempts) != 4 {
		t.Fatalf("expected 4 attempts, got %d", len(sum.Attempts))
	}
	// Verify delta on t2: 160 in, 60 cached, 100 uncached, 60 out, 220 total.
	a2 := sum.Attempts[1]
	if !a2.Known || *a2.InputTokens != 160 || *a2.CachedInputTokens != 60 || *a2.UncachedInputTokens != 100 || *a2.OutputTokens != 60 || *a2.TotalTokens != 220 {
		t.Fatalf("wrong cumulative delta on t2: %+v", a2)
	}
	// Verify t3Rollback flagged inconsistent and NOT negative!
	a3 := sum.Attempts[2]
	if a3.Known || !a3.Inconsistent || a3.InputTokens != nil {
		t.Fatalf("rollback must be marked inconsistent with nil counts: %+v", a3)
	}
	// Verify ambig has nil UncachedInputTokens (no guesswork!).
	a4 := sum.Attempts[3]
	if !a4.Known || a4.UncachedInputTokens != nil {
		t.Fatalf("ambiguous cache accounting must leave UncachedInputTokens nil: %+v", a4)
	}
	// Verify 4-level aggregation consistency: sum of ByTask known subtotals == RunTotal known subtotal.
	taskInSum := sum.ByTask["t1"].Input.KnownSubtotal + sum.ByTask["t2"].Input.KnownSubtotal
	execInSum := sum.ByExecutor["ex-a"].Input.KnownSubtotal + sum.ByExecutor["ex-b"].Input.KnownSubtotal
	if taskInSum != sum.RunTotal.Input.KnownSubtotal || execInSum != sum.RunTotal.Input.KnownSubtotal {
		t.Fatalf("4-level mismatch: task=%d exec=%d run=%d", taskInSum, execInSum, sum.RunTotal.Input.KnownSubtotal)
	}
	// Provider requests unknown on all 4 -> TotalKnown must be nil (never coerced to 0!).
	if sum.RunTotal.ProviderRequests.TotalKnown != nil || sum.RunTotal.ProviderRequests.UnknownCount != 4 {
		t.Fatalf("unknown provider requests must not coerce to 0: %+v", sum.RunTotal.ProviderRequests)
	}
}

func TestT09MultiCurrencySubscriptionLocalAndProviderReported(t *testing.T) {
	records := []usage.RawRecord{
		{
			DispatchID: "usd-1", TaskID: "t1", Executor: "codex", Known: true,
			InputTokens: i64(1000), OutputTokens: i64(500), TotalTokens: i64(1500),
			InputIncludesCached: bptr(true), OutputIncludesReasoning: bptr(true),
			Provider: "openai", Model: "m-usd", BillingMode: "api_metered",
			ProviderReportedCost: "0.015", ProviderReportedCurrency: "USD",
		},
		{
			DispatchID: "eur-1", TaskID: "t2", Executor: "pi", Known: true,
			InputTokens: i64(2000), OutputTokens: i64(1000), TotalTokens: i64(3000),
			InputIncludesCached: bptr(true), OutputIncludesReasoning: bptr(true),
			Provider: "eu-prov", Model: "m-eur", BillingMode: "api_metered",
		},
		{
			DispatchID: "sub-1", TaskID: "t3", Executor: "codex", Known: true,
			InputTokens: i64(500), OutputTokens: i64(100), TotalTokens: i64(600),
			InputIncludesCached: bptr(true), OutputIncludesReasoning: bptr(true),
			Provider: "openai", Model: "m-usd", BillingMode: "subscription",
		},
		{
			DispatchID: "loc-1", TaskID: "t4", Executor: "hermes", Known: true,
			InputTokens: i64(500), OutputTokens: i64(100), TotalTokens: i64(600),
			InputIncludesCached: bptr(true), OutputIncludesReasoning: bptr(true),
			Provider: "ollama", Model: "local-7b", BillingMode: "local",
		},
	}
	card := usage.RateCard{
		Version: "multi-v2",
		Rules: []usage.RateRule{
			{ID: "r-usd", Provider: "openai", Model: "m-usd", RateVersion: "2026-12", Currency: "USD", UnitTokens: 1000, UncachedInput: "0.01", Output: "0.02"},
			{ID: "r-eur", Provider: "eu-prov", Model: "m-eur", RateVersion: "2026-12", Currency: "EUR", UnitTokens: 1000, UncachedInput: "0.005", Output: "0.01"},
		},
	}
	sum := usage.Normalize(records)
	cost, err := usage.EstimateCost(sum, card)
	if err != nil {
		t.Fatal(err)
	}
	if cost.PricedAttempts != 2 || cost.UnpricedAttempts != 2 {
		t.Fatalf("expected 2 priced and 2 unpriced (subscription+local), got %+v", cost)
	}
	if cost.Attempts[2].Reason != "subscription_plan" || cost.Attempts[3].Reason != "local_model" {
		t.Fatalf("unexpected unpriceable reasons: %+v, %+v", cost.Attempts[2], cost.Attempts[3])
	}
	// USD: (1000*0.01 + 500*0.02)/1000 = 0.02; provider reported kept separate as 0.015!
	usd := cost.ByCurrency["USD"]
	if usd.KnownSubtotal != "0.02" || usd.EstimatedTotal != nil || usd.ProviderReportedTotal == nil || *usd.ProviderReportedTotal != "0.015" {
		t.Fatalf("unexpected USD currency summary: %+v", usd)
	}
	// EUR: (2000*0.005 + 1000*0.01)/1000 = 0.02; kept separate from USD!
	eur := cost.ByCurrency["EUR"]
	if eur.KnownSubtotal != "0.02" || eur.EstimatedTotal != nil || eur.IncompleteReason != "unpriced_attempts" {
		t.Fatalf("unexpected EUR currency summary: %+v", eur)
	}
}

func TestRateMatchingSpecificityEffectiveFromAndAmbiguity(t *testing.T) {
	obs := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	att := usage.RawRecord{
		DispatchID: "d-spec", TaskID: "t1", Executor: "pi", ObservedAt: obs, Known: true,
		InputTokens: i64(1000), CachedInputTokens: i64(0), CacheWriteTokens: i64(0), OutputTokens: i64(1000), TotalTokens: i64(2000),
		InputIncludesCached: bptr(true), InputIncludesCacheWrite: bptr(true), OutputIncludesReasoning: bptr(true),
		Provider: "deepseek", Model: "deepseek-flash", BillingMode: "api_metered",
	}

	// Put generic rules FIRST and most specific / latest effective rule LAST to prove order-independence!
	card := usage.RateCard{
		Version: "spec-v1",
		Rules: []usage.RateRule{
			{ID: "exec-only", Executor: "pi", RateVersion: "v0", Currency: "USD", UnitTokens: 1000, UncachedInput: "9", Output: "9"},
			{ID: "prov-exec-mismatch", Provider: "openai", Executor: "pi", RateVersion: "v0", Currency: "USD", UnitTokens: 1000, UncachedInput: "8", Output: "8"},
			{ID: "model-only", Model: "deepseek-flash", RateVersion: "v1", EffectiveFrom: "2026-01-01", Currency: "USD", UnitTokens: 1000, UncachedInput: "5", Output: "5"},
			{ID: "prov-model-old", Provider: "deepseek", Model: "deepseek-flash", RateVersion: "v1", EffectiveFrom: "2026-01-01", Currency: "USD", UnitTokens: 1000, UncachedInput: "4", Output: "4"},
			{ID: "prov-model-future", Provider: "deepseek", Model: "deepseek-flash", RateVersion: "v3", EffectiveFrom: "2026-12-01", Currency: "USD", UnitTokens: 1000, UncachedInput: "1", Output: "1"},
			{ID: "prov-model-current", Provider: "deepseek", Model: "deepseek-flash", RateVersion: "v2", EffectiveFrom: "2026-06-01", Currency: "USD", UnitTokens: 1000, UncachedInput: "2", Output: "3"},
		},
	}
	sum := usage.Normalize([]usage.RawRecord{att})
	cost, err := usage.EstimateCost(sum, card)
	if err != nil {
		t.Fatal(err)
	}
	if cost.Completeness != "complete_executor_only" || cost.PricedAttempts != 1 {
		t.Fatalf("expected complete_executor_only with 1 priced, got %+v", cost)
	}
	if cost.Attempts[0].RateSnapshot == nil || cost.Attempts[0].RateSnapshot.RuleID != "prov-model-current" {
		t.Fatalf("expected prov-model-current (latest effective <= obs, highest specificity), got %+v", cost.Attempts[0])
	}
	if *cost.ByCurrency["USD"].EstimatedTotal != "5" {
		t.Fatalf("expected exact 5 USD (2+3), got %+v", cost.ByCurrency["USD"])
	}

	// Future-only rules -> no_effective_rate
	futureCard := usage.RateCard{
		Version: "future",
		Rules: []usage.RateRule{{
			ID: "future-only", Provider: "deepseek", Model: "deepseek-flash", EffectiveFrom: "2026-09-01",
			Currency: "USD", UnitTokens: 1000, UncachedInput: "1", Output: "1",
		}},
	}
	fcost, err := usage.EstimateCost(sum, futureCard)
	if err != nil {
		t.Fatal(err)
	}
	if fcost.Completeness != "unpriced" || fcost.Attempts[0].Reason != "no_effective_rate" {
		t.Fatalf("expected no_effective_rate, got %+v", fcost)
	}

	// Identical specificity + identical effective_from tie -> ambiguous_rate_rule
	tieCard := usage.RateCard{
		Version: "tie",
		Rules: []usage.RateRule{
			{ID: "tie-a", Provider: "deepseek", Model: "deepseek-flash", EffectiveFrom: "2026-06-01", Currency: "USD", UnitTokens: 1000, UncachedInput: "1", Output: "1"},
			{ID: "tie-b", Provider: "deepseek", Model: "deepseek-flash", EffectiveFrom: "2026-06-01", Currency: "USD", UnitTokens: 1000, UncachedInput: "2", Output: "2"},
		},
	}
	tcost, err := usage.EstimateCost(sum, tieCard)
	if err != nil {
		t.Fatal(err)
	}
	if tcost.Attempts[0].Reason != "ambiguous_rate_rule" {
		t.Fatalf("expected ambiguous_rate_rule on tie, got %+v", tcost.Attempts[0])
	}

	// Invalid effective_from rejected by validateRateCard
	badCard := usage.RateCard{
		Version: "bad",
		Rules:   []usage.RateRule{{ID: "bad", Model: "m", EffectiveFrom: "not-a-date", Currency: "USD", UnitTokens: 1000, UncachedInput: "1", Output: "1"}},
	}
	if _, err := usage.EstimateCost(sum, badCard); err == nil {
		t.Fatal("expected invalid effective_from to fail validation")
	}
}

func TestBillingModeAndUnknownUsageHandling(t *testing.T) {
	obs := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	mk := func(id, mode string) usage.RawRecord {
		return usage.RawRecord{
			DispatchID: id, TaskID: "t", Executor: "codex", ObservedAt: obs, Known: true,
			InputTokens: i64(1000), CachedInputTokens: i64(0), OutputTokens: i64(500), TotalTokens: i64(1500),
			InputIncludesCached: bptr(true), OutputIncludesReasoning: bptr(true),
			Provider: "openai", Model: "m1", BillingMode: mode,
		}
	}
	card := usage.RateCard{
		Version: "bm-v1",
		Rules: []usage.RateRule{{
			ID: "batch-only", Provider: "openai", Model: "m1", BillingMode: "batch",
			Currency: "USD", UnitTokens: 1000, UncachedInput: "1", CachedInput: "0.2", Output: "2",
		}},
	}
	records := []usage.RawRecord{
		mk("r-free", "free"),
		mk("r-inc", "included"),
		mk("r-flat", "enterprise_flat"),
		mk("r-unk", "unknown"),
		mk("r-mismatch", "api_metered"),
		mk("r-batch", "batch"),
		// Unknown cached_input when rule prices cached_input differently from uncached_input -> refuse to guess!
		{
			DispatchID: "r-unk-cache", TaskID: "t", Executor: "codex", ObservedAt: obs, Known: true,
			InputTokens: i64(1000), CachedInputTokens: nil, OutputTokens: i64(500), TotalTokens: i64(1500),
			InputIncludesCached: bptr(true), OutputIncludesReasoning: bptr(true),
			Provider: "openai", Model: "m1", BillingMode: "batch",
		},
		// Empty "known: true" receipt with nil tokens -> demoted to unknown!
		{
			DispatchID: "r-empty-known", TaskID: "t", Executor: "codex", ObservedAt: obs, Known: true,
			Provider: "openai", Model: "m1", BillingMode: "batch",
		},
	}
	sum := usage.Normalize(records)
	if sum.Attempts[7].Known || sum.Attempts[7].UnknownReason != "missing_token_fields" {
		t.Fatalf("empty known receipt should be demoted to unknown: %+v", sum.Attempts[7])
	}
	cost, err := usage.EstimateCost(sum, card)
	if err != nil {
		t.Fatal(err)
	}
	wantReasons := map[string]string{
		"r-free":        "free_tier",
		"r-inc":         "included_plan",
		"r-flat":        "flat_rate_plan",
		"r-unk":         "unknown_billing_mode",
		"r-mismatch":    "billing_mode_mismatch",
		"r-batch":       "",
		"r-unk-cache":   "unknown_cached_input_usage",
		"r-empty-known": "unknown_usage",
	}
	for _, a := range cost.Attempts {
		if a.Reason != wantReasons[a.DispatchID] {
			t.Errorf("%s: got reason %q, want %q", a.DispatchID, a.Reason, wantReasons[a.DispatchID])
		}
	}
	if cost.PricedAttempts != 1 || cost.UnpricedAttempts != 7 || cost.UnknownUsageAttempts != 1 || cost.Completeness != "partial" {
		t.Fatalf("unexpected cost summary counts: %+v", cost)
	}
	usd := cost.ByCurrency["USD"]
	if usd.EstimatedTotal != nil || usd.IncompleteReason != "unpriced_attempts" || usd.KnownSubtotal != "2" {
		t.Fatalf("unexpected USD summary: %+v", usd)
	}
}

func TestSeparateRequestScopes(t *testing.T) {
	s := usage.Normalize([]usage.RawRecord{
		{DispatchID: "a", Executor: "pi", Scope: "per_call", ProviderRequestScope: "model_turns", ProviderRequests: new(int64(53))},
		{DispatchID: "b", Executor: "hermes", Scope: "per_call", ProviderRequestScope: "provider_requests", ProviderRequests: new(int64(9))},
		{DispatchID: "c", Executor: "codex", Scope: "per_call"},
	})
	if s.RunTotal.ModelTurns.KnownSubtotal != 53 || s.RunTotal.ProviderRequests.KnownSubtotal != 9 || s.RunTotal.ModelTurns.UnknownCount != 2 || s.RunTotal.ProviderRequests.TotalKnown != nil {
		t.Fatalf("%+v", s.RunTotal)
	}
}
