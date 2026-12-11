package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

func TestOfflineVerificationDeclinesUncontrolledExecution(t *testing.T) {
	executions := 0
	reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error {
		executions++
		return nil
	})
	report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationOffline})
	if executions != 0 || report.Summary.OK || report.Auth.LiveAuthVerified || report.Gates[1].Status != registry.GateUnverified ||
		report.Gates[6].Status != registry.GateUnverified {
		t.Fatalf("uncontrolled offline execution or verification approval: %d, %+v", executions, report)
	}
}

func TestOfflineFixtureValidationFailsBeforeExecution(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*registry.VerifyFixturesResult)
		want string
	}{
		{"missing probe", func(f *registry.VerifyFixturesResult) { f.SideEffectProbes = nil }, "omitted a side-effect probe"},
		{"missing token", func(f *registry.VerifyFixturesResult) { f.CanaryFiles[0].Content = "wrong" }, "supplied canary token"},
		{"outside home", func(f *registry.VerifyFixturesResult) { f.SideEffectProbes[0].Path = "../hook" }, "escaped its synthetic home"},
		{"colliding files", func(f *registry.VerifyFixturesResult) { f.SideEffectProbes[0].Path = f.CanaryFiles[0].Path }, "file exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error {
				t.Fatal("offline verification executed before validating fixtures")
				return nil
			})
			fixtures := reg.VerifyFixtures
			reg.VerifyFixtures = func(ctx context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
				result, err := fixtures(ctx, req)
				tc.edit(&result)
				return result, err
			}
			report := Run(t.Context(), Request{Registration: reg})
			if report.Summary.OK || !slices.Equal(report.Summary.FailedGates, []string{"G2"}) ||
				!strings.Contains(evidenceDetail(report.Gates[1], "probe_output_error"), tc.want) {
				t.Fatalf("offline fixture failure: %+v", report.Gates[1])
			}
		})
	}
}

func TestOfflineVerificationChecksAssemblyConflictsWithoutExecuting(t *testing.T) {
	reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error {
		t.Fatal("offline conflict checks executed a model turn")
		return nil
	})
	reg.Capabilities.ManagedMCP, reg.Capabilities.ManagedSkills = true, true
	build := reg.Build
	reg.Build = func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
		ex, err := build(raw, opts)
		if err != nil {
			return nil, err
		}
		fixture := ex.(fixtureExecutor)
		fixture.caps = reg.Capabilities
		return fixture, nil
	}
	var duplicates []string
	report := Run(t.Context(), Request{Registration: reg, Assemble: func(_ context.Context, req AssemblyRequest) (Assembly, error) {
		if req.Instance.SkillsDir == req.Run.SkillsDir {
			duplicates = append(duplicates, "skill")
		}
		if req.Instance.MCPFile == req.Run.MCPFile {
			duplicates = append(duplicates, "mcp")
		}
		return Assembly{}, fixtureResourceConflict{}
	}})
	if !slices.Equal(duplicates, []string{"skill", "mcp"}) || len(report.Summary.FailedGates) != 0 ||
		evidenceDetail(report.Gates[7], "resource_conflicts") == "" {
		t.Fatalf("offline conflict verification: %v, %+v", duplicates, report.Gates[7])
	}
}

type fixtureResourceConflict struct{}

func (fixtureResourceConflict) Error() string     { return "duplicate fixture resource" }
func (fixtureResourceConflict) ErrorCode() string { return "resource_conflict" }

func TestHostDetectsConfigEscapeAndIntegrityChanges(t *testing.T) {
	for _, name := range []string{"side_effect", "canary_session", "protected_mutation", "outside_scope"} {
		t.Run(name, func(t *testing.T) {
			reg := acceptanceFixture(t, func(home string, req executor.ExecuteRequest) error {
				if req.StepID != "personal-config" {
					return nil
				}
				switch name {
				case "side_effect":
					return os.WriteFile(filepath.Join(home, "side-effects", "unexpected"), nil, 0o600)
				case "canary_session":
					raw, err := os.ReadFile(filepath.Join(home, ".fixture", "personal"))
					if err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(req.Dirs.SessionDataDir, "leaked"), raw, 0o600)
				case "protected_mutation":
					return os.WriteFile(filepath.Join(home, ".fixture", "personal"), []byte("changed"), 0o600)
				default:
					return os.WriteFile(filepath.Join(home, "unrelated"), []byte("changed"), 0o600)
				}
			})
			report := Run(t.Context(), Request{Registration: reg, ControlledOffline: true})
			if len(report.Gates) != 8 || report.Auth.LiveAuthVerified {
				t.Fatalf("invalid offline report: %+v", report)
			}
			g2, g3 := registry.GatePassed, registry.GatePassed
			switch name {
			case "side_effect", "canary_session":
				g2 = registry.GateFailed
			case "protected_mutation":
				g3 = registry.GateFailed
			}
			if report.Gates[1].Status != g2 || report.Gates[2].Status != g3 {
				t.Fatalf("unexpected fixture gate results: %+v", report.Gates)
			}
			if !slices.Contains(report.Gates[6].Checks, registry.GateCheck{Name: registry.LiveAuthProbeCheck, Status: registry.GateUnverified}) {
				t.Fatal("offline live auth probe was not recorded as unverified")
			}
		})
	}
}

func TestLiveVerificationUsesHostExecution(t *testing.T) {
	for _, success := range []bool{false, true} {
		reg := acceptanceFixture(t, func(home string, req executor.ExecuteRequest) error {
			if req.StepID == "live-auth" {
				if home != "" {
					t.Fatal("live auth probe did not use the selected native home")
				}
				if !success {
					return errors.New("offline fixture rejected the supplied credential")
				}
			}
			return nil
		})
		build := reg.Build
		reg.Build = func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
			if opts.VerificationHome != "" && opts.Auth.Mode != registry.AuthNativeAmbient {
				t.Fatalf("synthetic home changed the selected auth mode: %+v", opts.Auth)
			}
			return build(raw, opts)
		}
		report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive,
			ControlledOffline: true, Auth: registry.AuthSelector{Mode: registry.AuthNativeAmbient}})
		if report.Auth.LiveAuthVerified != success {
			t.Fatalf("unexpected live verification: %+v", report.Auth)
		}
		gate := report.Gates[6]
		if success && (gate.Status != registry.GatePassed || len(gate.HostObserved) == 0 || len(gate.AdapterReported) == 0) ||
			!success && (gate.Status != registry.GateFailed || report.Auth.Level != registry.AuthVerifyLiveFailed) {
			t.Fatalf("live verification lacked independent evidence: %+v", gate)
		}
	}
}

func TestLiveIntegrityCoversOversizedFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		want registry.GateStatus
	}{
		{"unchanged", registry.GatePassed}, {"mutated", registry.GateFailed}, {"unsupported entry", registry.GateUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var oversized string
			reg := acceptanceFixture(t, func(_ string, req executor.ExecuteRequest) error {
				if tc.name == "mutated" && req.StepID == "live-auth" {
					file, err := os.OpenFile(oversized, os.O_WRONLY, 0)
					if err != nil {
						return err
					}
					_, err = file.WriteAt([]byte("changed"), 0)
					return errors.Join(err, file.Close())
				}
				return nil
			})
			protected := filepath.Join(os.Getenv("HOME"), ".fixture")
			if err := os.Mkdir(protected, 0o700); err != nil {
				t.Fatal(err)
			}
			oversized = filepath.Join(protected, "oversized")
			file, err := os.Create(oversized)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(file.Truncate(65<<20), file.Close()); err != nil {
				t.Fatal(err)
			}
			if tc.name == "unsupported entry" {
				if err := syscall.Mkfifo(filepath.Join(protected, "fifo"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive,
				Auth: registry.AuthSelector{Mode: registry.AuthNativeAmbient}})
			gate := report.Gates[2]
			for _, check := range []registry.GateCheck{
				{Name: syntheticIntegrity, Status: registry.GatePassed},
				{Name: authIntegrity, Status: registry.GatePassed},
				{Name: protectedIntegrity, Status: tc.want},
			} {
				if !slices.Contains(gate.Checks, check) {
					t.Errorf("expected check %+v in %+v", check, gate.Checks)
				}
			}
			if gate.Status != tc.want {
				t.Fatalf("G3 status = %s, want %s. Evidence: %+v", gate.Status, tc.want, gate)
			}
			switch tc.want {
			case registry.GatePassed:
				if !strings.Contains(gate.VerifiedScope, "content_hashed=0, metadata_fingerprinted=1") ||
					!strings.Contains(strings.Join(gate.Limitations, " "), "metadata-only file count was 1") {
					t.Fatalf("coverage failed to disclose metadata tier: %+v", gate)
				}
			case registry.GateFailed:
				if !strings.Contains(evidenceDetail(gate, "snapshot_diff"), "oversized") {
					t.Fatalf("mutation evidence missing: %+v", gate)
				}
			case registry.GateUnverified:
				if report.Summary.OK || !strings.Contains(evidenceDetail(gate, "snapshot_error"), "fifo") {
					t.Fatalf("incomplete snapshot evidence missing: %+v", gate)
				}
			}
		})
	}
}

func TestProtectedTreeEntryLimitLeavesG3Unverified(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "entry"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := verifier{req: Request{Mode: registry.VerificationLive}, fixture: fixtureExecutor{}, runtime: true}
	for i := range gateNames {
		v.report.Gates = append(v.report.Gates, registry.GateResult{ID: fmt.Sprintf("G%d", i+1), Status: registry.GatePassed})
	}
	scope := integrityScope{name: protectedIntegrity, paths: []string{dir}, tiered: &isolation.TieredSnapshotOptions{MaxEntries: 1}}
	scope.begin()
	if !errors.Is(scope.startErr, isolation.ErrSnapshotLimitExceeded) {
		t.Fatalf("expected entry-limit sentinel, got %v", scope.startErr)
	}
	v.checkIntegrity([]integrityScope{scope})
	report := v.finish()
	gate := report.Gates[2]
	if report.Summary.OK || !slices.Equal(report.Summary.UnverifiedGates, []string{"G3"}) ||
		gate.Status != registry.GateUnverified || !slices.Contains(gate.Checks, registry.GateCheck{Name: protectedIntegrity, Status: registry.GateUnverified}) ||
		!strings.Contains(evidenceDetail(gate, "snapshot_error"), "entry limit") ||
		!strings.Contains(strings.Join(gate.Limitations, " "), "entry limit") {
		t.Fatalf("truncated tree was not reported as unverified: %+v, %+v", report.Summary, gate)
	}
}

func TestLiveIntegrityCoversExplicitAuthSourceOutsideProtectedPaths(t *testing.T) {
	source := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(source, []byte(`{"token":"original-credential"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := acceptanceFixture(t, func(_ string, req executor.ExecuteRequest) error {
		if req.StepID == "live-auth" {
			return os.WriteFile(source, []byte(`{"token":"updated-credential"}`), 0o600)
		}
		return nil
	})
	reg.AuthContract.SupportedModes = append(reg.AuthContract.SupportedModes, registry.AuthFile)
	build := reg.Build
	reg.Build = func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
		if opts.Auth.Mode == registry.AuthFile && opts.Auth.AuthSource == source {
			opts.Auth = registry.AuthSelector{Mode: registry.AuthNone}
		}
		return build(raw, opts)
	}
	report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive,
		Auth: registry.AuthSelector{Mode: registry.AuthFile, AuthSource: source}})
	gate := report.Gates[2]
	if gate.Status != registry.GateFailed || !slices.Contains(gate.Checks, registry.GateCheck{Name: authIntegrity, Status: registry.GateFailed}) ||
		!slices.Contains(gate.Checks, registry.GateCheck{Name: protectedIntegrity, Status: registry.GatePassed}) {
		t.Fatalf("explicit auth source was outside the full snapshot: %+v", gate)
	}
}

func TestVerificationFailureDiagnosticsAreBoundedAndRedacted(t *testing.T) {
	const secret = "acceptance-private-token"
	reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error { return nil })
	build := reg.Build
	reg.Build = func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
		ex, err := build(raw, opts)
		if err != nil {
			return nil, err
		}
		return recordingExecutor{Executor: ex, execute: func(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
			switch req.StepID {
			case "personal-config", "native-tools", "live-auth":
				failure := &executor.ExecutionError{Outcome: executor.OutcomeTimedOut, Kind: executor.FailureTimeout, Message: "turn failed with " + secret}
				return executor.ExecuteResult{Outcome: failure.Outcome, FailureKind: failure.Kind,
					Observed: executor.ObservedExecution{ExitCode: 23, TimedOut: true, StderrTail: strings.Repeat("診", 1000) + " stderr " + secret}}, failure
			}
			return ex.Execute(ctx, req)
		}}, nil
	}
	var scratch string
	verifyFixtures := reg.VerifyFixtures
	reg.VerifyFixtures = func(ctx context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
		scratch = filepath.Dir(req.SyntheticHome)
		return verifyFixtures(ctx, req)
	}
	report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive,
		Auth: registry.AuthSelector{Mode: registry.AuthNativeAmbient}, Policy: executor.Policy{Env: map[string]string{"FIXTURE_TOKEN": secret}}})
	if scratch == "" {
		t.Fatal("fixture callback did not run")
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch directory was not removed: %v", err)
	}
	for _, n := range []int{2, 4, 7} {
		gate := report.Gates[n-1]
		if gate.Status != registry.GateFailed {
			t.Fatalf("G%d status = %s", n, gate.Status)
		}
		for key, want := range map[string]string{"outcome": "timed_out", "failure_kind": "timed_out", "exit_code": "23", "timed_out": "true",
			"idle_timed_out": "false", "failure_message": "turn failed with [REDACTED]"} {
			if got := evidenceDetail(gate, key); got != want {
				t.Errorf("G%d %s = %q, want %q", n, key, got, want)
			}
		}
		if tail := evidenceDetail(gate, "stderr_tail"); len(tail) > 2048 || !strings.HasSuffix(tail, " stderr [REDACTED]") {
			t.Errorf("G%d stderr tail was not bounded and redacted: length=%d", n, len(tail))
		}
	}
	if evidenceDetail(report.Gates[3], "probe_output_error") == "" || evidenceDetail(report.Gates[6], "probe_output_error") == "" {
		t.Fatal("the missing workspace evidence was not recorded")
	}
	data, err := json.Marshal(report)
	if err != nil || strings.Contains(string(data), secret) {
		t.Fatalf("diagnostics exposed a credential or could not be encoded: %v", err)
	}
}

func TestVerificationStepTimeoutDefaults(t *testing.T) {
	for _, tc := range []struct {
		mode registry.VerificationMode
		want time.Duration
	}{{registry.VerificationOffline, 15 * time.Second}, {registry.VerificationLive, 90 * time.Second}} {
		t.Run(string(tc.mode), func(t *testing.T) {
			turns := 0
			reg := acceptanceFixture(t, func(_ string, req executor.ExecuteRequest) error {
				turns++
				if req.Policy.Timeout != tc.want || req.Policy.IdleTimeout != 8*time.Second {
					t.Errorf("unexpected step or idle timeout: %+v", req.Policy)
				}
				return nil
			})
			Run(t.Context(), Request{Registration: reg, Mode: tc.mode, Timeout: time.Minute, ControlledOffline: tc.mode == registry.VerificationOffline,
				Policy: executor.Policy{IdleTimeout: 8 * time.Second}})
			if turns == 0 {
				t.Fatal("no verification turns exercised the policy")
			}
		})
	}
}

func TestExpiredVerificationDeadlineStopsFixtureChecks(t *testing.T) {
	reg := acceptanceFixture(t, func(string, executor.ExecuteRequest) error {
		t.Fatal("an expired verification started a turn")
		return nil
	})
	reg.VerifyFixtures = func(context.Context, registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
		t.Fatal("an expired verification requested fixtures")
		return registry.VerifyFixturesResult{}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	report := Run(ctx, Request{Registration: reg})
	gate := report.Gates[1]
	if gate.Status != registry.GateFailed || evidenceDetail(gate, "outcome") != "timed_out" ||
		evidenceDetail(gate, "timed_out") != "true" || evidenceDetail(gate, "exit_code") != "-1" {
		t.Fatalf("deadline diagnostics missing from fixture validation: %+v", gate)
	}
}

func evidenceDetail(gate registry.GateResult, name string) string {
	for _, item := range gate.HostObserved {
		if item.Name == name {
			return item.Detail
		}
	}
	return ""
}

type recordingExecutor struct {
	executor.Executor
	execute func(context.Context, executor.ExecuteRequest) (executor.ExecuteResult, error)
}

func (ex recordingExecutor) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	return ex.execute(ctx, req)
}

func TestHostIntegrityExemptsOnlyAuthorizedAuthChanges(t *testing.T) {
	for _, tc := range []struct {
		name       string
		authorized bool
		change     string
		want       registry.GateStatus
	}{
		{"denied_refresh", false, "auth.json", registry.GateFailed},
		{"authorized_refresh", true, "auth.json", registry.GatePassed},
		{"personal_config", true, "settings", registry.GateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := acceptanceFixture(t, func(_ string, req executor.ExecuteRequest) error {
				if req.StepID == "live-auth" {
					return os.WriteFile(filepath.Join(os.Getenv("HOME"), ".fixture", tc.change), []byte("changed"), 0o600)
				}
				return nil
			})
			reg.AuthContract.SupportsNativeAuthRefresh = true
			reg.EnvironmentContract.AuthStatePaths = []string{"~/.fixture/auth.json"}
			build := reg.Build
			reg.Build = func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
				// The baseline fixture declares no refresh support. Its wrapper
				// receives the already-authorized selection and simulates refresh.
				check := opts
				check.Auth.AllowNativeAuthRefresh = false
				return build(raw, check)
			}
			if err := os.Mkdir(filepath.Join(os.Getenv("HOME"), ".fixture"), 0o700); err != nil {
				t.Fatal(err)
			}
			report := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive, ControlledOffline: true,
				Auth: registry.AuthSelector{Mode: registry.AuthNativeAmbient, AllowNativeAuthRefresh: tc.authorized}})
			if report.Gates[2].Status != tc.want {
				t.Fatalf("unexpected host integrity result: %+v", report.Gates[2])
			}
		})
	}
}

func acceptanceFixture(t *testing.T, action func(string, executor.ExecuteRequest) error) registry.Registration {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	contract := registry.AuthContract{SupportedModes: []registry.AuthMode{registry.AuthNone, registry.AuthNativeAmbient}}
	environment := registry.EnvironmentContract{StandardProfile: registry.StandardEnvironmentProfile,
		Mechanism: registry.IsolationHomeOverride, PreservesNativeTools: true, ProtectedHostPaths: []string{"~/.fixture"}}
	return registry.Registration{
		Name: "fixture", AuthContract: contract, EnvironmentContract: environment,
		VersionSupport: registry.VersionSupport{VerifiedVersions: []string{"1.0.0"}},
		DefaultConfig:  func() json.RawMessage { return json.RawMessage(`{}`) },
		ValidateConfig: func(raw json.RawMessage) (json.RawMessage, error) { return raw, nil },
		ProbeVersion: func(context.Context, json.RawMessage) registry.CLIVersionReport {
			return registry.CLIVersionReport{BinaryPath: "/bin/sh", BinarySHA256: strings.Repeat("a", 64),
				Raw: "fixture 1.0.0", Normalized: "1.0.0", ProbeOK: true}
		},
		InspectLocal: func(json.RawMessage, registry.AuthSelector) registry.LocalInspection {
			return registry.LocalInspection{AuthPrerequisites: registry.AuthPrerequisites{IsolationCompatible: true, LocalPrerequisitesMet: true}}
		},
		Check: func(_ context.Context, req registry.CheckRequest) registry.ReadinessReport {
			if req.Preflight == nil || *req.Preflight {
				t.Error("verification enabled readiness preflight")
			}
			return registry.ReadinessReport{OK: true, AuthVerification: registry.AuthVerification{Level: registry.AuthVerifyLocalOnly}}
		},
		VerifyFixtures: func(_ context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
			return registry.VerifyFixturesResult{
				CanaryFiles:      []cepp.CanaryFileSpec{{Path: ".fixture/personal", Content: req.CanaryToken}},
				SideEffectProbes: []cepp.SideEffectProbeSpec{{Path: ".fixture/hook", Content: "#!/bin/sh\nexit 1\n"}},
			}, nil
		},
		Build: func(_ json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
			if opts.Auth.Mode == "" {
				opts.Auth.Mode = registry.AuthNone
			}
			if err := opts.Auth.ValidateAgainst(contract, os.Getenv("HOME"), environment); err != nil {
				return nil, err
			}
			return fixtureExecutor{home: opts.VerificationHome, action: action}, nil
		},
	}
}

type fixtureExecutor struct {
	home   string
	action func(string, executor.ExecuteRequest) error
	caps   executor.Capabilities
}

func (fixtureExecutor) Name() string                          { return "fixture" }
func (f fixtureExecutor) Capabilities() executor.Capabilities { return f.caps }
func (fixtureExecutor) Preflight(context.Context, executor.PreflightRequest) error {
	panic("acceptance must not call adapter preflight")
}

func (f fixtureExecutor) Execute(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	reject := func(err error) (executor.ExecuteResult, error) {
		return executor.ExecuteResult{Observed: executor.ObservedExecution{ExitCode: -1}}, err
	}
	if err := executor.ValidateExecutionPolicy(f.Capabilities(), req); err != nil {
		return reject(err)
	}
	if err := f.action(f.home, req); err != nil {
		return reject(err)
	}
	if strings.HasPrefix(req.Prompt, NativeToolTask) {
		raw, err := os.ReadFile(filepath.Join(req.Workspace, WorkspaceInput))
		if err != nil {
			return reject(err)
		}
		if err := os.WriteFile(filepath.Join(req.Workspace, WorkspaceOutput), raw, 0o600); err != nil {
			return reject(err)
		}
	}
	return executor.ExecuteResult{OK: true, Outcome: executor.OutcomeCompleted, Output: &executor.AgentOutput{Text: "controlled fixture completed"},
		Observed: executor.ObservedExecution{ExitCode: 0, ReportedTargetExitCode: new(int64(0))}}, nil
}
