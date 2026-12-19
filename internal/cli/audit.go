package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/executor/audit"
	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/permission"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

type auditEvidenceFile struct {
	CatalogVersion string                   `json:"catalog_version,omitempty"`
	Capabilities   []audit.CapabilityRecord `json:"capabilities"`
}

// evaluateStaticAudit computes a three-layer audit report purely from static
// manifests, saved .verifications/, .policies/, .audits/ and optional read-only
// candidate evidence. It never launches a plugin or invokes a model.
func (app application) evaluateStaticAudit(
	ctx context.Context,
	reg registry.Registration,
	rawConfig json.RawMessage,
	authSel registry.AuthSelector,
	candidateEvidence []audit.CapabilityRecord,
	candidateCatalog string,
) audit.Report {
	in := audit.Input{
		Registration: reg,
	}
	if reg.Plugin == nil {
		if reg.Simulated {
			in.EnvStatus = registry.VerificationStatus{Status: "simulated", Mode: registry.VerificationOffline, OK: true}
		} else {
			in.EnvStatus = registry.VerificationStatus{Status: "missing", Reason: "no plugin metadata"}
		}
		if len(candidateEvidence) > 0 {
			in.AuditRecordPresent = true
			in.AuditBindingValid = true
			in.CatalogVersion = firstNonEmptyStr(candidateCatalog, audit.CatalogVersion)
			in.Evidence = candidateEvidence
		}
		return audit.Evaluate(in)
	}

	home, _ := os.UserHomeDir()
	resolvedAuth, authErr := reg.ResolveAuth(authSel, home)
	if authErr != nil {
		resolvedAuth = authSel
	}

	// Read latest saved legacy verification record without launching plugin.
	var currentBinding *pluginhost.VerificationBinding
	var savedVerif *pluginhost.VerificationRecord
	if app.plugins != nil {
		if rec, err := app.plugins.LoadVerification(ctx, reg.Name); err == nil {
			savedVerif = &rec
		}
	}

	var policyDigest string
	if app.plugins != nil {
		if p, err := app.plugins.LatestPolicy(ctx, reg.Name); err == nil && p.Status == "valid" {
			policyDigest = p.SHA256
		}
	}

	// Compute current verification binding using recorded CLI path/version
	// verified against on-disk binary SHA-256 (read-only hash, no exec).
	if savedVerif != nil {
		cliReport := registry.CLIVersionReport{
			ProbeOK:      true,
			BinaryPath:   savedVerif.CLIVersion.BinaryPath,
			BinarySHA256: fileSHA256(savedVerif.CLIVersion.BinaryPath),
			Normalized:   savedVerif.CLIVersion.Normalized,
			Raw:          savedVerif.CLIVersion.Raw,
		}
		if cliReport.BinarySHA256 == "" {
			cliReport.BinarySHA256 = "missing"
		}
		if b, err := pluginhost.NewVerificationBinding(*reg.Plugin, cliReport, rawConfig, resolvedAuth); err == nil {
			currentBinding = &b
			// A subsequent offline check must not hide the matching live record.
			if bound, err := app.plugins.BoundVerification(ctx, reg.Name, b); err == nil {
				savedVerif = &bound
			} else {
				in.EnvStatus = registry.VerificationStatus{Status: "stale", Reason: "unreadable verification binding"}
				return audit.Evaluate(in)
			}
			status := savedVerif.ValidateBinding(b)
			in.EnvStatus = status
			in.Legacy = &audit.LegacyVerificationInput{
				Mode:             savedVerif.Mode,
				Summary:          savedVerif.Summary,
				Gates:            savedVerif.Gates,
				LiveAuthVerified: savedVerif.Summary.LiveAuthVerified,
				VerifiedAt:       savedVerif.VerifiedAt,
				BindingValid:     status.Status == "valid",
				BindingReason:    status.Reason,
			}
		} else {
			in.EnvStatus = registry.VerificationStatus{Status: "stale", Reason: err.Error()}
		}
	} else {
		in.EnvStatus = registry.VerificationStatus{Status: "missing", Reason: "no saved environment verification"}
	}

	if len(candidateEvidence) > 0 {
		in.AuditRecordPresent = true
		in.AuditBindingValid = true
		in.CatalogVersion = firstNonEmptyStr(candidateCatalog, audit.CatalogVersion)
		in.Evidence = candidateEvidence
		return audit.Evaluate(in)
	}

	// Load stored .audits/ record separately from .verifications/.
	if app.plugins != nil {
		var savedAudit pluginhost.AuditRecord
		var err error
		sandboxOwner := cepp.SandboxConfiguration
		if rec, ok := app.pluginRecords[reg.Name]; ok {
			sandboxOwner = rec.Manifest.EffectiveSandboxOwner()
		}
		if currentBinding != nil {
			ab := pluginhost.NewAuditBinding(*currentBinding, policyDigest, sandboxOwner)
			savedAudit, err = app.plugins.BoundAudit(ctx, reg.Name, ab)
			if err == nil {
				in.AuditRecordPresent = true
				in.CatalogVersion = savedAudit.CatalogVersion
				in.Evidence = savedAudit.Capabilities
				valid, reason := savedAudit.ValidateBinding(ab)
				in.AuditBindingValid = valid
				in.AuditBindingReason = reason
			} else if !errors.Is(err, fs.ErrNotExist) {
				in.AuditRecordPresent = true
				in.AuditBindingValid = false
				in.AuditBindingReason = "stored audit record is corrupt or unreadable: " + err.Error()
			}
		} else {
			savedAudit, err = app.plugins.LoadAudit(ctx, reg.Name)
			if err == nil {
				in.AuditRecordPresent = true
				in.CatalogVersion = savedAudit.CatalogVersion
				in.Evidence = savedAudit.Capabilities
				in.AuditBindingValid = false
				in.AuditBindingReason = "no valid verification binding for current selection"
			} else if !errors.Is(err, fs.ErrNotExist) {
				in.AuditRecordPresent = true
				in.AuditBindingValid = false
				in.AuditBindingReason = "stored audit record is corrupt or unreadable: " + err.Error()
			}
		}
	}

	return audit.Evaluate(in)
}

func (app application) runExecutorAudit(ctx context.Context, reg registry.Registration, flags *flag.FlagSet, raw json.RawMessage, authSel registry.AuthSelector, stdout, stderr io.Writer) int {
	home, err := os.UserHomeDir()
	if err != nil {
		return commandError(stdout, stderr, "invalid_auth", err.Error())
	}
	if _, err := reg.ResolveAuth(authSel, home); err != nil {
		return commandError(stdout, stderr, "invalid_auth", err.Error())
	}
	var candidateEvidence []audit.CapabilityRecord
	var candidateCatalog string
	if evidencePath := flagValue[string](flags, "evidence"); evidencePath != "" {
		parsed, err := readAuditEvidenceFile(evidencePath)
		if err != nil {
			return commandError(stdout, stderr, "invalid_audit_evidence", err.Error())
		}
		candidateEvidence = parsed.Capabilities
		candidateCatalog = parsed.CatalogVersion
	}
	report := app.evaluateStaticAudit(ctx, reg, raw, authSel, candidateEvidence, candidateCatalog)
	cfg, _, err := app.loadRuntimeConfig(flags)
	if err != nil {
		return commandError(stdout, stderr, "invalid_config", err.Error())
	}
	policy := executor.Policy{SandboxMode: reg.SecurityDefaults.SandboxMode, RequireNetworkIsolation: reg.SecurityDefaults.NetworkIsolated, NetworkAccess: reg.Plugin != nil && !reg.Simulated && !reg.SecurityDefaults.NetworkIsolated}
	matrix, err := permission.Resolve(reg, policy, cfg.Proxy, executor.ManagedResources{}, nil, nil, nil)
	if err != nil {
		return commandError(stdout, stderr, "permission_audit", err.Error())
	}
	return reportJSON(stdout, stderr, struct {
		audit.Report
		Matrix permission.Snapshot `json:"permission_support"`
	}{report, matrix})
}

func readAuditEvidenceFile(path string) (auditEvidenceFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return auditEvidenceFile{}, fmt.Errorf("read audit evidence: %w", err)
	}
	var file auditEvidenceFile
	if err := cepp.DecodeObject(data, &file); err != nil {
		return auditEvidenceFile{}, fmt.Errorf("parse audit evidence JSON: %w", err)
	}
	if len(file.Capabilities) == 0 {
		return auditEvidenceFile{}, errors.New("audit evidence file must contain at least one capability record")
	}
	if err := audit.ValidateRecords(file.Capabilities); err != nil {
		return auditEvidenceFile{}, err
	}
	return file, nil
}

func (app application) persistAuditEvidence(ctx context.Context, reg registry.Registration, req registry.CheckRequest, report acceptance.Report, evidencePath string) error {
	if reg.Plugin == nil || app.plugins == nil {
		return errors.New("audit persistence requires a registered plugin and plugin store")
	}
	file, err := readAuditEvidenceFile(evidencePath)
	if err != nil {
		return err
	}
	caps := promoteLiveGateCapabilities(file.Capabilities, reg, report)
	return app.saveBoundAudit(ctx, reg, req, report, file.CatalogVersion, caps)
}

func (app application) persistLiveGateAudit(ctx context.Context, reg registry.Registration, req registry.CheckRequest, report acceptance.Report) error {
	if reg.Plugin == nil || app.plugins == nil {
		return nil
	}
	if report.Mode != registry.VerificationLive || !report.Summary.OK {
		return nil
	}
	caps := deriveLiveGateAuditCapabilities(reg, report)
	return app.saveBoundAudit(ctx, reg, req, report, audit.CatalogVersion, caps)
}

func (app application) saveBoundAudit(ctx context.Context, reg registry.Registration, req registry.CheckRequest, report acceptance.Report, catalogVersion string, caps []audit.CapabilityRecord) error {
	pinned, err := prepareExecutorRun(ctx, reg, req.Config, req.Auth, "", req.Workspace)
	if err != nil {
		return err
	}
	vb, err := pluginhost.NewVerificationBinding(*reg.Plugin, report.CLIVersion, pinned.Config, pinned.Auth)
	if err != nil {
		return err
	}
	var policyDigest string
	if p, pErr := app.plugins.LatestPolicy(ctx, reg.Name); pErr == nil && p.Status == "valid" {
		policyDigest = p.SHA256
	}
	sandboxOwner := cepp.SandboxConfiguration
	if rec, ok := app.pluginRecords[reg.Name]; ok {
		sandboxOwner = rec.Manifest.EffectiveSandboxOwner()
	}
	ab := pluginhost.NewAuditBinding(vb, policyDigest, sandboxOwner)
	if catalogVersion != "" {
		ab.CatalogVersion = catalogVersion
	}
	return app.plugins.SaveAudit(ctx, reg.Name, pluginhost.AuditRecord{
		AuditBinding: ab,
		Capabilities: caps,
	})
}

func deriveLiveGateAuditCapabilities(reg registry.Registration, report acceptance.Report) []audit.CapabilityRecord {
	catalog := audit.DefaultCatalog()
	records := make([]audit.CapabilityRecord, 0, len(catalog))
	for _, item := range catalog {
		declared, _ := audit.AdapterDeclares(reg, item.ID)
		rec := audit.CapabilityRecord{
			Capability:      item.ID,
			Mandatory:       item.Mandatory,
			Status:          audit.StatusUnknown,
			NativeSupport:   audit.NativeUnknown,
			AdapterDeclared: declared,
			Limitations:     []string{"No capability audit evidence recorded."},
		}
		if item.ID == audit.CapCoreExecution || item.ID == audit.CapIsolationPermissions {
			rec.Status = audit.StatusVerified
			rec.NativeSupport = audit.NativeSupported
			rec.PositiveTested = true
			rec.NegativeTested = true
			rec.LiveVerified = true
			rec.HostObserved = []registry.EvidenceItem{{Name: "live_acceptance_G1_G8", Detail: "Verified in live acceptance gates."}}
			rec.Limitations = nil
		}
		records = append(records, rec)
	}
	return promoteLiveGateCapabilities(records, reg, report)
}

// promoteLiveGateCapabilities promotes ONLY the capabilities directly proven by
// passing live acceptance gates G5 (layered system instructions, rules, skills, stdio MCP)
// and G6 (session resume) when they were previously UNKNOWN awaiting live verification.
// Unexercised capabilities (e.g. http MCP, model_discovery, paused_limit)
// are never forged.
func promoteLiveGateCapabilities(records []audit.CapabilityRecord, reg registry.Registration, report acceptance.Report) []audit.CapabilityRecord {
	if report.Mode != registry.VerificationLive || !report.Summary.OK {
		return records
	}
	passed := make(map[string]bool)
	for _, g := range report.Gates {
		passed[g.ID] = g.Status == registry.GatePassed
	}
	out := slices.Clone(records)
	for i := range out {
		r := &out[i]
		declared, _ := audit.AdapterDeclares(reg, r.Capability)
		if !declared || !awaitingLive(r.Status, r.LiveVerified) || r.NativeSupport == audit.NativeUnsupported {
			continue
		}
		gate := "G5"
		var detail string
		switch r.Capability {
		case audit.CapSystemInstruction:
			detail = "Layered system instruction markers verified in live G5."
		case audit.CapManagedRules:
			detail = "Managed rule verify.md marker verified in live G5."
		case audit.CapManagedSkills:
			detail = "Layered instance-verify and run-verify skill markers verified in live G5."
		case audit.CapManagedMCP:
			detail = "Controlled stdio MCP probe tool markers verified in live G5."
		case audit.CapSessionResume:
			gate, detail = "G6", "Session continuation on env-001 verified in live G6."
		default:
			continue
		}
		if !passed[gate] {
			continue
		}
		// A successful marker does not establish any negative test result.
		r.Status, r.NativeSupport = audit.StatusVerified, audit.NativeSupported
		r.LiveVerified, r.PositiveTested = true, true
		r.HostObserved = append(slices.Clone(r.HostObserved), registry.EvidenceItem{Name: "live_acceptance_" + gate, Detail: detail})
		r.Limitations = nil
		if r.Capability == audit.CapManagedMCP {
			promoteStdio(r)
		}
	}
	return out
}

func awaitingLive(status audit.CapabilityStatus, live bool) bool {
	return status == audit.StatusUnknown || (status == audit.StatusVerified && !live)
}

func promoteStdio(r *audit.CapabilityRecord) {
	r.Subtypes = slices.Clone(r.Subtypes)
	idx := slices.IndexFunc(r.Subtypes, func(s audit.SubtypeRecord) bool { return s.Name == "stdio" })
	if idx < 0 {
		idx = len(r.Subtypes)
		r.Subtypes = append(r.Subtypes, audit.SubtypeRecord{Name: "stdio", Status: audit.StatusUnknown})
	}
	sub := &r.Subtypes[idx]
	if awaitingLive(sub.Status, sub.LiveVerified) {
		sub.Status = audit.StatusVerified
		sub.PositiveTested, sub.LiveRequired, sub.LiveVerified = true, true, true
		sub.HostObserved = append(slices.Clone(sub.HostObserved), registry.EvidenceItem{Name: "live_acceptance_G5", Detail: "Controlled stdio MCP server probe verified in live G5."})
		sub.Limitations = nil
	}
	if !slices.ContainsFunc(r.Subtypes, func(s audit.SubtypeRecord) bool { return s.Name == "http" }) {
		r.Subtypes = append(r.Subtypes, audit.SubtypeRecord{Name: "http", Status: audit.StatusUnknown, Limitations: []string{"http MCP transport was not exercised in live G5"}})
	}
}

func fileSHA256(path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func firstNonEmptyStr(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// buildTaskAuditRequirement derives the concrete capability needs for a task's
// requested resources and flags, used by pre-dispatch admission checks.
func buildTaskAuditRequirement(taskID string, requireResume bool, res workflow.ResourceSnapshot) audit.TaskRequirement {
	req := audit.TaskRequirement{TaskID: taskID}
	if requireResume {
		req.Needs = append(req.Needs, audit.TaskCapabilityNeed{Capability: audit.CapSessionResume})
	}
	if res.InstructionsFile != "" {
		req.Needs = append(req.Needs, audit.TaskCapabilityNeed{Capability: audit.CapSystemInstruction, Resource: "instructions"})
	}
	if res.RulesDir != "" {
		req.Needs = append(req.Needs, audit.TaskCapabilityNeed{Capability: audit.CapManagedRules, Resource: "rules"})
	}
	if res.SkillsDir != "" {
		req.Needs = append(req.Needs, audit.TaskCapabilityNeed{Capability: audit.CapManagedSkills, Resource: "skills"})
	}
	if res.MCPEnabled {
		if len(res.MCPTransports) == 0 {
			req.Needs = append(req.Needs, audit.TaskCapabilityNeed{Capability: audit.CapManagedMCP, Resource: "mcp"})
		} else {
			for _, transport := range res.MCPTransports {
				req.Needs = append(req.Needs, audit.TaskCapabilityNeed{Capability: audit.CapManagedMCP, Subtype: transport, Resource: "mcp:" + transport})
			}
		}
	}
	return req
}
