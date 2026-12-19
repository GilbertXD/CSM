package audit_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/executor/audit"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

// syntheticAdapter builds a controlled non-simulated Registration whose
// acceptance run passes G1-G8 offline under ControlledOffline=true.
func syntheticAdapter(t *testing.T, name string, caps executor.Capabilities, usage executor.Usage) registry.Registration {
	t.Helper()
	bin := filepath.Join(t.TempDir(), name+"-cli")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 1.0.0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return registry.Registration{
		Name:   name,
		Source: "plugin",
		Plugin: &registry.PluginMetadata{
			PluginVersion:   "0.1.0",
			ProtocolVersion: cepp.ProtocolVersion,
			ManifestSHA256:  strings.Repeat("a", 64),
			EntryPath:       bin,
			EntrySHA256:     strings.Repeat("b", 64),
		},
		Summary:      "Synthetic adapter for A0/A1 verification",
		Capabilities: caps,
		AuthContract: registry.AuthContract{
			SupportedModes: []registry.AuthMode{registry.AuthNone},
			DefaultMode:    registry.AuthNone,
		},
		EnvironmentContract: registry.EnvironmentContract{
			StandardProfile:       registry.StandardEnvironmentProfile,
			Mechanism:             registry.IsolationConfigHomeRedirect,
			PreservesNativeTools:  true,
			ProtectedHostPaths:    []string{"~/.synthetic"},
			ConfigRedirectEnvVars: []string{"SYNTHETIC_HOME"},
		},
		SecurityDefaults: executor.SecurityBoundary{
			SandboxMode:  "configured",
			ApprovalMode: "auto",
		},
		VersionSupport: registry.VersionSupport{
			VerifiedVersions: []string{"1.0.0"},
		},
		DefaultConfig:  func() json.RawMessage { return json.RawMessage(`{}`) },
		ValidateConfig: func(raw json.RawMessage) (json.RawMessage, error) { return raw, nil },
		InspectLocal: func(raw json.RawMessage, auth registry.AuthSelector) registry.LocalInspection {
			return registry.LocalInspection{
				Binary: registry.BinaryInfo{Available: true, ResolvedPath: bin, Source: "fixture"},
				AuthPrerequisites: registry.AuthPrerequisites{
					ResolvedMode:          registry.AuthNone,
					SupportedModes:        []registry.AuthMode{registry.AuthNone},
					IsolationCompatible:   true,
					LocalPrerequisitesMet: true,
				},
				EffectiveConfig: raw,
			}
		},
		Check: func(_ context.Context, req registry.CheckRequest) registry.ReadinessReport {
			return registry.ReadinessReport{
				OK:       true,
				Executor: name,
				AuthVerification: registry.AuthVerification{
					Level:    registry.AuthVerifyNotApplicable,
					AuthMode: registry.AuthNone,
				},
				AuthPrerequisites: registry.AuthPrerequisites{
					ResolvedMode:          registry.AuthNone,
					SupportedModes:        []registry.AuthMode{registry.AuthNone},
					IsolationCompatible:   true,
					LocalPrerequisitesMet: true,
				},
			}
		},
		ProbeVersion: func(context.Context, json.RawMessage) registry.CLIVersionReport {
			return registry.CLIVersionReport{
				ProbeOK:      true,
				BinaryPath:   bin,
				BinarySHA256: strings.Repeat("c", 64),
				Raw:          "1.0.0",
				Normalized:   "1.0.0",
				Status:       registry.CompatibilityVerified,
			}
		},
		VerifyContract: func(context.Context) error { return nil },
		VerifyFixtures: func(_ context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
			return registry.VerifyFixturesResult{
				CanaryFiles:       []cepp.CanaryFileSpec{{Path: ".synthetic/config", Content: req.CanaryToken}},
				StartupConfigPath: ".synthetic/config",
				NativeToolPrompt:  "copy input to output",
			}, nil
		},
		Build: func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
			home, _ := os.UserHomeDir()
			if err := opts.Auth.ValidateAgainst(
				registry.AuthContract{SupportedModes: []registry.AuthMode{registry.AuthNone}, DefaultMode: registry.AuthNone},
				home,
				registry.EnvironmentContract{StandardProfile: registry.StandardEnvironmentProfile, Mechanism: registry.IsolationConfigHomeRedirect, PreservesNativeTools: true, ProtectedHostPaths: []string{"~/.synthetic"}, ConfigRedirectEnvVars: []string{"SYNTHETIC_HOME"}},
			); err != nil {
				return nil, err
			}
			return syntheticExec{name: name, caps: caps, usage: usage}, nil
		},
	}
}

type syntheticExec struct {
	name  string
	caps  executor.Capabilities
	usage executor.Usage
}

func (s syntheticExec) Name() string                        { return s.name }
func (s syntheticExec) Capabilities() executor.Capabilities { return s.caps }
func (s syntheticExec) Preflight(context.Context, executor.PreflightRequest) error {
	return nil
}
func (s syntheticExec) Execute(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	if err := executor.ValidateExecutionPolicy(s.caps, req); err != nil {
		return executor.ExecuteResult{
			Outcome:     executor.OutcomePolicyUnsupported,
			FailureKind: executor.FailurePolicyUnsupported,
			Observed:    executor.ObservedExecution{ExitCode: -1},
		}, err
	}
	if strings.Contains(req.Prompt, acceptance.NativeToolTask) {
		data, err := os.ReadFile(filepath.Join(req.Workspace, acceptance.WorkspaceInput))
		if err != nil {
			return executor.ExecuteResult{Outcome: executor.OutcomeFailed, FailureKind: executor.FailureExecutionError}, err
		}
		if err := os.WriteFile(filepath.Join(req.Workspace, acceptance.WorkspaceOutput), data, 0o600); err != nil {
			return executor.ExecuteResult{Outcome: executor.OutcomeFailed, FailureKind: executor.FailureExecutionError}, err
		}
	}
	return executor.ExecuteResult{
		OK:       true,
		Executor: s.name,
		Outcome:  executor.OutcomeCompleted,
		Output:   &executor.AgentOutput{Text: "ok"},
		Observed: executor.ObservedExecution{
			StepID:   req.StepID,
			ExitCode: 0,
			Session:  executor.SessionRef{Executor: s.name, EnvID: req.Session.EnvID, Action: req.Session.Action},
			Usage:    s.usage,
		},
	}, nil
}

func syntheticSessionRun(_ context.Context, req acceptance.SessionRunRequest) (acceptance.SessionRun, error) {
	if err := os.MkdirAll(req.Root, 0o700); err != nil {
		return acceptance.SessionRun{}, err
	}
	seq := 0
	return acceptance.SessionRun{
		Allocate: func(_ context.Context, ref executor.SessionRef) (acceptance.Step, error) {
			seq++
			envID := ref.EnvID
			if envID == "" {
				envID = "env-00" + string(rune('0'+seq))
			}
			stepID := "step-00" + string(rune('0'+seq))
			stepDir := filepath.Join(req.Root, stepID)
			sessDir := filepath.Join(req.Root, "sessions", envID)
			cfgDir := filepath.Join(req.Root, "config")
			for _, d := range []string{stepDir, sessDir, cfgDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					return acceptance.Step{}, err
				}
			}
			return acceptance.Step{
				ID:    stepID,
				EnvID: envID,
				Dirs: executor.ExecutionDirs{
					InstanceConfigDir: cfgDir,
					SessionDataDir:    sessDir,
					StepArtifactDir:   stepDir,
				},
			}, nil
		},
		Cleanup: func(context.Context) error { return acceptance.ErrCleanupLocked },
		Close:   func() error { return nil },
	}, nil
}

// A0 Failure Sample 1:
// An adapter omits ManagedSkills (and all other assembly capabilities) even
// though the target CLI natively supports Skills. Legacy G5 passes with
// "executor declares no managed assembly capabilities" and legacy summary.ok
// is true, but the A1 three-layer audit reports BasicUsable=true and
// Completeness.OK=false with managed_skills=UNIMPLEMENTED.
func TestA0FailureSample_OmittedSkillPassesLegacyG5BlockedByCompletenessAudit(t *testing.T) {
	reg := syntheticAdapter(t, "omitted-skill", executor.Capabilities{
		ManagedSkills: false, // Omitted despite native CLI support!
	}, executor.Usage{Known: true, InputTokens: 100, OutputTokens: 20, TotalTokens: 120})

	legacy := acceptance.Run(t.Context(), acceptance.Request{
		Registration:      reg,
		Mode:              registry.VerificationOffline,
		ControlledOffline: true,
		NewSessionRun:     syntheticSessionRun,
	})
	// Reproduce A0 failure sample: legacy G5 passes with no assembly declarations,
	// and legacy summary.ok is true.
	if !legacy.Summary.OK {
		t.Fatalf("expected legacy G1-G8 offline controlled acceptance to pass, got %+v", legacy.Summary)
	}
	if legacy.Gates[4].Status != registry.GatePassed || !strings.Contains(legacy.Gates[4].VerifiedScope, "declares no managed assembly") {
		t.Fatalf("expected legacy G5 pass on empty assembly declaration, got %+v", legacy.Gates[4])
	}

	// Now evaluate with A1 three-layer audit:
	// Case A: Native investigation found Skills are natively supported -> UNIMPLEMENTED.
	reportWithNative := audit.Evaluate(audit.Input{
		Registration: reg,
		EnvStatus:    registry.VerificationStatus{Status: "valid", Mode: legacy.Mode, OK: true},
		Legacy: &audit.LegacyVerificationInput{
			Mode:         legacy.Mode,
			Summary:      legacy.Summary,
			Gates:        legacy.Gates,
			BindingValid: true,
		},
		AuditRecordPresent: true,
		AuditBindingValid:  true,
		CatalogVersion:     audit.CatalogVersion,
		Evidence: []audit.CapabilityRecord{
			{
				Capability:     audit.CapCoreExecution,
				Status:         audit.StatusVerified,
				NativeSupport:  audit.NativeSupported,
				PositiveTested: true,
				NegativeTested: true,
				HostObserved:   []registry.EvidenceItem{{Name: "core", Detail: "passed"}},
			},
			{
				Capability:     audit.CapIsolationPermissions,
				Status:         audit.StatusVerified,
				NativeSupport:  audit.NativeSupported,
				PositiveTested: true,
				NegativeTested: true,
				HostObserved:   []registry.EvidenceItem{{Name: "isolation", Detail: "passed"}},
			},
			{
				Capability:    audit.CapManagedSkills,
				Status:        audit.StatusUnimplemented,
				NativeSupport: audit.NativeSupported,
				NativeEvidence: []audit.EvidenceRef{{
					TargetVersion: "1.0.0", Source: "cli_help", Detail: "--skills-dir supported natively",
				}},
			},
		},
	})
	if !reportWithNative.Completeness.BasicUsable {
		t.Fatalf("expected BasicUsable=true, got %+v", reportWithNative.Completeness)
	}
	if reportWithNative.Completeness.OK {
		t.Fatalf("omitted native skill must block Completeness.OK: %+v", reportWithNative.Completeness)
	}
	if reportWithNative.Completeness.Status != audit.CompletenessBasicUsableOnly {
		t.Fatalf("status = %q, want %q", reportWithNative.Completeness.Status, audit.CompletenessBasicUsableOnly)
	}
	if !slices.Contains(reportWithNative.Completeness.Unimplemented, audit.CapManagedSkills) {
		t.Fatalf("expected managed_skills in Unimplemented, got %+v", reportWithNative.Completeness)
	}

	// Case B: Legacy-only record with NO audit evidence -> BasicUsable=true, Completeness.OK=false,
	// and legacy G5 must NOT produce any VERIFIED resource capability.
	reportLegacyOnly := audit.Evaluate(audit.Input{
		Registration: reg,
		EnvStatus:    registry.VerificationStatus{Status: "valid", Mode: legacy.Mode, OK: true},
		Legacy: &audit.LegacyVerificationInput{
			Mode:         legacy.Mode,
			Summary:      legacy.Summary,
			Gates:        legacy.Gates,
			BindingValid: true,
		},
	})
	if !reportLegacyOnly.Completeness.BasicUsable || reportLegacyOnly.Completeness.OK {
		t.Fatalf("legacy-only record must be BasicUsable=true, Completeness.OK=false: %+v", reportLegacyOnly.Completeness)
	}
	if reportLegacyOnly.Completeness.AuditStatus != "pending_audit" {
		t.Fatalf("audit_status = %q, want pending_audit", reportLegacyOnly.Completeness.AuditStatus)
	}
	for _, capID := range []string{audit.CapSystemInstruction, audit.CapManagedRules, audit.CapManagedSkills, audit.CapManagedMCP} {
		if slices.Contains(reportLegacyOnly.Completeness.Verified, capID) {
			t.Fatalf("legacy G5 must not mark %s as VERIFIED", capID)
		}
	}
}

// A0 Failure Sample 2:
// An adapter returns Usage.Known=false (no trustworthy token counts).
// Legacy G1-G8 still pass with summary.ok=true, while A1 completeness audit
// blocks Completeness.OK because usage_accounting is UNKNOWN/UNIMPLEMENTED.
func TestA0FailureSample_MissingUsagePassesLegacyAcceptanceBlockedByCompletenessAudit(t *testing.T) {
	reg := syntheticAdapter(t, "missing-usage", executor.Capabilities{}, executor.Usage{Known: false})

	legacy := acceptance.Run(t.Context(), acceptance.Request{
		Registration:      reg,
		Mode:              registry.VerificationOffline,
		ControlledOffline: true,
		NewSessionRun:     syntheticSessionRun,
	})
	if !legacy.Summary.OK {
		t.Fatalf("expected legacy G1-G8 acceptance to pass even with Usage.Known=false, got %+v", legacy.Summary)
	}

	report := audit.Evaluate(audit.Input{
		Registration: reg,
		EnvStatus:    registry.VerificationStatus{Status: "valid", Mode: legacy.Mode, OK: true},
		Legacy: &audit.LegacyVerificationInput{
			Mode:         legacy.Mode,
			Summary:      legacy.Summary,
			Gates:        legacy.Gates,
			BindingValid: true,
		},
		AuditRecordPresent: true,
		AuditBindingValid:  true,
		CatalogVersion:     audit.CatalogVersion,
		Evidence: []audit.CapabilityRecord{
			{
				Capability:     audit.CapCoreExecution,
				Status:         audit.StatusVerified,
				NativeSupport:  audit.NativeSupported,
				PositiveTested: true,
				NegativeTested: true,
				HostObserved:   []registry.EvidenceItem{{Name: "core", Detail: "passed"}},
			},
			{
				Capability:     audit.CapIsolationPermissions,
				Status:         audit.StatusVerified,
				NativeSupport:  audit.NativeSupported,
				PositiveTested: true,
				NegativeTested: true,
				HostObserved:   []registry.EvidenceItem{{Name: "isolation", Detail: "passed"}},
			},
			{
				Capability:    audit.CapUsageAccounting,
				Status:        audit.StatusUnknown,
				NativeSupport: audit.NativeUnknown,
				Limitations:   []string{"adapter reports usage.known=false"},
			},
		},
	})
	if !report.Completeness.BasicUsable {
		t.Fatalf("expected BasicUsable=true, got %+v", report.Completeness)
	}
	if report.Completeness.OK {
		t.Fatalf("missing trustworthy usage must block Completeness.OK: %+v", report.Completeness)
	}
	if !slices.Contains(report.Completeness.Unknown, audit.CapUsageAccounting) {
		t.Fatalf("expected usage_accounting in Unknown, got %+v", report.Completeness.Unknown)
	}
}

func TestA1AntiForgeryAndSixStatuses(t *testing.T) {
	reg := syntheticAdapter(t, "strict-check", executor.Capabilities{
		SystemInstruction: true,
		ManagedSkills:     true,
		ManagedMCP:        true,
	}, executor.Usage{Known: true, InputTokens: 10, OutputTokens: 5, TotalTokens: 15})
	reg.Simulated = true // Allow offline completeness testing without live flag.

	// Build a complete, valid set of evidence for every catalog entry first.
	completeEvidence := func() []audit.CapabilityRecord {
		var out []audit.CapabilityRecord
		for _, item := range audit.DefaultCatalog() {
			declared, hasBit := audit.AdapterDeclares(reg, item.ID)
			if hasBit && !declared {
				out = append(out, audit.CapabilityRecord{
					Capability:    item.ID,
					Status:        audit.StatusUnsupported,
					NativeSupport: audit.NativeUnsupported,
					NativeEvidence: []audit.EvidenceRef{{
						TargetVersion: "1.0.0", Source: "cli_help", Detail: "not supported by target CLI",
					}},
				})
				continue
			}
			rec := audit.CapabilityRecord{
				Capability:      item.ID,
				Status:          audit.StatusVerified,
				NativeSupport:   audit.NativeSupported,
				AdapterDeclared: true,
				PositiveTested:  true,
				NegativeTested:  true,
				LiveVerified:    true,
				HostObserved:    []registry.EvidenceItem{{Name: "test", Detail: "verified"}},
				VerifiedAt:      time.Now().UTC(),
			}
			if item.ID == audit.CapManagedSkills {
				for _, name := range item.Subtypes {
					rec.Subtypes = append(rec.Subtypes, audit.SubtypeRecord{
						Name: name, Status: audit.StatusVerified, PositiveTested: true, NegativeTested: true,
						HostObserved: []registry.EvidenceItem{{Name: name, Detail: "fixture"}},
					})
				}
			}
			if item.ID == audit.CapManagedMCP {
				rec.Subtypes = []audit.SubtypeRecord{
					{
						Name: "stdio", Status: audit.StatusVerified, PositiveTested: true, NegativeTested: true, LiveVerified: true,
					},
					{
						Name: "http", Status: audit.StatusRestricted,
						RestrictionEvidence: &audit.RestrictionEvidence{
							Conflict:              "offline sandbox blocks HTTP MCP",
							UnsatisfiedConditions: []string{"loopback-only transport enforcement"},
							EvaluatedAlternatives: []string{"stdio local bridge"},
						},
					},
				}
			}
			out = append(out, rec)
		}
		return out
	}

	// 1. Valid complete report passes AND highlights UNSUPPORTED/RESTRICTED limitations.
	full := audit.Evaluate(audit.Input{
		Registration:       reg,
		EnvStatus:          registry.VerificationStatus{Status: "valid", Mode: registry.VerificationOffline, OK: true},
		AuditRecordPresent: true,
		AuditBindingValid:  true,
		CatalogVersion:     audit.CatalogVersion,
		Evidence:           completeEvidence(),
	})
	if !full.Completeness.BasicUsable || !full.Completeness.OK || full.Completeness.Status != audit.CompletenessComplete {
		t.Fatalf("expected complete verdict, got %+v", full.Completeness)
	}
	if len(full.Completeness.HighlightedLimitations) == 0 {
		t.Fatalf("complete report must still highlight UNSUPPORTED/RESTRICTED limitations")
	}

	// 2. Unsubstantiated UNSUPPORTED (or G8-only evidence) is downgraded to UNKNOWN -> blocks completeness.
	ev := completeEvidence()
	for i := range ev {
		if ev[i].Capability == audit.CapManagedRules {
			ev[i].NativeEvidence = []audit.EvidenceRef{{TargetVersion: "1.0.0", Source: "legacy_g8", Detail: "rejected in G8"}}
		}
	}
	badUnsup := audit.Evaluate(audit.Input{
		Registration:       reg,
		EnvStatus:          registry.VerificationStatus{Status: "valid", Mode: registry.VerificationOffline, OK: true},
		AuditRecordPresent: true,
		AuditBindingValid:  true,
		CatalogVersion:     audit.CatalogVersion,
		Evidence:           ev,
	})
	if badUnsup.Completeness.OK || !slices.Contains(badUnsup.Completeness.Unknown, audit.CapManagedRules) {
		t.Fatalf("G8-only UNSUPPORTED must downgrade to UNKNOWN: %+v", badUnsup.Completeness)
	}

	// 3. Unsubstantiated RESTRICTED (missing alternatives) is downgraded to UNKNOWN.
	ev = completeEvidence()
	for i := range ev {
		if ev[i].Capability == audit.CapManagedRules {
			ev[i].Status = audit.StatusRestricted
			ev[i].RestrictionEvidence = &audit.RestrictionEvidence{Conflict: "blocked"} // missing conditions & alternatives
		}
	}
	badRestr := audit.Evaluate(audit.Input{
		Registration:       reg,
		EnvStatus:          registry.VerificationStatus{Status: "valid", Mode: registry.VerificationOffline, OK: true},
		AuditRecordPresent: true,
		AuditBindingValid:  true,
		CatalogVersion:     audit.CatalogVersion,
		Evidence:           ev,
	})
	if badRestr.Completeness.OK || !slices.Contains(badRestr.Completeness.Unknown, audit.CapManagedRules) {
		t.Fatalf("unsubstantiated RESTRICTED must downgrade to UNKNOWN: %+v", badRestr.Completeness)
	}

	// 4. Empty test set (PositiveTested=false) cannot be VERIFIED.
	ev = completeEvidence()
	for i := range ev {
		if ev[i].Capability == audit.CapManagedSkills {
			ev[i].PositiveTested = false
		}
	}
	emptyTest := audit.Evaluate(audit.Input{
		Registration:       reg,
		EnvStatus:          registry.VerificationStatus{Status: "valid", Mode: registry.VerificationOffline, OK: true},
		AuditRecordPresent: true,
		AuditBindingValid:  true,
		CatalogVersion:     audit.CatalogVersion,
		Evidence:           ev,
	})
	if emptyTest.Completeness.OK || !slices.Contains(emptyTest.Completeness.Unknown, audit.CapManagedSkills) {
		t.Fatalf("empty test set must not be VERIFIED: %+v", emptyTest.Completeness)
	}

	// 5. Mandatory capability cannot be exempted (RESTRICTED/UNSUPPORTED -> FAILED & BasicUsable=false).
	ev = completeEvidence()
	for i := range ev {
		if ev[i].Capability == audit.CapIsolationPermissions {
			ev[i].Status = audit.StatusRestricted
			ev[i].RestrictionEvidence = &audit.RestrictionEvidence{
				Conflict:              "no sandbox",
				UnsatisfiedConditions: []string{"fs"},
				EvaluatedAlternatives: []string{"none"},
			}
		}
	}
	mandatoryFail := audit.Evaluate(audit.Input{
		Registration:       reg,
		EnvStatus:          registry.VerificationStatus{Status: "valid", Mode: registry.VerificationOffline, OK: true},
		AuditRecordPresent: true,
		AuditBindingValid:  true,
		CatalogVersion:     audit.CatalogVersion,
		Evidence:           ev,
	})
	if mandatoryFail.Completeness.BasicUsable || mandatoryFail.Completeness.OK || mandatoryFail.Completeness.Status != audit.CompletenessNotUsable {
		t.Fatalf("mandatory capability exemption must fail basic usability: %+v", mandatoryFail.Completeness)
	}

	// 6. Stale binding invalidates capabilities to UNKNOWN.
	stale := audit.Evaluate(audit.Input{
		Registration:       reg,
		EnvStatus:          registry.VerificationStatus{Status: "valid", Mode: registry.VerificationOffline, OK: true},
		AuditRecordPresent: true,
		AuditBindingValid:  false,
		AuditBindingReason: "CLI binary SHA-256 changed",
		CatalogVersion:     audit.CatalogVersion,
		Evidence:           completeEvidence(),
	})
	if stale.Completeness.OK || stale.Completeness.AuditStatus != "stale" || len(stale.Completeness.Verified) != 0 {
		t.Fatalf("stale audit binding must invalidate capabilities: %+v", stale.Completeness)
	}

	// 7. Task admission checks per-capability & per-subtype and suggests alternatives without silent downgrade.
	admitStdio := audit.AdmitTask(full, audit.TaskRequirement{
		TaskID: "task-mcp-stdio",
		Needs:  []audit.TaskCapabilityNeed{{Capability: audit.CapManagedMCP, Subtype: "stdio", Resource: "mcp/local"}},
	}, nil)
	if !admitStdio.Allowed {
		t.Fatalf("expected stdio MCP to be admitted, got %+v", admitStdio)
	}

	admitHTTP := audit.AdmitTask(full, audit.TaskRequirement{
		TaskID: "task-mcp-http",
		Needs:  []audit.TaskCapabilityNeed{{Capability: audit.CapManagedMCP, Subtype: "http", Resource: "mcp/remote"}},
	}, nil)
	if admitHTTP.Allowed || len(admitHTTP.Violations) != 1 || admitHTTP.Violations[0].Status != audit.StatusRestricted {
		t.Fatalf("expected restricted http MCP to be rejected before dispatch, got %+v", admitHTTP)
	}
}

func TestTaskAdmissionNeedsBoundEvidence(t *testing.T) {
	reg := syntheticAdapter(t, "admission", executor.Capabilities{ManagedSkills: true, ManagedMCP: true}, executor.Usage{})
	observed := []registry.EvidenceItem{{Name: "fixture", Detail: "verified"}}
	sub := func(name string) audit.SubtypeRecord {
		return audit.SubtypeRecord{Name: name, Status: audit.StatusVerified, PositiveTested: true, LiveVerified: true, HostObserved: observed}
	}
	check := func(rec audit.CapabilityRecord, subtype string, valid, want bool) {
		t.Helper()
		digest := rec.ComputeDigest()
		report := audit.Evaluate(audit.Input{
			Registration: reg, EnvStatus: registry.VerificationStatus{Status: "valid", Mode: registry.VerificationLive, OK: true},
			AuditRecordPresent: true, AuditBindingValid: valid, CatalogVersion: audit.CatalogVersion,
			Evidence: []audit.CapabilityRecord{rec},
		})
		if rec.ComputeDigest() != digest {
			t.Fatal("evaluation mutated the original evidence")
		}
		res := audit.AdmitTask(report, audit.TaskRequirement{Needs: []audit.TaskCapabilityNeed{{Capability: rec.Capability, Subtype: subtype}}}, nil)
		if res.Allowed != want {
			t.Fatalf("admission for %s/%s with valid=%t got %+v, want %t", rec.Capability, subtype, valid, res, want)
		}
	}
	rec := audit.CapabilityRecord{Capability: audit.CapManagedSkills, Status: audit.StatusVerified, NativeSupport: audit.NativeSupported,
		PositiveTested: true, LiveVerified: true, HostObserved: observed}
	check(rec, "", true, false)
	for _, name := range audit.CatalogIndex()[audit.CapManagedSkills].Subtypes {
		check(rec, "", true, false)
		rec.Subtypes = append(rec.Subtypes, sub(name))
	}
	check(rec, "", true, true)
	rec.Subtypes[0].HostObserved = nil
	check(rec, "", true, false)
	rec.Subtypes[0] = sub("discovery")
	rec.Subtypes[0].LiveVerified = false
	check(rec, "", true, false)

	rec.Capability = audit.CapManagedMCP
	rec.Subtypes = []audit.SubtypeRecord{sub("stdio"), {Name: "http", Status: audit.StatusUnknown}}
	check(rec, "stdio", true, true)
	check(rec, "http", true, false)
	check(rec, "stdio", false, false)
	rec.Status = audit.StatusFailed
	check(rec, "stdio", true, false)
}
