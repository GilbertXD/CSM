package usage

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"
)

// RateRule defines exact decimal token pricing for a provider/model or executor.
type RateRule struct {
	ID              string `json:"id"`
	Provider        string `json:"provider,omitempty"`
	Model           string `json:"model,omitempty"`
	Executor        string `json:"executor,omitempty"` // optional fallback when matching executor-level synthetic rate tables
	BillingMode     string `json:"billing_mode,omitempty"`
	RateVersion     string `json:"rate_version"`
	EffectiveFrom   string `json:"effective_from,omitempty"`
	Currency        string `json:"currency"`
	UnitTokens      int64  `json:"unit_tokens"` // e.g., 1000 or 1000000
	UncachedInput   string `json:"uncached_input"`
	CachedInput     string `json:"cached_input,omitempty"`
	CacheWrite      string `json:"cache_write,omitempty"`
	Output          string `json:"output"`
	ReasoningOutput string `json:"reasoning_output,omitempty"`
}

// RateCard is a versioned collection of pricing rules.
type RateCard struct {
	Version string     `json:"version"`
	Rules   []RateRule `json:"rules"`
}

// RateSnapshot pins the exact pricing basis applied to an attempt.
type RateSnapshot struct {
	RuleID          string `json:"rule_id"`
	RateVersion     string `json:"rate_version"`
	EffectiveFrom   string `json:"effective_from,omitempty"`
	BillingMode     string `json:"billing_mode,omitempty"`
	Currency        string `json:"currency"`
	UnitTokens      int64  `json:"unit_tokens"`
	UncachedInput   string `json:"uncached_input"`
	CachedInput     string `json:"cached_input,omitempty"`
	CacheWrite      string `json:"cache_write,omitempty"`
	Output          string `json:"output"`
	ReasoningOutput string `json:"reasoning_output,omitempty"`
}

// AttemptCost records the pricing result (or explicit unpriceable reason) for
// one normalized attempt. Provider-reported costs stay strictly separate.
type AttemptCost struct {
	DispatchID               string        `json:"dispatch_id"`
	TaskID                   string        `json:"task_id,omitempty"`
	Executor                 string        `json:"executor"`
	Provider                 string        `json:"provider,omitempty"`
	Model                    string        `json:"model,omitempty"`
	BillingMode              string        `json:"billing_mode,omitempty"`
	Currency                 string        `json:"currency,omitempty"`
	Estimate                 *string       `json:"estimate"` // nil when unpriceable
	PartialComponents        []string      `json:"partial_components,omitempty"`
	Reason                   string        `json:"reason,omitempty"`
	RateSnapshot             *RateSnapshot `json:"rate_snapshot,omitempty"`
	ProviderReportedCost     string        `json:"provider_reported_cost,omitempty"`
	ProviderReportedCurrency string        `json:"provider_reported_currency,omitempty"`
}

// CurrencyCostSummary aggregates exact decimal costs for a single currency.
// EstimatedTotal is nil whenever any attempt in the scope could not be priced
// or has unknown priced components.
type CurrencyCostSummary struct {
	Currency              string  `json:"currency"`
	PricedAttempts        int     `json:"priced_attempts"`
	KnownSubtotal         string  `json:"known_subtotal"`
	EstimatedTotal        *string `json:"estimated_total"` // nil if incomplete or missing priced components
	IncompleteReason      string  `json:"incomplete_reason,omitempty"`
	ProviderReportedTotal *string `json:"provider_reported_total,omitempty"`
}

// CostReport is the multi-currency, audit-traceable cost evaluation over a Summary.
type CostReport struct {
	RateCardVersion      string                                    `json:"rate_card_version"`
	Completeness         string                                    `json:"completeness"` // none, complete_executor_only, partial, unpriced
	ExecutorCoverage     string                                    `json:"executor_coverage"`
	WorkflowCoverage     string                                    `json:"workflow_coverage"`
	TotalAttempts        int                                       `json:"total_attempts"`
	PricedAttempts       int                                       `json:"priced_attempts"`
	PartialAttempts      int                                       `json:"partial_attempts,omitempty"`
	UnpricedAttempts     int                                       `json:"unpriced_attempts"`
	UnknownUsageAttempts int                                       `json:"unknown_usage_attempts,omitempty"`
	ByCurrency           map[string]CurrencyCostSummary            `json:"by_currency"`
	ByTask               map[string]map[string]CurrencyCostSummary `json:"by_task"`
	ByExecutor           map[string]map[string]CurrencyCostSummary `json:"by_executor"`
	Attempts             []AttemptCost                             `json:"attempts"`
	Note                 string                                    `json:"note"`
}

// EstimateCost computes exact decimal costs over a normalized Summary using
// fixed-point rational arithmetic. Never mixes currencies, never invents totals
// for incomplete/subscription/local/free runs, enforces effective_from and
// billing_mode deterministically, and preserves provider-reported costs separately.
func EstimateCost(summary Summary, card RateCard) (CostReport, error) {
	if err := validateRateCard(card); err != nil {
		return CostReport{}, err
	}
	report := CostReport{
		RateCardVersion:  card.Version,
		ExecutorCoverage: ScopeExecutorOnly,
		WorkflowCoverage: "partial_external_host_excluded",
		TotalAttempts:    len(summary.Attempts),
		ByCurrency:       map[string]CurrencyCostSummary{},
		ByTask:           map[string]map[string]CurrencyCostSummary{},
		ByExecutor:       map[string]map[string]CurrencyCostSummary{},
		Attempts:         make([]AttemptCost, 0, len(summary.Attempts)),
		Note:             WorkflowCoverageNote,
	}

	type accum struct {
		subtotal         *big.Rat
		priced           int
		hasPartial       bool
		providerReported *big.Rat
		hasProvider      bool
	}
	ensure := func(m map[string]*accum, cur string) *accum {
		a, ok := m[cur]
		if !ok {
			a = &accum{subtotal: new(big.Rat), providerReported: new(big.Rat)}
			m[cur] = a
		}
		return a
	}

	runAcc := map[string]*accum{}
	taskAcc := map[string]map[string]*accum{}
	taskUnpriced := map[string]int{}
	execAcc := map[string]map[string]*accum{}
	execUnpriced := map[string]int{}

	for _, att := range summary.Attempts {
		taskKey := att.TaskID
		if taskKey == "" {
			taskKey = "default"
		}
		execKey := att.Executor
		if execKey == "" {
			execKey = "unknown"
		}
		if !att.Known || att.Inconsistent {
			report.UnknownUsageAttempts++
		}
		item := AttemptCost{
			DispatchID:               att.DispatchID,
			TaskID:                   att.TaskID,
			Executor:                 att.Executor,
			Provider:                 att.Provider,
			Model:                    att.Model,
			BillingMode:              att.BillingMode,
			ProviderReportedCost:     att.ProviderReportedCost,
			ProviderReportedCurrency: att.ProviderReportedCurrency,
		}
		if att.ProviderReportedCost != "" && att.ProviderReportedCurrency != "" {
			if pr, err := parseDecimal(att.ProviderReportedCost); err == nil {
				ra := ensure(runAcc, att.ProviderReportedCurrency)
				ra.providerReported.Add(ra.providerReported, pr)
				ra.hasProvider = true
			}
		}

		amount, rule, partialComps, reason := priceAttempt(att, card)
		if reason != "" {
			item.Reason = reason
			report.UnpricedAttempts++
			taskUnpriced[taskKey]++
			execUnpriced[execKey]++
			report.Attempts = append(report.Attempts, item)
			continue
		}

		formatted := formatDecimal(amount)
		item.Currency = rule.Currency
		item.Estimate = &formatted
		if att.Partial {
			partialComps = append(partialComps, "incomplete_dispatch")
		}
		item.PartialComponents = partialComps
		partial := len(partialComps) > 0
		if partial {
			report.PartialAttempts++
		}
		item.RateSnapshot = &RateSnapshot{
			RuleID:          rule.ID,
			RateVersion:     rule.RateVersion,
			EffectiveFrom:   rule.EffectiveFrom,
			BillingMode:     rule.BillingMode,
			Currency:        rule.Currency,
			UnitTokens:      rule.UnitTokens,
			UncachedInput:   rule.UncachedInput,
			CachedInput:     rule.CachedInput,
			CacheWrite:      rule.CacheWrite,
			Output:          rule.Output,
			ReasoningOutput: rule.ReasoningOutput,
		}
		report.PricedAttempts++
		report.Attempts = append(report.Attempts, item)

		ra := ensure(runAcc, rule.Currency)
		ra.subtotal.Add(ra.subtotal, amount)
		ra.priced++
		if partial {
			ra.hasPartial = true
		}

		if taskAcc[taskKey] == nil {
			taskAcc[taskKey] = map[string]*accum{}
		}
		ta := ensure(taskAcc[taskKey], rule.Currency)
		ta.subtotal.Add(ta.subtotal, amount)
		ta.priced++
		if partial {
			ta.hasPartial = true
		}

		if execAcc[execKey] == nil {
			execAcc[execKey] = map[string]*accum{}
		}
		ea := ensure(execAcc[execKey], rule.Currency)
		ea.subtotal.Add(ea.subtotal, amount)
		ea.priced++
		if partial {
			ea.hasPartial = true
		}
	}

	buildCurrencies := func(m map[string]*accum, unpriced int, totalInScope int) map[string]CurrencyCostSummary {
		out := make(map[string]CurrencyCostSummary, len(m))
		for cur, a := range m {
			cs := CurrencyCostSummary{
				Currency:       cur,
				PricedAttempts: a.priced,
				KnownSubtotal:  formatDecimal(a.subtotal),
			}
			// EstimatedTotal is only populated when EVERY attempt in this scope
			// is completely priced (no unpriced attempts, no unknown priced
			// components) AND belongs to this single currency.
			if unpriced == 0 && !a.hasPartial && totalInScope > 0 && a.priced == totalInScope && len(m) == 1 {
				tot := cs.KnownSubtotal
				cs.EstimatedTotal = &tot
			} else {
				switch {
				case unpriced > 0 && a.hasPartial:
					cs.IncompleteReason = "unpriced_attempts_and_unknown_priced_components"
				case unpriced > 0:
					cs.IncompleteReason = "unpriced_attempts"
				case a.hasPartial:
					cs.IncompleteReason = "unknown_priced_components"
				case len(m) > 1:
					cs.IncompleteReason = "multi_currency_scope"
				default:
					cs.IncompleteReason = "incomplete_scope"
				}
			}
			if a.hasProvider {
				pt := formatDecimal(a.providerReported)
				cs.ProviderReportedTotal = &pt
			}
			out[cur] = cs
		}
		return out
	}

	report.ByCurrency = buildCurrencies(runAcc, report.UnpricedAttempts, report.TotalAttempts)
	for taskKey, m := range taskAcc {
		report.ByTask[taskKey] = buildCurrencies(m, taskUnpriced[taskKey], summary.ByTask[taskKey].TotalAttempts)
	}
	for execKey, m := range execAcc {
		report.ByExecutor[execKey] = buildCurrencies(m, execUnpriced[execKey], summary.ByExecutor[execKey].TotalAttempts)
	}

	switch {
	case report.TotalAttempts == 0:
		report.Completeness = "none"
	case report.PricedAttempts == 0:
		report.Completeness = "unpriced"
	case report.UnpricedAttempts > 0 || report.PartialAttempts > 0:
		report.Completeness = "partial"
	default:
		report.Completeness = "complete_executor_only"
	}
	return report, nil
}

func normalizeBillingMode(mode string) string {
	return strings.ToLower(strings.TrimSpace(mode))
}

func nonMeteredBillingReason(mode string) string {
	switch normalizeBillingMode(mode) {
	case "subscription":
		return "subscription_plan"
	case "local":
		return "local_model"
	case "free":
		return "free_tier"
	case "included":
		return "included_plan"
	case "enterprise_flat", "flat_rate":
		return "flat_rate_plan"
	case "unknown":
		return "unknown_billing_mode"
	default:
		return ""
	}
}

func priceAttempt(att NormalizedAttempt, card RateCard) (*big.Rat, RateRule, []string, string) {
	if att.Inconsistent {
		return nil, RateRule{}, nil, "inconsistent_usage"
	}
	if !att.Known {
		return nil, RateRule{}, nil, "unknown_usage"
	}
	if reason := nonMeteredBillingReason(att.BillingMode); reason != "" {
		return nil, RateRule{}, nil, reason
	}
	if att.InputTokens == nil || att.OutputTokens == nil {
		return nil, RateRule{}, nil, "missing_token_fields"
	}
	if att.UncachedInputTokens == nil {
		return nil, RateRule{}, nil, "ambiguous_cache_accounting"
	}
	if att.ReasoningTokens != nil && *att.ReasoningTokens > 0 && att.OutputIncludesReasoning == nil {
		return nil, RateRule{}, nil, "ambiguous_reasoning_accounting"
	}

	rule, matchReason := matchRateRule(att, card.Rules)
	if matchReason != "" {
		return nil, RateRule{}, nil, matchReason
	}

	uncachedRate, _ := parseDecimal(rule.UncachedInput)
	outputRate, _ := parseDecimal(rule.Output)
	unit := new(big.Rat).SetInt64(rule.UnitTokens)

	// If cached input is priced differently from uncached input, and cached_input
	// tokens are unknown while input_tokens > 0 and input may include cached tokens,
	// treating all input as uncached would overstate cost. Refuse to guess!
	if rule.CachedInput != "" && att.CachedInputTokens == nil && *att.InputTokens > 0 && (att.InputIncludesCached == nil || *att.InputIncludesCached) {
		if cachedRate, err := parseDecimal(rule.CachedInput); err == nil && cachedRate.Cmp(uncachedRate) != 0 {
			return nil, RateRule{}, nil, "unknown_cached_input_usage"
		}
	}

	var partial []string
	if rule.CacheWrite != "" && att.CacheWriteTokens == nil {
		if r, err := parseDecimal(rule.CacheWrite); err == nil && r.Sign() > 0 {
			partial = append(partial, "cache_write_unknown")
		}
	}
	if rule.ReasoningOutput != "" && att.ReasoningTokens == nil && *att.OutputTokens > 0 {
		if rRate, err := parseDecimal(rule.ReasoningOutput); err == nil && rRate.Cmp(outputRate) != 0 {
			partial = append(partial, "reasoning_tokens_unknown")
		}
	}

	total := new(big.Rat)
	// uncached_input * uncachedRate
	total.Add(total, mulIntRat(*att.UncachedInputTokens, uncachedRate))
	// cached_input * cachedRate
	if att.CachedInputTokens != nil && *att.CachedInputTokens > 0 {
		if rule.CachedInput == "" {
			return nil, RateRule{}, nil, "missing_cached_input_rate"
		}
		r, _ := parseDecimal(rule.CachedInput)
		total.Add(total, mulIntRat(*att.CachedInputTokens, r))
	}
	// cache_write * cacheWriteRate
	if att.CacheWriteTokens != nil && *att.CacheWriteTokens > 0 {
		if rule.CacheWrite == "" {
			return nil, RateRule{}, nil, "missing_cache_write_rate"
		}
		r, _ := parseDecimal(rule.CacheWrite)
		total.Add(total, mulIntRat(*att.CacheWriteTokens, r))
	}
	// output tokens: if reasoning is separate (OutputIncludesReasoning == false),
	// add reasoning separately; if OutputIncludesReasoning == true and a distinct
	// reasoning_output rate is provided, split non-reasoning output vs reasoning!
	if att.ReasoningTokens != nil && *att.ReasoningTokens > 0 && att.OutputIncludesReasoning != nil && !*att.OutputIncludesReasoning {
		total.Add(total, mulIntRat(*att.OutputTokens, outputRate))
		rRate := outputRate
		if rule.ReasoningOutput != "" {
			rRate, _ = parseDecimal(rule.ReasoningOutput)
		}
		total.Add(total, mulIntRat(*att.ReasoningTokens, rRate))
	} else if att.ReasoningTokens != nil && *att.ReasoningTokens > 0 && att.OutputIncludesReasoning != nil && *att.OutputIncludesReasoning && rule.ReasoningOutput != "" {
		rRate, _ := parseDecimal(rule.ReasoningOutput)
		nonReasoning := *att.OutputTokens - *att.ReasoningTokens
		total.Add(total, mulIntRat(nonReasoning, outputRate))
		total.Add(total, mulIntRat(*att.ReasoningTokens, rRate))
	} else {
		total.Add(total, mulIntRat(*att.OutputTokens, outputRate))
	}

	total.Quo(total, unit)
	return total, rule, partial, ""
}

type scoredRule struct {
	rule        RateRule
	score       int
	hasEff      bool
	effectiveAt time.Time
}

func matchRateRule(att NormalizedAttempt, rules []RateRule) (RateRule, string) {
	attProv := strings.ToLower(strings.TrimSpace(att.Provider))
	attModel := strings.TrimSpace(att.Model)
	attExec := strings.ToLower(strings.TrimSpace(att.Executor))
	attBilling := normalizeBillingMode(att.BillingMode)

	observedAt := att.ObservedAt
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	} else {
		observedAt = observedAt.UTC()
	}

	var candidates []scoredRule
	var hadFutureOnly bool
	var hadBillingMismatch bool

	for _, r := range rules {
		rProv := strings.ToLower(strings.TrimSpace(r.Provider))
		rModel := strings.TrimSpace(r.Model)
		rExec := strings.ToLower(strings.TrimSpace(r.Executor))
		rBilling := normalizeBillingMode(r.BillingMode)

		if rModel == "" && rProv == "" && rExec == "" {
			continue
		}
		if rModel != "" && rModel != attModel {
			continue
		}
		if rProv != "" && rProv != attProv {
			continue
		}
		if rExec != "" && rExec != attExec {
			continue
		}
		if rBilling != "" && rBilling != attBilling {
			hadBillingMismatch = true
			continue
		}

		effTime, hasEff, err := parseEffectiveFrom(r.EffectiveFrom)
		if err != nil {
			continue
		}
		if hasEff && effTime.After(observedAt) {
			hadFutureOnly = true
			continue
		}

		score := 0
		if rModel != "" {
			score += 8
		}
		if rProv != "" {
			score += 4
		}
		if rExec != "" {
			score += 2
		}
		if rBilling != "" {
			score += 1
		}
		candidates = append(candidates, scoredRule{
			rule:        r,
			score:       score,
			hasEff:      hasEff,
			effectiveAt: effTime,
		})
	}

	if len(candidates) == 0 {
		if hadFutureOnly {
			return RateRule{}, "no_effective_rate"
		}
		if hadBillingMismatch {
			return RateRule{}, "billing_mode_mismatch"
		}
		if attModel == "" && slices.ContainsFunc(rules, func(r RateRule) bool { return strings.TrimSpace(r.Model) != "" }) {
			return RateRule{}, "missing_model_identity"
		}
		return RateRule{}, "missing_rate"
	}

	// Deterministic selection:
	// 1. Highest specificity score wins.
	// 2. Within highest specificity, dated rules beat undated rules, and latest
	//    effective_from <= observedAt wins.
	// 3. Ties on identical specificity AND identical effective_from fail closed
	//    with "ambiguous_rate_rule".
	best := candidates[0]
	tied := false
	for _, c := range candidates[1:] {
		cmp := compareScoredRule(c, best)
		if cmp > 0 {
			best = c
			tied = false
		} else if cmp == 0 {
			tied = true
		}
	}
	if tied {
		return RateRule{}, "ambiguous_rate_rule"
	}
	return best.rule, ""
}

func compareScoredRule(a, b scoredRule) int {
	if a.score != b.score {
		if a.score > b.score {
			return 1
		}
		return -1
	}
	if a.hasEff != b.hasEff {
		if a.hasEff {
			return 1
		}
		return -1
	}
	if a.hasEff && b.hasEff {
		if a.effectiveAt.After(b.effectiveAt) {
			return 1
		}
		if a.effectiveAt.Before(b.effectiveAt) {
			return -1
		}
	}
	return 0
}

func parseEffectiveFrom(s string) (time.Time, bool, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), true, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true, nil
	}
	return time.Time{}, false, fmt.Errorf("invalid effective_from %q (expected YYYY-MM-DD or RFC3339)", s)
}

func validateRateCard(card RateCard) error {
	for i, r := range card.Rules {
		if strings.TrimSpace(r.Model) == "" && strings.TrimSpace(r.Provider) == "" && strings.TrimSpace(r.Executor) == "" {
			return fmt.Errorf("rate rule %d must specify at least one of model, provider, or executor", i)
		}
		if strings.TrimSpace(r.Currency) == "" {
			return fmt.Errorf("rate rule %d missing currency", i)
		}
		if r.UnitTokens <= 0 {
			return fmt.Errorf("rate rule %d unit_tokens must be positive", i)
		}
		if _, _, err := parseEffectiveFrom(r.EffectiveFrom); err != nil {
			return fmt.Errorf("rate rule %d: %w", i, err)
		}
		if strings.TrimSpace(r.UncachedInput) == "" || strings.TrimSpace(r.Output) == "" {
			return fmt.Errorf("rate rule %d requires uncached_input and output rates", i)
		}
		for _, field := range []string{r.UncachedInput, r.CachedInput, r.CacheWrite, r.Output, r.ReasoningOutput} {
			if field == "" {
				continue
			}
			val, err := parseDecimal(field)
			if err != nil || val.Sign() < 0 {
				return fmt.Errorf("rate rule %d has invalid nonnegative decimal %q", i, field)
			}
		}
	}
	return nil
}

// big.Rat also accepts fractions and non-decimal bases. Keep numeric
// exponents bounded before expanding them into a rational.
var decimalPattern = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]{1,3})?$`)

func parseDecimal(s string) (*big.Rat, error) {
	s = strings.TrimSpace(s)
	if !decimalPattern.MatchString(s) {
		return nil, errors.New("expected a decimal number")
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("invalid decimal %q", s)
	}
	return r, nil
}

func mulIntRat(n int64, r *big.Rat) *big.Rat {
	return new(big.Rat).Mul(new(big.Rat).SetInt64(n), r)
}

func formatDecimal(r *big.Rat) string {
	// Format exact rational decimal up to 12 decimal places, trimming trailing zeros.
	s := r.FloatString(12)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	if s == "-0" || s == "" {
		return "0"
	}
	return s
}
