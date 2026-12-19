package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/executor/audit"
	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func TestExecutorsAuditReadOnlyAndBriefSummary(t *testing.T) {
	binary := buildCSM(t)
	source := buildCEPPPackage(t, "-ldflags", "-X main.fixtureProfile=native")
	t.Setenv("HOME", t.TempDir())
	useEmptyCLIConfig(t)
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	t.Setenv("CSM_PLUGINS_DIR", pluginsDir)
	t.Setenv("CSM_STATE_DIR", t.TempDir())

	store, err := pluginhost.New(pluginsDir)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := store.Install(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	reg := store.Registration(installed)
	auth := registry.AuthSelector{Mode: registry.AuthNativeAmbient}
	pinned, err := prepareExecutorRun(t.Context(), reg, reg.DefaultConfig(), auth, "", "")
	if err != nil {
		t.Fatal(err)
	}
	cli := reg.ProbeVersion(t.Context(), pinned.Config)
	vb, err := pluginhost.NewVerificationBinding(*reg.Plugin, cli, pinned.Config, pinned.Auth)
	if err != nil {
		t.Fatal(err)
	}

	// Save ONLY a legacy passing G1-G8 verification record (no .audits/).
	verif := pluginhost.VerificationRecord{
		VerificationBinding: vb,
		Mode:                registry.VerificationLive,
		VerifiedAt:          time.Now().UTC(),
	}
	for i := 1; i <= 8; i++ {
		verif.Gates = append(verif.Gates, registry.GateResult{ID: "G" + string(rune('0'+i)), Status: registry.GatePassed})
	}
	verif.Gates[6].Checks = []registry.GateCheck{{Name: registry.LiveAuthProbeCheck, Status: registry.GatePassed}}
	verif.Summary = registry.SummarizeVerification(verif.Mode, verif.Gates, true)
	if err := store.SaveVerification(t.Context(), reg.Name, verif); err != nil {
		t.Fatal(err)
	}

	// 1. Read-only `csm executors audit` on legacy-only record:
	//    Contract & BasicUsable pass, Completeness FAILS (pending_audit).
	var legacyAudit audit.Report
	runProcessDiscovery(t, binary, 0, &legacyAudit, "executors", "audit", reg.Name, "--auth-mode", string(auth.Mode))
	if !legacyAudit.Contract.OK || !legacyAudit.Completeness.BasicUsable {
		t.Fatalf("expected legacy verified plugin to be basic usable, got %+v", legacyAudit)
	}
	if legacyAudit.Completeness.OK || legacyAudit.Completeness.AuditStatus != "pending_audit" ||
		legacyAudit.Completeness.Status != audit.CompletenessBasicUsableOnly {
		t.Fatalf("legacy summary.ok must not imply completeness: %+v", legacyAudit.Completeness)
	}

	// 2. Read-only `csm executors list --brief` reflects audit status without launching plugin.
	var brief struct {
		Executors []briefExecutor `json:"executors"`
	}
	runProcessDiscovery(t, binary, 0, &brief, "executors", "list", "--brief")
	foundBrief := false
	for _, item := range brief.Executors {
		if item.Name == reg.Name {
			foundBrief = true
			if item.Audit == nil || item.Audit.CompletenessOK || item.Audit.AuditStatus != "pending_audit" {
				t.Fatalf("unexpected brief audit summary: %+v", item.Audit)
			}
		}
	}
	if !foundBrief {
		t.Fatalf("plugin %s not found in brief list", reg.Name)
	}

	// 3. Save complete audit evidence bound to exact verification binding, then re-audit.
	bindFixtureAudit(t, pluginsDir, reg.Name)
	var fullAudit audit.Report
	runProcessDiscovery(t, binary, 0, &fullAudit, "executors", "audit", reg.Name, "--auth-mode", string(auth.Mode))
	if !fullAudit.Completeness.BasicUsable || !fullAudit.Completeness.OK || fullAudit.Completeness.Status != audit.CompletenessComplete {
		t.Fatalf("expected complete audit after saving valid evidence, got %+v", fullAudit.Completeness)
	}

	// 4. `csm executors audit --evidence <file>` evaluates candidate evidence read-only.
	candPath := filepath.Join(t.TempDir(), "candidate.json")
	candData, _ := json.Marshal(auditEvidenceFile{
		CatalogVersion: audit.CatalogVersion,
		Capabilities: []audit.CapabilityRecord{
			{
				Capability:    audit.CapManagedSkills,
				Status:        audit.StatusUnimplemented,
				NativeSupport: audit.NativeSupported,
			},
		},
	})
	if err := os.WriteFile(candPath, candData, 0o600); err != nil {
		t.Fatal(err)
	}
	var candAudit audit.Report
	runProcessDiscovery(t, binary, 0, &candAudit, "executors", "audit", reg.Name, "--auth-mode", string(auth.Mode), "--evidence", candPath)
	if candAudit.Completeness.OK {
		t.Fatalf("candidate evidence with missing capabilities must not pass completeness: %+v", candAudit.Completeness)
	}
}

func bindFixtureAudit(t *testing.T, dir, name string, transports ...string) {
	t.Helper()
	store, err := pluginhost.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := store.Inspect(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.LoadVerification(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	vb := record.VerificationBinding
	reg := store.Registration(installed)
	cli := record.CLIVersion
	var completeCaps []audit.CapabilityRecord
	for _, item := range audit.DefaultCatalog() {
		declared, hasBit := audit.AdapterDeclares(reg, item.ID)
		if hasBit && !declared {
			completeCaps = append(completeCaps, audit.CapabilityRecord{
				Capability:    item.ID,
				Status:        audit.StatusUnsupported,
				NativeSupport: audit.NativeUnsupported,
				NativeEvidence: []audit.EvidenceRef{{
					TargetVersion: cli.Normalized, Source: "cli_help", Detail: "not supported natively",
				}},
			})
			continue
		}
		var probes []string
		switch item.ID {
		case audit.CapManagedSkills:
			probes = item.Subtypes
		case audit.CapManagedMCP:
			probes = transports
		}
		var subtypes []audit.SubtypeRecord
		for _, probe := range probes {
			subtypes = append(subtypes, audit.SubtypeRecord{
				Name: probe, Status: audit.StatusVerified, PositiveTested: true, NegativeTested: true, LiveVerified: true,
				HostObserved: []registry.EvidenceItem{{Name: probe, Detail: "controlled fixture"}},
			})
		}
		completeCaps = append(completeCaps, audit.CapabilityRecord{
			Subtypes:        subtypes,
			Capability:      item.ID,
			Status:          audit.StatusVerified,
			NativeSupport:   audit.NativeSupported,
			AdapterDeclared: true,
			PositiveTested:  true,
			NegativeTested:  true,
			LiveVerified:    true,
			HostObserved:    []registry.EvidenceItem{{Name: "probe", Detail: "verified"}},
			VerifiedAt:      time.Now().UTC(),
		})
	}
	digest := ""
	if pol, err := store.LatestPolicy(t.Context(), name); err == nil && pol.Status == "valid" {
		digest = pol.SHA256
	}
	ab := pluginhost.NewAuditBinding(vb, digest, installed.Manifest.EffectiveSandboxOwner())
	if err := store.SaveAudit(t.Context(), reg.Name, pluginhost.AuditRecord{
		AuditBinding: ab,
		Capabilities: completeCaps,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDeriveLiveGateAuditCapabilities(t *testing.T) {
	reg := registry.Registration{
		Name: "test-live",
		Capabilities: executor.Capabilities{
			SystemInstruction: true,
			ManagedRules:      true,
			ManagedSkills:     true,
			ManagedMCP:        true,
			SessionResume:     true,
		},
	}
	report := acceptance.Report{
		Mode: registry.VerificationLive,
		Summary: registry.VerificationSummary{
			OK: true,
		},
		Gates: []registry.GateResult{
			{ID: "G1", Status: registry.GatePassed},
			{ID: "G2", Status: registry.GatePassed},
			{ID: "G3", Status: registry.GatePassed},
			{ID: "G4", Status: registry.GatePassed},
			{ID: "G5", Status: registry.GatePassed},
			{ID: "G6", Status: registry.GatePassed},
			{ID: "G7", Status: registry.GatePassed},
			{ID: "G8", Status: registry.GatePassed},
		},
	}
	caps := deriveLiveGateAuditCapabilities(reg, report)
	byID := make(map[string]audit.CapabilityRecord, len(caps))
	for _, rec := range caps {
		byID[rec.Capability] = rec
	}
	for _, id := range []string{
		audit.CapCoreExecution,
		audit.CapIsolationPermissions,
		audit.CapSystemInstruction,
		audit.CapManagedRules,
		audit.CapManagedSkills,
		audit.CapSessionResume,
	} {
		rec, ok := byID[id]
		if !ok || rec.Status != audit.StatusVerified || !rec.LiveVerified {
			t.Fatalf("expected %s to be VERIFIED+LiveVerified, got %+v", id, rec)
		}
	}
	mcpRec := byID[audit.CapManagedMCP]
	if len(mcpRec.Subtypes) != 2 || mcpRec.Subtypes[0].Name != "stdio" || mcpRec.Subtypes[0].Status != audit.StatusVerified || mcpRec.Subtypes[1].Name != "http" || mcpRec.Subtypes[1].Status != audit.StatusUnknown {
		t.Fatalf("unexpected managed_mcp subtypes: %+v", mcpRec.Subtypes)
	}
	for _, id := range []string{audit.CapModelDiscovery, audit.CapPausedLimit} {
		if rec := byID[id]; rec.Status != audit.StatusUnknown {
			t.Fatalf("expected unexercised %s to remain UNKNOWN, got %+v", id, rec)
		}
	}
}

func TestAuditEvidenceRejectsAmbiguousRecords(t *testing.T) {
	row := map[string]any{"capability": "managed_mcp", "status": "VERIFIED"}
	sub := map[string]any{"name": "stdio", "status": "VERIFIED"}
	for _, input := range []any{
		map[string]any{"capabilities": []any{row, row}},
		map[string]any{"capabilities": []any{map[string]any{"capability": "managed_mcp", "status": "UNKNOWN", "subtypes": []any{sub, sub}}}},
		map[string]any{"capabilities": []any{row}, "typo": true},
		map[string]any{"capabilities": []any{map[string]any{"capability": "managed_mcp", "status": "VERIFIED", "untested": true}}},
	} {
		if _, err := readAuditEvidenceFile(writeJSONTemp(t, input)); err == nil {
			t.Fatalf("accepted ambiguous audit file: %v", input)
		}
	}
}

func TestLivePromotionPreservesEvidence(t *testing.T) {
	reg := registry.Registration{Capabilities: executor.Capabilities{ManagedMCP: true, ManagedSkills: true}}
	report := acceptance.Report{Mode: registry.VerificationLive, Summary: registry.VerificationSummary{OK: true}, Gates: []registry.GateResult{{ID: "G5", Status: registry.GatePassed}}}
	in := []audit.CapabilityRecord{
		{Capability: audit.CapManagedMCP, Status: audit.StatusUnknown, Subtypes: []audit.SubtypeRecord{
			{Name: "stdio", Status: audit.StatusUnknown}, {Name: "http", Status: audit.StatusFailed},
		}},
		{Capability: audit.CapManagedSkills, Status: audit.StatusFailed},
		{Capability: audit.CapManagedRules, Status: audit.StatusUnknown},
	}
	got := promoteLiveGateCapabilities(in, reg, report)
	if got[0].NegativeTested || got[0].Subtypes[0].NegativeTested || got[0].Subtypes[0].Status != audit.StatusVerified || got[0].Subtypes[1].Status != audit.StatusFailed || got[1].Status != audit.StatusFailed || got[2].Status != audit.StatusUnknown || in[0].Subtypes[0].Status != audit.StatusUnknown {
		t.Fatalf("unexpected promotion: %+v (original %+v)", got, in)
	}
}
