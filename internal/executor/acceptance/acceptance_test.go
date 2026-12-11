package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/cepp"
	"github.com/GilbertXD/CSM/internal/executor/registry"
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
}

func (fixtureExecutor) Name() string                        { return "fixture" }
func (fixtureExecutor) Capabilities() executor.Capabilities { return executor.Capabilities{} }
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
