package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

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

func bindFixtureAudit(t *testing.T, dir, name string) {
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
		completeCaps = append(completeCaps, audit.CapabilityRecord{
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
