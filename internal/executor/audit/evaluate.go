package audit

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/registry"
)

// CompletenessStatus summarizes the executor's overall audit verdict.
type CompletenessStatus string

const (
	CompletenessComplete        CompletenessStatus = "complete"
	CompletenessBasicUsableOnly CompletenessStatus = "basic_usable_incomplete"
	CompletenessNotUsable       CompletenessStatus = "not_usable"
)

// LegacyVerificationInput wraps existing G1-G8 verification evidence without
// coupling this package to acceptance or pluginhost storage.
type LegacyVerificationInput struct {
	Mode             registry.VerificationMode    `json:"mode"`
	Summary          registry.VerificationSummary `json:"summary"`
	Gates            []registry.GateResult        `json:"gates"`
	LiveAuthVerified bool                         `json:"live_auth_verified"`
	VerifiedAt       time.Time                    `json:"verified_at,omitzero"`
	BindingValid     bool                         `json:"binding_valid"`
	BindingReason    string                       `json:"binding_reason,omitempty"`
}

// Input provides all evidence inputs to Evaluate. Evaluation is pure and
// strictly offline: it never invokes a plugin or model.
type Input struct {
	Registration       registry.Registration
	EnvStatus          registry.VerificationStatus
	Legacy             *LegacyVerificationInput
	Evidence           []CapabilityRecord
	CatalogVersion     string
	AuditRecordPresent bool
	AuditBindingValid  bool
	AuditBindingReason string
	EvaluatedAt        time.Time
}

// ContractLayer is Layer 1: protocol handshake, execution/cancel, errors,
// lifecycle, baseline isolation, credential protection, and env admission.
type ContractLayer struct {
	OK                    bool                      `json:"ok"`
	EnvVerificationStatus string                    `json:"env_verification_status"`
	EnvVerificationMode   registry.VerificationMode `json:"env_verification_mode,omitempty"`
	LegacySummaryOK       bool                      `json:"legacy_summary_ok"`
	LiveAuthVerified      bool                      `json:"live_auth_verified"`
	PassedGates           []string                  `json:"passed_gates"`
	FailedGates           []string                  `json:"failed_gates"`
	UnverifiedGates       []string                  `json:"unverified_gates"`
	Blockers              []string                  `json:"blockers,omitempty"`
}

// CapabilityLayer is Layer 2: independent per-capability verification results.
type CapabilityLayer struct {
	DeclaredCount   int                `json:"declared_count"`
	VerifiedCount   int                `json:"verified_count"`
	FailedCount     int                `json:"failed_count"`
	UnverifiedCount int                `json:"unverified_count"`
	Entries         []CapabilityRecord `json:"entries"`
}

// CompletenessLayer is Layer 3: full catalog diff and overall verdict.
type CompletenessLayer struct {
	CatalogVersion         string             `json:"catalog_version"`
	HostPolicyVersion      string             `json:"host_policy_version"`
	AuditStatus            string             `json:"audit_status"` // "audited", "pending_audit", "stale"
	OK                     bool               `json:"ok"`
	BasicUsable            bool               `json:"basic_usable"`
	Status                 CompletenessStatus `json:"status"`
	Verified               []string           `json:"verified"`
	Unsupported            []string           `json:"unsupported"`
	Restricted             []string           `json:"restricted"`
	Unimplemented          []string           `json:"unimplemented"`
	Unknown                []string           `json:"unknown"`
	Failed                 []string           `json:"failed"`
	PendingLive            []string           `json:"pending_live,omitempty"`
	HighlightedLimitations []string           `json:"highlighted_limitations,omitempty"`
	Blockers               []string           `json:"blockers,omitempty"`
}

// Report is the three-layer acceptance and completeness audit output.
type Report struct {
	Executor     string            `json:"executor"`
	Simulated    bool              `json:"simulated"`
	PluginVer    string            `json:"plugin_version,omitempty"`
	EvaluatedAt  time.Time         `json:"evaluated_at"`
	Contract     ContractLayer     `json:"contract_acceptance"`
	Capabilities CapabilityLayer   `json:"capability_acceptance"`
	Completeness CompletenessLayer `json:"completeness_audit"`
}

// Evaluate computes the three-layer acceptance and completeness report.
// It enforces every anti-forgery invariant:
//   - Legacy G5 ("executor declares no managed assembly capabilities") NEVER
//     produces a VERIFIED resource capability.
//   - Legacy G8 rejection tests NEVER substitute for native UNSUPPORTED proof.
//   - Legacy summary.ok NEVER maps directly to Completeness.OK.
//   - Empty test sets, missing evidence, unsubstantiated exemptions, stale
//     bindings, and omitted catalog rows all block completeness.
func Evaluate(in Input) Report {
	now := in.EvaluatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	pluginVer := ""
	if in.Registration.Plugin != nil {
		pluginVer = in.Registration.Plugin.PluginVersion
	}

	contract := evaluateContract(in)
	catalog := DefaultCatalog()
	evidenceByID := make(map[string]CapabilityRecord, len(in.Evidence))
	for _, rec := range in.Evidence {
		evidenceByID[rec.Capability] = rec
	}

	catalogMismatch := in.AuditRecordPresent && in.CatalogVersion != "" && in.CatalogVersion != CatalogVersion
	bindingStale := in.AuditRecordPresent && (!in.AuditBindingValid || catalogMismatch)

	entries := make([]CapabilityRecord, 0, len(catalog))
	for _, item := range catalog {
		raw, provided := evidenceByID[item.ID]
		rec := evaluateCapability(in, item, raw, provided, contract, bindingStale, catalogMismatch, pluginVer)
		entries = append(entries, rec)
	}

	capLayer := CapabilityLayer{Entries: entries}
	comp := CompletenessLayer{
		CatalogVersion:    CatalogVersion,
		HostPolicyVersion: HostPolicyVersion,
		Verified:          []string{},
		Unsupported:       []string{},
		Restricted:        []string{},
		Unimplemented:     []string{},
		Unknown:           []string{},
		Failed:            []string{},
	}
	switch {
	case !in.AuditRecordPresent:
		comp.AuditStatus = "pending_audit"
	case bindingStale:
		comp.AuditStatus = "stale"
	default:
		comp.AuditStatus = "audited"
	}

	mandatoryOK := true
	hasFailedMandatoryOrContract := !contract.OK
	for _, rec := range entries {
		if rec.AdapterDeclared {
			capLayer.DeclaredCount++
		}
		switch rec.Status {
		case StatusVerified:
			capLayer.VerifiedCount++
			comp.Verified = append(comp.Verified, rec.Capability)
		case StatusUnsupported:
			comp.Unsupported = append(comp.Unsupported, rec.Capability)
			comp.HighlightedLimitations = append(comp.HighlightedLimitations,
				fmt.Sprintf("%s: UNSUPPORTED (%s)", rec.Capability, firstNonEmpty(rec.Scope, firstLimitation(rec.Limitations), "native CLI lacks support")))
		case StatusRestricted:
			comp.Restricted = append(comp.Restricted, rec.Capability)
			conflict := "restricted by permission or isolation boundary"
			if rec.RestrictionEvidence != nil && rec.RestrictionEvidence.Conflict != "" {
				conflict = rec.RestrictionEvidence.Conflict
			}
			comp.HighlightedLimitations = append(comp.HighlightedLimitations,
				fmt.Sprintf("%s: RESTRICTED (%s)", rec.Capability, conflict))
		case StatusUnimplemented:
			capLayer.UnverifiedCount++
			comp.Unimplemented = append(comp.Unimplemented, rec.Capability)
			comp.Blockers = append(comp.Blockers, fmt.Sprintf("%s is natively supported but unimplemented in the adapter", rec.Capability))
		case StatusUnknown:
			capLayer.UnverifiedCount++
			comp.Unknown = append(comp.Unknown, rec.Capability)
			if rec.LiveRequired && !rec.LiveVerified && rec.PositiveTested && !bindingStale {
				comp.PendingLive = append(comp.PendingLive, rec.Capability)
				comp.Blockers = append(comp.Blockers, fmt.Sprintf("%s awaits live verification", rec.Capability))
			} else {
				comp.Blockers = append(comp.Blockers, fmt.Sprintf("%s is UNKNOWN (%s)", rec.Capability, firstNonEmpty(firstLimitation(rec.Limitations), "missing or stale evidence")))
			}
		case StatusFailed:
			capLayer.FailedCount++
			comp.Failed = append(comp.Failed, rec.Capability)
			comp.Blockers = append(comp.Blockers, fmt.Sprintf("%s FAILED verification", rec.Capability))
		}
		if rec.Mandatory && rec.Status != StatusVerified {
			mandatoryOK = false
			if rec.Status == StatusFailed || rec.Status == StatusUnsupported || rec.Status == StatusRestricted {
				hasFailedMandatoryOrContract = true
			}
			comp.Blockers = append(comp.Blockers, fmt.Sprintf("mandatory capability %s is %s (cannot be exempted)", rec.Capability, rec.Status))
		}
	}

	if in.AuditBindingReason != "" && bindingStale {
		comp.Blockers = append(comp.Blockers, "audit binding stale: "+in.AuditBindingReason)
	}
	if catalogMismatch {
		comp.Blockers = append(comp.Blockers, fmt.Sprintf("audit catalog version %q differs from current %q", in.CatalogVersion, CatalogVersion))
	}

	// Basic usability: mandatory capabilities VERIFIED, Contract & existing env
	// admission passed, no mandatory/contract failures.
	// Note: legacy verified plugins with valid G1-G8 passing can satisfy core
	// contract + mandatory checks via evaluateCapability, yielding BasicUsable=true
	// while Completeness.OK remains false ("基础可用，完整性未通过").
	comp.BasicUsable = contract.OK && mandatoryOK && !hasFailedMandatoryOrContract

	// Complete adaptation: basic usable, full catalog covered, zero UNIMPLEMENTED,
	// zero UNKNOWN, zero FAILED, audit record present and binding valid.
	comp.OK = comp.BasicUsable &&
		in.AuditRecordPresent &&
		!bindingStale &&
		len(comp.Unimplemented) == 0 &&
		len(comp.Unknown) == 0 &&
		len(comp.Failed) == 0 &&
		len(entries) == len(catalog)

	switch {
	case !comp.BasicUsable:
		comp.Status = CompletenessNotUsable
	case comp.OK:
		comp.Status = CompletenessComplete
	default:
		comp.Status = CompletenessBasicUsableOnly
	}

	return Report{
		Executor:     in.Registration.Name,
		Simulated:    in.Registration.Simulated,
		PluginVer:    pluginVer,
		EvaluatedAt:  now,
		Contract:     contract,
		Capabilities: capLayer,
		Completeness: comp,
	}
}

func evaluateContract(in Input) ContractLayer {
	layer := ContractLayer{
		EnvVerificationStatus: in.EnvStatus.Status,
		EnvVerificationMode:   in.EnvStatus.Mode,
		LiveAuthVerified:      in.EnvStatus.LiveAuthVerified,
		PassedGates:           []string{},
		FailedGates:           []string{},
		UnverifiedGates:       []string{},
	}
	if layer.EnvVerificationStatus == "" {
		if in.Registration.Simulated && in.Registration.Plugin == nil {
			layer.EnvVerificationStatus = "simulated"
		} else {
			layer.EnvVerificationStatus = "missing"
		}
	}
	if in.Legacy != nil {
		recomputed := registry.SummarizeVerification(in.Legacy.Mode, in.Legacy.Gates, in.Legacy.LiveAuthVerified)
		layer.LegacySummaryOK = recomputed.OK && in.Legacy.Summary.OK
		layer.PassedGates = slices.Clone(recomputed.PassedGates)
		layer.FailedGates = slices.Clone(recomputed.FailedGates)
		layer.UnverifiedGates = slices.Clone(recomputed.UnverifiedGates)
		layer.LiveAuthVerified = recomputed.LiveAuthVerified
		if !in.Legacy.BindingValid && in.Legacy.BindingReason != "" {
			layer.Blockers = append(layer.Blockers, "verification binding invalid: "+in.Legacy.BindingReason)
		}
		if len(recomputed.FailedGates) > 0 {
			layer.Blockers = append(layer.Blockers, "failed contract/env gates: "+strings.Join(recomputed.FailedGates, ", "))
		}
		if len(recomputed.UnverifiedGates) > 0 {
			layer.Blockers = append(layer.Blockers, "unverified contract/env gates: "+strings.Join(recomputed.UnverifiedGates, ", "))
		}
		// Contract acceptance passes when binding is valid and all required contract
		// & environment gates passed.
		layer.OK = in.Legacy.BindingValid && layer.LegacySummaryOK
		if in.EnvStatus.Status == "valid" && !in.EnvStatus.OK {
			layer.OK = false
		}
		return layer
	}

	if in.Registration.Simulated && in.Registration.Plugin == nil {
		layer.OK = true
		return layer
	}

	if in.EnvStatus.Status == "valid" && in.EnvStatus.OK {
		layer.OK = true
		layer.LegacySummaryOK = true
	} else {
		reason := in.EnvStatus.Reason
		if reason == "" {
			reason = "missing passing bound environment verification"
		}
		layer.Blockers = append(layer.Blockers, reason)
	}
	return layer
}

func evaluateCapability(
	in Input,
	item CatalogEntry,
	raw CapabilityRecord,
	provided bool,
	contract ContractLayer,
	bindingStale bool,
	catalogMismatch bool,
	pluginVer string,
) CapabilityRecord {
	declared, hasBit := AdapterDeclares(in.Registration, item.ID)
	rec := CapabilityRecord{
		Capability:            item.ID,
		Mandatory:             item.Mandatory,
		NativeSupport:         NativeUnknown,
		AdapterDeclared:       declared,
		ImplementationVersion: pluginVer,
		LiveRequired:          item.LiveRequiredForReal && !in.Registration.Simulated,
	}
	if provided {
		rec = raw
		// Normalization must not rewrite the caller's bound evidence or a
		// subsequent evaluation with a different binding.
		rec.Subtypes = slices.Clone(raw.Subtypes)
		rec.Limitations = slices.Clone(raw.Limitations)
		for i := range rec.Subtypes {
			rec.Subtypes[i].Limitations = slices.Clone(rec.Subtypes[i].Limitations)
		}
		rec.Capability = item.ID
		rec.Mandatory = item.Mandatory
		if rec.ImplementationVersion == "" {
			rec.ImplementationVersion = pluginVer
		}
		if hasBit {
			// Authoritative manifest bit wins over self-reported record bit.
			rec.AdapterDeclared = declared
		}
		if !rec.NativeSupport.Valid() {
			rec.NativeSupport = NativeUnknown
		}
		if item.LiveRequiredForReal && !in.Registration.Simulated {
			rec.LiveRequired = true
		}
	}

	// If no explicit audit record was provided for mandatory capabilities,
	// check whether valid legacy G1-G4/G6-G8 evidence suffices for basic
	// contract usability (and ONLY for mandatory baseline items, NEVER for
	// optional/resource/usage capabilities).
	if !provided && item.Mandatory && contract.OK {
		if legacySatisfiesMandatory(in, item.ID) {
			rec.Status = StatusVerified
			rec.NativeSupport = NativeSupported
			rec.PositiveTested = true
			rec.NegativeTested = true
			rec.LiveVerified = contract.EnvVerificationMode == registry.VerificationLive || in.Registration.Simulated
			rec.Scope = "derived from bound contract and environment verification gates"
			rec.HostObserved = []registry.EvidenceItem{{Name: "legacy_gates", Detail: strings.Join(contract.PassedGates, ",")}}
			rec.EvidenceDigest = rec.ComputeDigest()
			return rec
		}
	}

	if !provided {
		rec.Status = StatusUnknown
		rec.Limitations = []string{"No capability audit evidence recorded."}
		rec.EvidenceDigest = rec.ComputeDigest()
		return rec
	}

	if bindingStale {
		reason := firstNonEmpty(in.AuditBindingReason, "audit evidence binding is stale")
		if catalogMismatch {
			reason = fmt.Sprintf("catalog version mismatch (%q vs %q)", in.CatalogVersion, CatalogVersion)
		}
		rec.Status = StatusUnknown
		for i := range rec.Subtypes {
			rec.Subtypes[i].Status = StatusUnknown
		}
		rec.Limitations = appendUnique(rec.Limitations, reason)
		rec.EvidenceDigest = rec.ComputeDigest()
		return rec
	}

	// Enforce declaration vs observation consistency & anti-forgery rules.
	rec.Status = normalizeStatus(in, item, &rec)

	// Validate subtypes independently; any failing subtype fails the parent,
	// and an undeclared/unverified required subtype is surfaced clearly.
	if len(rec.Subtypes) > 0 {
		for i := range rec.Subtypes {
			sub := &rec.Subtypes[i]
			sub.Status = normalizeSubtypeStatus(in, item, sub)
			if sub.Status == StatusFailed {
				rec.Status = StatusFailed
				rec.Limitations = appendUnique(rec.Limitations, fmt.Sprintf("subtype %s failed", sub.Name))
			}
		}
		// If parent claims VERIFIED, require at least one VERIFIED subtype and
		// no UNIMPLEMENTED/UNKNOWN/FAILED subtypes (unless explicitly UNSUPPORTED
		// or RESTRICTED with evidence).
		if rec.Status == StatusVerified {
			verifiedSub := 0
			for _, sub := range rec.Subtypes {
				switch sub.Status {
				case StatusVerified:
					verifiedSub++
				case StatusUnsupported, StatusRestricted:
					// Allowed with valid evidence (already validated in normalizeSubtypeStatus).
				case StatusUnimplemented:
					rec.Status = StatusUnimplemented
					rec.Limitations = appendUnique(rec.Limitations, fmt.Sprintf("subtype %s is natively supported but unimplemented", sub.Name))
				default:
					rec.Status = StatusUnknown
					rec.Limitations = appendUnique(rec.Limitations, fmt.Sprintf("subtype %s is %s", sub.Name, sub.Status))
				}
			}
			if verifiedSub == 0 && rec.Status == StatusVerified {
				rec.Status = StatusUnknown
				rec.Limitations = appendUnique(rec.Limitations, "no verified subtype evidence")
			}
		}
	}

	// A live layer marker proves that the selected SKILL.md text reached the
	// turn. A task can also expose companion files and mixes independently
	// selected layers. Require the catalog checks even for old G5-only records.
	if item.ID == CapManagedSkills && rec.Status == StatusVerified {
		var missing []string
		for _, name := range item.Subtypes {
			sub, ok := findSubtype(rec.Subtypes, name)
			if !ok || sub.Status != StatusVerified || len(sub.HostObserved) == 0 {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			rec.Status = StatusUnknown
			rec.Limitations = appendUnique(rec.Limitations, "missing verified skill checks: "+strings.Join(missing, ", "))
		}
	}
	rec.EvidenceDigest = rec.ComputeDigest()
	return rec
}

func normalizeStatus(in Input, item CatalogEntry, rec *CapabilityRecord) CapabilityStatus {
	// Explicit FAILED is never downgraded or hidden.
	if rec.Status == StatusFailed {
		return StatusFailed
	}

	// Mandatory capabilities cannot be exempted as UNSUPPORTED or RESTRICTED.
	if item.Mandatory && (rec.Status == StatusUnsupported || rec.Status == StatusRestricted) {
		rec.Limitations = appendUnique(rec.Limitations, "mandatory capability cannot be exempted")
		return StatusFailed
	}

	// Detect declaration vs native contradiction: adapter claims capability
	// while native investigation proved it unsupported.
	if rec.AdapterDeclared && rec.NativeSupport == NativeUnsupported {
		rec.Limitations = appendUnique(rec.Limitations, "adapter declares capability despite native unsupported evidence")
		return StatusFailed
	}

	// If native CLI supports the capability, adapter does NOT declare it,
	// and there is no valid restriction evidence -> UNIMPLEMENTED (blocks completeness).
	if rec.NativeSupport == NativeSupported && !rec.AdapterDeclared {
		if rec.Status == StatusRestricted && rec.RestrictionEvidence.Valid() {
			return StatusRestricted
		}
		if rec.Status == StatusRestricted {
			rec.Limitations = appendUnique(rec.Limitations, "RESTRICTED requires conflict, unsatisfied conditions, and evaluated alternatives")
			return StatusUnknown
		}
		return StatusUnimplemented
	}

	switch rec.Status {
	case StatusVerified:
		// Anti-forgery: empty test set, undeclared manifest bit, or missing
		// host observation cannot pass as VERIFIED.
		_, hasBit := AdapterDeclares(in.Registration, item.ID)
		if hasBit && !rec.AdapterDeclared {
			rec.Limitations = appendUnique(rec.Limitations, "capability is not declared by the adapter manifest")
			return StatusFailed
		}
		if !rec.PositiveTested {
			rec.Limitations = appendUnique(rec.Limitations, "missing positive verification test")
			return StatusUnknown
		}
		if len(rec.HostObserved) == 0 {
			rec.Limitations = appendUnique(rec.Limitations, "missing host-observed evidence")
			return StatusUnknown
		}
		if rec.LiveRequired && !rec.LiveVerified && !in.Registration.Simulated {
			rec.Limitations = appendUnique(rec.Limitations, "live verification pending")
			return StatusUnknown
		}
		return StatusVerified

	case StatusUnsupported:
		// Must have concrete native investigation evidence (target version + basis).
		// Legacy G8 rejection tests alone cannot prove native UNSUPPORTED.
		if !hasValidNativeEvidence(rec.NativeEvidence) || onlyLegacyRejectionEvidence(rec.NativeEvidence) {
			rec.Limitations = appendUnique(rec.Limitations, "UNSUPPORTED requires version-matched native investigation evidence (G8 rejection is insufficient)")
			return StatusUnknown
		}
		if rec.NativeSupport != NativeUnsupported {
			rec.NativeSupport = NativeUnsupported
		}
		return StatusUnsupported

	case StatusRestricted:
		if !rec.RestrictionEvidence.Valid() {
			rec.Limitations = appendUnique(rec.Limitations, "RESTRICTED requires concrete conflict, unsatisfied conditions, and evaluated alternatives")
			return StatusUnknown
		}
		return StatusRestricted

	case StatusUnimplemented:
		return StatusUnimplemented

	default:
		return StatusUnknown
	}
}

func normalizeSubtypeStatus(in Input, parent CatalogEntry, sub *SubtypeRecord) CapabilityStatus {
	if sub.Status == StatusFailed {
		return StatusFailed
	}
	switch sub.Status {
	case StatusVerified:
		if !sub.PositiveTested {
			sub.Limitations = appendUnique(sub.Limitations, "missing positive subtype verification")
			return StatusUnknown
		}
		if (sub.LiveRequired || parent.LiveRequiredForReal) && !sub.LiveVerified && !in.Registration.Simulated {
			sub.Limitations = appendUnique(sub.Limitations, "live subtype verification pending")
			return StatusUnknown
		}
		return StatusVerified
	case StatusUnsupported:
		if !hasValidNativeEvidence(sub.NativeEvidence) || onlyLegacyRejectionEvidence(sub.NativeEvidence) {
			sub.Limitations = appendUnique(sub.Limitations, "UNSUPPORTED subtype requires version-matched native evidence")
			return StatusUnknown
		}
		return StatusUnsupported
	case StatusRestricted:
		if !sub.RestrictionEvidence.Valid() {
			sub.Limitations = appendUnique(sub.Limitations, "RESTRICTED subtype requires conflict and evaluated alternatives")
			return StatusUnknown
		}
		return StatusRestricted
	case StatusUnimplemented:
		return StatusUnimplemented
	default:
		return StatusUnknown
	}
}

func onlyLegacyRejectionEvidence(refs []EvidenceRef) bool {
	if len(refs) == 0 {
		return true
	}
	for _, ref := range refs {
		src := strings.ToLower(strings.TrimSpace(ref.Source))
		if src != "g8" && src != "legacy_g8" && src != "fail_closed" {
			return false
		}
	}
	return true
}

func legacySatisfiesMandatory(in Input, capID string) bool {
	if in.Registration.Simulated && in.Registration.Plugin == nil {
		return true
	}
	if in.Legacy == nil {
		return in.EnvStatus.Status == "valid" && in.EnvStatus.OK
	}
	passed := func(id string) bool {
		for _, g := range in.Legacy.Gates {
			if g.ID == id && g.Status == registry.GatePassed {
				return true
			}
		}
		return false
	}
	switch capID {
	case CapCoreExecution:
		return passed("G1") && passed("G4") && passed("G6") && passed("G8")
	case CapIsolationPermissions:
		return passed("G2") && passed("G3") && passed("G7") && passed("G8")
	default:
		return false
	}
}

// TaskCapabilityNeed specifies one capability (and optional subtype/resource)
// required by a concrete task before dispatch.
type TaskCapabilityNeed struct {
	Capability string `json:"capability"`
	Subtype    string `json:"subtype,omitempty"`
	Resource   string `json:"resource,omitempty"`
}

// TaskRequirement lists all capabilities required to dispatch a task.
type TaskRequirement struct {
	TaskID string               `json:"task_id"`
	Needs  []TaskCapabilityNeed `json:"needs"`
}

// ExecutorAlternative pairs an alternative executor name with its audit report.
type ExecutorAlternative struct {
	Name   string
	Report Report
}

// AdmissionViolation explains why one required capability cannot be admitted.
type AdmissionViolation struct {
	Capability string           `json:"capability"`
	Subtype    string           `json:"subtype,omitempty"`
	Resource   string           `json:"resource,omitempty"`
	Status     CapabilityStatus `json:"status"`
	Reason     string           `json:"reason"`
}

// AdmissionResult is the pre-dispatch task admission verdict.
type AdmissionResult struct {
	Allowed      bool                 `json:"allowed"`
	TaskID       string               `json:"task_id"`
	Executor     string               `json:"executor"`
	Violations   []AdmissionViolation `json:"violations,omitempty"`
	Alternatives []string             `json:"alternatives,omitempty"`
}

// AdmitTask checks whether an executor satisfies every capability and subtype
// required by a task. It never silently downgrades or switches executors.
func AdmitTask(report Report, req TaskRequirement, alternatives []ExecutorAlternative) AdmissionResult {
	res := AdmissionResult{
		Allowed:  true,
		TaskID:   req.TaskID,
		Executor: report.Executor,
	}
	if !report.Completeness.BasicUsable {
		res.Allowed = false
		res.Violations = append(res.Violations, AdmissionViolation{
			Capability: CapCoreExecution,
			Status:     StatusFailed,
			Reason:     "executor is not basic-usable: " + strings.Join(report.Completeness.Blockers, "; "),
		})
	}
	byCap := make(map[string]CapabilityRecord, len(report.Capabilities.Entries))
	for _, rec := range report.Capabilities.Entries {
		byCap[rec.Capability] = rec
	}
	for _, need := range req.Needs {
		rec, ok := byCap[need.Capability]
		if !ok {
			res.Allowed = false
			res.Violations = append(res.Violations, AdmissionViolation{
				Capability: need.Capability, Subtype: need.Subtype, Resource: need.Resource,
				Status: StatusUnknown, Reason: "capability is not in executor audit report",
			})
			continue
		}
		if need.Subtype != "" && rec.AllowsSubtypeEvidence() {
			sub, found := findSubtype(rec.Subtypes, need.Subtype)
			if !found {
				res.Allowed = false
				res.Violations = append(res.Violations, AdmissionViolation{
					Capability: need.Capability, Subtype: need.Subtype, Resource: need.Resource,
					Status: StatusUnknown, Reason: fmt.Sprintf("subtype %s of %s has no verified evidence", need.Subtype, need.Capability),
				})
				continue
			}
			if sub.Status != StatusVerified {
				res.Allowed = false
				res.Violations = append(res.Violations, AdmissionViolation{
					Capability: need.Capability, Subtype: need.Subtype, Resource: need.Resource,
					Status: sub.Status, Reason: fmt.Sprintf("subtype %s of %s is %s (%s)", need.Subtype, need.Capability, sub.Status, firstNonEmpty(firstLimitation(sub.Limitations), "unverified")),
				})
			}
			continue
		}
		if rec.Status != StatusVerified {
			res.Allowed = false
			res.Violations = append(res.Violations, AdmissionViolation{
				Capability: need.Capability, Subtype: need.Subtype, Resource: need.Resource,
				Status: rec.Status, Reason: fmt.Sprintf("capability %s is %s (%s)", need.Capability, rec.Status, firstNonEmpty(firstLimitation(rec.Limitations), "not verified")),
			})
		}
	}
	if !res.Allowed && len(alternatives) > 0 {
		for _, alt := range alternatives {
			if alt.Name == report.Executor {
				continue
			}
			if check := AdmitTask(alt.Report, req, nil); check.Allowed {
				res.Alternatives = append(res.Alternatives, alt.Name)
			}
		}
		slices.Sort(res.Alternatives)
	}
	return res
}

// AllowsSubtypeEvidence permits a proven transport when a sibling is still
// unknown. An explicit failure or restriction on the parent always wins.
func (rec CapabilityRecord) AllowsSubtypeEvidence() bool {
	return rec.Status == StatusVerified || rec.Status == StatusUnknown
}

func findSubtype(list []SubtypeRecord, name string) (SubtypeRecord, bool) {
	for _, s := range list {
		if s.Name == name {
			return s, true
		}
	}
	return SubtypeRecord{}, false
}

func appendUnique(items []string, value string) []string {
	if value == "" || slices.Contains(items, value) {
		return items
	}
	return append(items, value)
}

func firstLimitation(items []string) string {
	if len(items) == 0 {
		return ""
	}
	return items[0]
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
