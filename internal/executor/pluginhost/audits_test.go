package pluginhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/audit"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func TestAuditRecordSeparateStorageBindingAndTamperDetection(t *testing.T) {
	source := filepath.Join(t.TempDir(), "src")
	meta := metadata("audit-plugin", "0.1.0")
	writePackage(t, source, meta, responseScript(t, meta))
	store := newTestStore(t)
	installed, err := store.Install(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	reg := store.Registration(installed)
	auth := registry.AuthSelector{Mode: registry.AuthNone}
	cfg := reg.DefaultConfig()
	cli := registry.CLIVersionReport{
		ProbeOK:      true,
		BinaryPath:   "/bin/sh",
		BinarySHA256: strings.Repeat("a", 64),
		Normalized:   "1.0.0",
		Raw:          "1.0.0",
		Status:       registry.CompatibilityVerified,
	}
	vb, err := NewVerificationBinding(*reg.Plugin, cli, cfg, auth)
	if err != nil {
		t.Fatal(err)
	}
	// Persist a legacy verification record first.
	verif := VerificationRecord{
		VerificationBinding: vb,
		Mode:                registry.VerificationOffline,
		VerifiedAt:          time.Now().UTC(),
	}
	for i := 1; i <= 8; i++ {
		verif.Gates = append(verif.Gates, registry.GateResult{ID: "G" + string(rune('0'+i)), Status: registry.GatePassed})
	}
	verif.Summary = registry.SummarizeVerification(verif.Mode, verif.Gates, false)
	if err := store.SaveVerification(t.Context(), reg.Name, verif); err != nil {
		t.Fatal(err)
	}
	verifPath := filepath.Join(store.Dir(), verificationDir, reg.Name+".json")
	verifBefore, err := os.ReadFile(verifPath)
	if err != nil {
		t.Fatal(err)
	}

	// Save separate audit record under .audits/.
	ab := NewAuditBinding(vb, "", installed.Manifest.EffectiveSandboxOwner())
	rec := AuditRecord{
		AuditBinding: ab,
		Capabilities: []audit.CapabilityRecord{
			{
				Capability:     audit.CapCoreExecution,
				Status:         audit.StatusVerified,
				NativeSupport:  audit.NativeSupported,
				PositiveTested: true,
				NegativeTested: true,
				HostObserved:   []registry.EvidenceItem{{Name: "core", Detail: "ok"}},
			},
		},
	}
	if err := store.SaveAudit(t.Context(), reg.Name, rec); err != nil {
		t.Fatalf("SaveAudit: %v", err)
	}

	// Legacy .verifications file must NOT have been mutated in place.
	verifAfter, err := os.ReadFile(verifPath)
	if err != nil || string(verifAfter) != string(verifBefore) {
		t.Fatalf("legacy verification file changed after SaveAudit")
	}

	// BoundAudit matches exact binding.
	loaded, err := store.BoundAudit(t.Context(), reg.Name, ab)
	if err != nil {
		t.Fatalf("BoundAudit: %v", err)
	}
	if ok, reason := loaded.ValidateBinding(ab); !ok {
		t.Fatalf("expected valid audit binding, got %q", reason)
	}

	// Changing policy digest or catalog version makes binding stale without mutating history.
	changedPolicy := ab
	changedPolicy.PolicyDigest = strings.Repeat("f", 64)
	if ok, reason := loaded.ValidateBinding(changedPolicy); ok || !strings.Contains(reason, "policy") {
		t.Fatalf("expected policy change to stale audit binding, got ok=%v reason=%q", ok, reason)
	}

	changedCatalog := ab
	changedCatalog.CatalogVersion = "csm-cap-catalog-v2"
	if ok, reason := loaded.ValidateBinding(changedCatalog); ok || !strings.Contains(reason, "catalog") {
		t.Fatalf("expected catalog change to stale audit binding, got ok=%v reason=%q", ok, reason)
	}

	// Tampering with stored audit JSON fails checksum verification.
	auditPath := filepath.Join(store.Dir(), auditDir, reg.Name+".json")
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	obj["catalog_version"] = "tampered-v99"
	tampered, _ := json.Marshal(obj)
	if err := os.WriteFile(auditPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadAudit(t.Context(), reg.Name); err == nil {
		t.Fatal("expected tampered audit record to be rejected")
	}

	// Discover still skips .audits directory.
	plugins, diags, err := store.Discover(t.Context())
	if err != nil || len(diags) != 0 || len(plugins) != 1 || plugins[0].Manifest.Name != reg.Name {
		t.Fatalf("unexpected discover result with .audits present: plugins=%d diags=%+v err=%v", len(plugins), diags, err)
	}
	_ = cepp.ProtocolVersion
}
