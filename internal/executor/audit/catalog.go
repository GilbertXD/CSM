// Package audit defines CSM's capability catalog, three-layer acceptance
// evaluation, completeness auditing, and task admission checks.
package audit

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const (
	// CatalogVersion identifies the current default capability catalog schema.
	CatalogVersion = "csm-cap-catalog-v1"
	// HostPolicyVersion identifies the host audit evaluation rule version.
	HostPolicyVersion = "csm-audit-policy-v1"
)

// CapabilityStatus is one of the six completeness audit states.
type CapabilityStatus string

const (
	StatusVerified      CapabilityStatus = "VERIFIED"
	StatusUnsupported   CapabilityStatus = "UNSUPPORTED"
	StatusRestricted    CapabilityStatus = "RESTRICTED"
	StatusUnimplemented CapabilityStatus = "UNIMPLEMENTED"
	StatusUnknown       CapabilityStatus = "UNKNOWN"
	StatusFailed        CapabilityStatus = "FAILED"
)

func (s CapabilityStatus) Valid() bool {
	switch s {
	case StatusVerified, StatusUnsupported, StatusRestricted, StatusUnimplemented, StatusUnknown, StatusFailed:
		return true
	}
	return false
}

// NativeSupportState records what the underlying agent CLI natively supports,
// distinct from what the adapter declares or what the host has verified.
type NativeSupportState string

const (
	NativeSupported   NativeSupportState = "supported"
	NativeUnsupported NativeSupportState = "unsupported"
	NativeRestricted  NativeSupportState = "restricted"
	NativeUnknown     NativeSupportState = "unknown"
)

func (n NativeSupportState) Valid() bool {
	switch n {
	case NativeSupported, NativeUnsupported, NativeRestricted, NativeUnknown:
		return true
	}
	return false
}

// Capability IDs in the default catalog (Section 3.2).
const (
	CapCoreExecution        = "core_execution"
	CapIsolationPermissions = "isolation_and_permissions"
	CapModelDiscovery       = "model_discovery"
	CapModelSelection       = "model_selection"
	CapReasoningEffort      = "reasoning_effort"
	CapSystemInstruction    = "system_instruction"
	CapManagedRules         = "managed_rules"
	CapManagedSkills        = "managed_skills"
	CapManagedMCP           = "managed_mcp"
	CapSessionResume        = "session_resume"
	CapInterruptedTurnRecov = "interrupted_turn_recovery"
	CapUsageAccounting      = "usage_accounting"
	CapCostEstimation       = "cost_estimation"
	CapOutputSchema         = "output_schema"
	CapStreamingEvents      = "streaming_events"
	CapPausedLimit          = "paused_limit"
	CapProviderRequestLimit = "provider_request_limit"
)

// CatalogEntry describes one required row in the completeness audit matrix.
type CatalogEntry struct {
	ID                  string   `json:"id"`
	Title               string   `json:"title"`
	Mandatory           bool     `json:"mandatory"`
	Subtypes            []string `json:"subtypes,omitempty"`
	LiveRequiredForReal bool     `json:"live_required_for_real,omitempty"`
	MinimumRequirement  string   `json:"minimum_requirement"`
}

// DefaultCatalog returns the ordered default capability catalog.
func DefaultCatalog() []CatalogEntry {
	return []CatalogEntry{
		{
			ID: CapCoreExecution, Title: "Core execution, cancellation, timeout, error handling", Mandatory: true,
			Subtypes:           []string{"normal_completion", "idle_timeout", "cancel", "abnormal_exit", "process_cleanup", "redaction"},
			MinimumRequirement: "Verify normal completion, idle timeout, cancellation, abnormal exit, subprocess release, and credential redaction.",
		},
		{
			ID: CapIsolationPermissions, Title: "Permission and configuration isolation", Mandatory: true,
			Subtypes:           []string{"personal_config", "credentials", "filesystem", "network", "proxy", "subprocess"},
			MinimumRequirement: "Verify personal config, credential, filesystem, network, proxy, and subprocess boundaries; unguaranteed boundaries must not be marked enforced.",
		},
		{
			ID: CapModelDiscovery, Title: "Model discovery",
			Subtypes:           []string{"local_selectable", "account_available"},
			MinimumRequirement: "Distinguish locally selectable models from account-available models.",
		},
		{
			ID: CapModelSelection, Title: "Model selection",
			Subtypes:           []string{"default_model", "selectable_range", "invalid_rejection"},
			MinimumRequirement: "Verify default, selectable range, fixed model behavior, and invalid model rejection.",
		},
		{
			ID: CapReasoningEffort, Title: "Reasoning effort",
			Subtypes:           []string{"default_effort", "selectable_range", "invalid_rejection"},
			MinimumRequirement: "Verify default, selectable range, per-model effort mapping, and invalid value rejection.",
		},
		{
			ID: CapSystemInstruction, Title: "System instruction", LiveRequiredForReal: true,
			MinimumRequirement: "Verify native channel, priority, conflict handling, and non-loading when unselected; never blend into user prompt.",
		},
		{
			ID: CapManagedRules, Title: "Managed rules", LiveRequiredForReal: true,
			MinimumRequirement: "Verify native channel, priority, conflict handling, and non-loading when unselected.",
		},
		{
			ID: CapManagedSkills, Title: "Managed skills", LiveRequiredForReal: true,
			Subtypes:           []string{"discovery", "body_read", "companion_files", "subset_selection", "conflict_detection", "cross_task_isolation"},
			MinimumRequirement: "Verify directory discovery, body reading, companion files, subset selection, name conflict, and cross-task isolation.",
		},
		{
			ID: CapManagedMCP, Title: "Managed MCP", LiveRequiredForReal: true,
			Subtypes:           []string{"stdio", "http", "credential_forwarding", "subprocess_permissions"},
			MinimumRequirement: "Verify stdio/http transports, credential forwarding, subprocess permissions, positive tool call, and negative unauthorized/residual checks.",
		},
		{
			ID: CapSessionResume, Title: "Native session continuation", LiveRequiredForReal: true,
			MinimumRequirement: "Verify compatibility conditions, continuation effect, invalid session rejection, and cross-task isolation.",
		},
		{
			ID: CapInterruptedTurnRecov, Title: "Interrupted turn recovery",
			MinimumRequirement: "Verify unconfirmed turn recovery separately from workflow recovery and native continuation.",
		},
		{
			ID: CapUsageAccounting, Title: "Token, cache, reasoning, and provider request usage", LiveRequiredForReal: true,
			Subtypes:           []string{"input_output_total", "cached_input", "cache_write", "reasoning_tokens", "provider_requests"},
			MinimumRequirement: "Verify per-field source, accounting scope, multi-call reconciliation, missing/retry/truncation/cumulative handling.",
		},
		{
			ID: CapCostEstimation, Title: "Cost estimation",
			MinimumRequirement: "CSM verifies rate selection, input splitting, coverage, and amount calculation; plugin reports facts and source only.",
		},
		{
			ID: CapOutputSchema, Title: "Structured output schema",
			MinimumRequirement: "Verify schema enforcement and invalid structured output rejection.",
		},
		{
			ID: CapStreamingEvents, Title: "Streaming events",
			MinimumRequirement: "Verify streaming event framing, effective progress, and credential redaction.",
		},
		{
			ID: CapPausedLimit, Title: "Usage/quota limit pause",
			MinimumRequirement: "Verify paused_limit classification without silent retry.",
		},
		{
			ID: CapProviderRequestLimit, Title: "Provider request limit",
			MinimumRequirement: "Verify adapter-enforced request ceiling and budget exhaustion reporting.",
		},
	}
}

// CatalogIndex returns a lookup map from capability ID to CatalogEntry.
func CatalogIndex() map[string]CatalogEntry {
	entries := DefaultCatalog()
	index := make(map[string]CatalogEntry, len(entries))
	for _, e := range entries {
		index[e.ID] = e
	}
	return index
}

// AdapterDeclares reports whether the registration's CEPP Capabilities struct
// declares support for the named capability (where applicable).
func AdapterDeclares(reg registry.Registration, capID string) (declared bool, hasManifestBit bool) {
	c := reg.Capabilities
	switch capID {
	case CapCoreExecution, CapIsolationPermissions:
		return true, true
	case CapSystemInstruction:
		return c.SystemInstruction, true
	case CapManagedRules:
		return c.ManagedRules, true
	case CapManagedSkills:
		return c.ManagedSkills, true
	case CapManagedMCP:
		return c.ManagedMCP, true
	case CapSessionResume:
		return c.SessionResume, true
	case CapInterruptedTurnRecov:
		return c.InterruptedTurnRecovery, true
	case CapOutputSchema:
		return c.OutputSchema, true
	case CapStreamingEvents:
		return c.StreamingEvents, true
	case CapPausedLimit:
		return c.PausedLimit, true
	case CapProviderRequestLimit:
		return c.ProviderRequestLimit, true
	default:
		return false, false
	}
}

// EvidenceRef records verifiable native investigation evidence (target CLI
// version, source/help/doc/controlled-probe reference, and summary).
type EvidenceRef struct {
	TargetVersion string `json:"target_version"`
	Source        string `json:"source"` // e.g. "cli_help", "installed_source", "official_docs", "controlled_probe"
	Detail        string `json:"detail"`
	ObservedAt    string `json:"observed_at,omitempty"`
}

func (e EvidenceRef) Valid() bool {
	return strings.TrimSpace(e.TargetVersion) != "" &&
		strings.TrimSpace(e.Source) != "" &&
		strings.TrimSpace(e.Detail) != ""
}

// RestrictionEvidence justifies a RESTRICTED status with concrete security,
// permission, or isolation conflict proof and evaluated alternatives.
type RestrictionEvidence struct {
	Conflict              string   `json:"conflict"`
	UnsatisfiedConditions []string `json:"unsatisfied_conditions"`
	EvaluatedAlternatives []string `json:"evaluated_alternatives"`
}

func (r *RestrictionEvidence) Valid() bool {
	if r == nil || strings.TrimSpace(r.Conflict) == "" || len(r.UnsatisfiedConditions) == 0 || len(r.EvaluatedAlternatives) == 0 {
		return false
	}
	for _, c := range r.UnsatisfiedConditions {
		if strings.TrimSpace(c) == "" {
			return false
		}
	}
	for _, a := range r.EvaluatedAlternatives {
		if strings.TrimSpace(a) == "" {
			return false
		}
	}
	return true
}

// SubtypeRecord tracks per-subtype evidence (e.g., MCP stdio vs http, or
// individual usage fields like cached_input / cache_write / reasoning_tokens).
type SubtypeRecord struct {
	Name                string                  `json:"name"`
	Status              CapabilityStatus        `json:"status"`
	NativeSupport       NativeSupportState      `json:"native_support,omitempty"`
	NativeEvidence      []EvidenceRef           `json:"native_evidence,omitempty"`
	RestrictionEvidence *RestrictionEvidence    `json:"restriction_evidence,omitempty"`
	PositiveTested      bool                    `json:"positive_tested,omitempty"`
	NegativeTested      bool                    `json:"negative_tested,omitempty"`
	LiveRequired        bool                    `json:"live_required,omitempty"`
	LiveVerified        bool                    `json:"live_verified,omitempty"`
	Scope               string                  `json:"scope,omitempty"`
	Limitations         []string                `json:"limitations,omitempty"`
	HostObserved        []registry.EvidenceItem `json:"host_observed,omitempty"`
	AdapterReported     []registry.EvidenceItem `json:"adapter_reported,omitempty"`
}

// CapabilityRecord captures all evidence for one capability row.
type CapabilityRecord struct {
	Capability            string                  `json:"capability"`
	Mandatory             bool                    `json:"mandatory"`
	Status                CapabilityStatus        `json:"status"`
	NativeSupport         NativeSupportState      `json:"native_support"`
	NativeEvidence        []EvidenceRef           `json:"native_evidence,omitempty"`
	AdapterDeclared       bool                    `json:"adapter_declared"`
	ImplementationVersion string                  `json:"implementation_version,omitempty"`
	Scope                 string                  `json:"scope,omitempty"`
	Subtypes              []SubtypeRecord         `json:"subtypes,omitempty"`
	HostObserved          []registry.EvidenceItem `json:"host_observed,omitempty"`
	AdapterReported       []registry.EvidenceItem `json:"adapter_reported,omitempty"`
	PositiveTested        bool                    `json:"positive_tested"`
	NegativeTested        bool                    `json:"negative_tested"`
	LiveRequired          bool                    `json:"live_required,omitempty"`
	LiveVerified          bool                    `json:"live_verified,omitempty"`
	Limitations           []string                `json:"limitations,omitempty"`
	RestrictionEvidence   *RestrictionEvidence    `json:"restriction_evidence,omitempty"`
	EvidenceDigest        string                  `json:"evidence_digest"`
	VerifiedAt            time.Time               `json:"verified_at,omitzero"`
}

// ComputeDigest returns a deterministic SHA-256 digest over the record's
// substantive evidence fields (excluding EvidenceDigest itself).
func (r CapabilityRecord) ComputeDigest() string {
	copyRec := r
	copyRec.EvidenceDigest = ""
	copyRec.Limitations = slices.Clone(r.Limitations)
	data, _ := json.Marshal(copyRec)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func hasValidNativeEvidence(refs []EvidenceRef) bool {
	for _, ref := range refs {
		if ref.Valid() {
			return true
		}
	}
	return false
}

// ValidateRecords prevents conflicting evidence from depending on array order.
// It accepts new capability names so records from newer catalogs remain readable.
func ValidateRecords(records []CapabilityRecord) error {
	seen := make(map[string]bool, len(records))
	for _, rec := range records {
		if rec.Capability == "" || seen[rec.Capability] || !rec.Status.Valid() {
			return fmt.Errorf("invalid or duplicate capability in audit record: %q", rec.Capability)
		}
		seen[rec.Capability] = true
		subs := make(map[string]bool, len(rec.Subtypes))
		for _, sub := range rec.Subtypes {
			if sub.Name == "" || subs[sub.Name] || !sub.Status.Valid() {
				return fmt.Errorf("invalid or duplicate subtype for capability %q: %q", rec.Capability, sub.Name)
			}
			subs[sub.Name] = true
		}
	}
	return nil
}
