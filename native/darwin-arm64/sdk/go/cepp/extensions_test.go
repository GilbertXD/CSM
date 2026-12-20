package cepp

import (
	"encoding/json"
	"testing"
)

func TestStrictExecuteFrameRejectsUnknownUsageFields(t *testing.T) {
	// Compatibility check (Section 6): old cepp/v2 decoders MUST continue rejecting
	// unknown members on ExecuteRunResult rather than relaxing RejectUnknownMembers.
	raw := []byte(`{"known":true,"input_tokens":100,"cached_input_tokens":20,"output_tokens":30,"total_tokens":130,"reasoning_output_tokens":10,"cache_write_tokens":5}`)
	var u Usage
	if err := DecodeObject(raw, &u); err != ErrInvalidBody {
		t.Fatalf("strict cepp/v2 Usage decoder must reject unknown field cache_write_tokens, got %v", err)
	}
}

func TestExtendedUsageAndCapabilitiesValidation(t *testing.T) {
	inc := true
	cw := int64(100)
	pr := int64(2)
	detail := UsageDetailResult{
		StepID:                  "step-001",
		BaseUsage:               Usage{Known: true, InputTokens: 1000, CachedInputTokens: 400, OutputTokens: 200, TotalTokens: 1200, ReasoningOutputTokens: 80},
		InputIncludesCached:     &inc,
		InputIncludesCacheWrite: &inc,
		OutputIncludesReasoning: &inc,
		CacheWriteTokens:        &cw,
		ProviderRequests:        &pr,
		ProviderRequestScope:    "provider_requests",
		Source:                  "native_event",
		Scope:                   "per_call",
		Provider:                "openai",
		Model:                   "gpt-test",
		BillingMode:             "api_metered",
		RawUsage:                json.RawMessage(`{"prompt_tokens":1000,"completion_tokens":200}`),
	}
	if err := detail.Validate(); err != nil {
		t.Fatalf("valid UsageDetailResult failed validation: %v", err)
	}
	// Reject oversized raw_usage.
	oversized := make([]byte, MaxRawUsageBytes+10)
	for i := range oversized {
		oversized[i] = 'a'
	}
	bad := detail
	bad.RawUsage = json.RawMessage(`{"x":"` + string(oversized) + `"}`)
	if err := bad.Validate(); err != ErrInvalidBody {
		t.Fatalf("expected ErrInvalidBody for oversized raw_usage, got %v", err)
	}
	// Reject negative cache_write_tokens.
	neg := int64(-1)
	badNeg := detail
	badNeg.CacheWriteTokens = &neg
	if err := badNeg.Validate(); err != ErrInvalidBody {
		t.Fatalf("expected ErrInvalidBody for negative cache_write_tokens, got %v", err)
	}

	// DescribeCapabilities validation.
	caps := DescribeCapabilitiesResult{
		MCPTransports: []string{"stdio", "http"},
		Usage: &UsageCapabilities{
			ExtendedUsageMethod: true,
			Source:              "native_event",
			Scope:               "per_call",
		},
	}
	if err := caps.Validate(); err != nil {
		t.Fatalf("valid DescribeCapabilitiesResult failed: %v", err)
	}
	badCaps := DescribeCapabilitiesResult{MCPTransports: []string{"grpc"}}
	if err := badCaps.Validate(); err != ErrInvalidBody {
		t.Fatalf("expected invalid transport rejection, got %v", err)
	}
}
