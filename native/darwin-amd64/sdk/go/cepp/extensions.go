package cepp

import (
	"encoding/json"
	"encoding/json/jsontext"
	"slices"
	"strings"
)

const MaxRawUsageBytes = 4096

// DescribeCapabilitiesParams carries local selection inputs for optional
// capability metadata negotiation (never initiates a model call).
type DescribeCapabilitiesParams struct {
	Config     json.RawMessage `json:"config"`
	CLIVersion string          `json:"cli_version"`
	AuthMode   AuthMode        `json:"auth_mode"`
}

func (p DescribeCapabilitiesParams) Validate() error {
	raw := jsontext.Value(p.Config)
	if _, err := ParseSemVer(p.CLIVersion); err != nil || len(p.CLIVersion) > 256 || !p.AuthMode.Valid() || raw.Kind() != '{' || !raw.IsValid() {
		return ErrInvalidBody
	}
	return nil
}

// UsageCapabilities declares which metering signals the plugin can report.
type UsageCapabilities struct {
	ExtendedUsageMethod      bool   `json:"extended_usage_method"`
	Source                   string `json:"source,omitzero"` // native_event, structured_receipt, session_log, unknown
	Scope                    string `json:"scope,omitzero"`  // per_call, session_cumulative, unknown
	InputIncludesCached      *bool  `json:"input_includes_cached,omitzero"`
	InputIncludesCacheWrite  *bool  `json:"input_includes_cache_write,omitzero"`
	OutputIncludesReasoning  *bool  `json:"output_includes_reasoning,omitzero"`
	SupportsCachedInput      bool   `json:"supports_cached_input"`
	SupportsCacheWrite       bool   `json:"supports_cache_write"`
	SupportsReasoningTokens  bool   `json:"supports_reasoning_tokens"`
	SupportsProviderRequests bool   `json:"supports_provider_requests"`
}

// DescribeCapabilitiesResult is the optional capabilities/describe response.
type DescribeCapabilitiesResult struct {
	MCPTransports []string           `json:"mcp_transports,omitzero"`
	Usage         *UsageCapabilities `json:"usage,omitzero"`
	Notes         []string           `json:"notes,omitzero"`
}

func (r DescribeCapabilitiesResult) Validate() error {
	if len(r.MCPTransports) > 16 || len(r.Notes) > 32 {
		return ErrInvalidBody
	}
	seen := make(map[string]bool, len(r.MCPTransports))
	for _, t := range r.MCPTransports {
		if (t != "stdio" && t != "http") || seen[t] {
			return ErrInvalidBody
		}
		seen[t] = true
	}
	if r.Usage != nil {
		if !validUsageSource(r.Usage.Source) || !validUsageScope(r.Usage.Scope) {
			return ErrInvalidBody
		}
	}
	return nil
}

// UsageDetailParams binds an optional usage/detail RPC to a single completed
// execute/run step and its reported base Usage counters.
type UsageDetailParams struct {
	StepID          string `json:"step_id"`
	StepArtifactDir string `json:"step_artifact_dir"`
	BaseUsage       Usage  `json:"base_usage"`
}

func (p UsageDetailParams) Validate() error {
	if strings.TrimSpace(p.StepID) == "" || strings.TrimSpace(p.StepArtifactDir) == "" {
		return ErrInvalidBody
	}
	return nil
}

// UsageDetailResult returns step-bound extended usage facts and provenance
// without altering the strict cepp/v2 ExecuteRunResult wire schema.
type UsageDetailResult struct {
	StepID                   string          `json:"step_id"`
	BaseUsage                Usage           `json:"base_usage"`
	InputIncludesCached      *bool           `json:"input_includes_cached,omitzero"`
	InputIncludesCacheWrite  *bool           `json:"input_includes_cache_write,omitzero"`
	OutputIncludesReasoning  *bool           `json:"output_includes_reasoning,omitzero"`
	CachedInputTokens        *int64          `json:"cached_input_tokens,omitzero"`
	CacheWriteTokens         *int64          `json:"cache_write_tokens,omitzero"`
	ReasoningTokens          *int64          `json:"reasoning_tokens,omitzero"`
	ProviderRequests         *int64          `json:"provider_requests,omitzero"`
	ProviderRequestScope     string          `json:"provider_request_scope,omitzero"`
	Source                   string          `json:"source"`
	Scope                    string          `json:"scope"`
	SessionID                string          `json:"session_id,omitzero"`
	Provider                 string          `json:"provider,omitzero"`
	Model                    string          `json:"model,omitzero"`
	BillingMode              string          `json:"billing_mode,omitzero"`
	ProviderReportedCost     string          `json:"provider_reported_cost,omitzero"`
	ProviderReportedCurrency string          `json:"provider_reported_currency,omitzero"`
	RawUsage                 json.RawMessage `json:"raw_usage,omitzero"`
}

func (r UsageDetailResult) Validate() error {
	if strings.TrimSpace(r.StepID) == "" {
		return ErrInvalidBody
	}
	if !validUsageSource(r.Source) || !validUsageScope(r.Scope) {
		return ErrInvalidBody
	}
	if r.ProviderRequestScope != "" && !slices.Contains([]string{"model_turns", "provider_requests", "retries_included", "unknown"}, r.ProviderRequestScope) {
		return ErrInvalidBody
	}
	if r.BillingMode != "" && !slices.Contains([]string{"api_metered", "subscription", "local", "unknown"}, r.BillingMode) {
		return ErrInvalidBody
	}
	for _, ptr := range []*int64{r.CachedInputTokens, r.CacheWriteTokens, r.ReasoningTokens, r.ProviderRequests} {
		if ptr != nil && *ptr < 0 {
			return ErrInvalidBody
		}
	}
	if len(r.RawUsage) > 0 {
		if len(r.RawUsage) > MaxRawUsageBytes || jsontext.Value(r.RawUsage).Kind() != '{' || !jsontext.Value(r.RawUsage).IsValid() {
			return ErrInvalidBody
		}
	}
	return nil
}

func validUsageSource(s string) bool {
	return s == "" || slices.Contains([]string{"native_event", "structured_receipt", "session_log", "unknown"}, s)
}

func validUsageScope(s string) bool {
	return s == "" || slices.Contains([]string{"per_call", "session_cumulative", "unknown"}, s)
}
