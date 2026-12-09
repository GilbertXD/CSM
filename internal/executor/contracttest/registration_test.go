package contracttest

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func TestRunRegistration(t *testing.T) {
	t.Run("minimal", func(t *testing.T) {
		RunRegistration(t, RegistrationSuiteConfig{
			Registration: func(t *testing.T) registry.Registration {
				return registrationFixture(t, "minimal", executor.Capabilities{}, executor.SecurityBoundary{})
			},
		})
	})
	t.Run("sandboxed", func(t *testing.T) {
		const invalidLabel = "private-invalid-fixture-label"
		RunRegistration(t, RegistrationSuiteConfig{
			Registration: func(t *testing.T) registry.Registration {
				reg := registrationFixture(t, "sandboxed", executor.Capabilities{
					NativeSandbox: true, NetworkIsolation: true, ManagedSkills: true, ManagedMCP: true,
				}, executor.SecurityBoundary{
					NativeSandboxEnforced: true, SandboxMode: "workspace", NetworkIsolated: true, ApprovalMode: "prompt",
				})
				reg.Flags = []registry.FlagOption{{Name: "label", Default: "", Description: "Fixture label"}}
				return reg
			},
			ValidConfig: json.RawMessage(`{"label":"provided"}`),
			InvalidConfigs: []InvalidConfigCase{{
				Name: "invalid_label", Raw: json.RawMessage(`{"label":"` + invalidLabel + `"}`),
				ForbiddenSubstrings: []string{invalidLabel},
			}},
			ValidFlagOverrides: map[string]any{"label": "overridden"},
			InvalidFlagOverrides: []InvalidFlagCase{{
				Name: "invalid_label", Values: map[string]any{"label": invalidLabel},
				ForbiddenSubstrings: []string{invalidLabel},
			}},
			OfflineCheckRequest: func(t *testing.T) registry.CheckRequest {
				return registry.CheckRequest{
					Config: json.RawMessage(`{"label":"readiness"}`), Workspace: t.TempDir(), Preflight: new(false),
				}
			},
			VersionFixtures: map[registry.CompatibilityStatus]func(*testing.T) registry.CheckRequest{
				registry.CompatibilityUnknown:      readinessVersionFixture("unknown_version"),
				registry.CompatibilityIncompatible: readinessVersionFixture("incompatible_version"),
				registry.CompatibilityProbeFailed:  readinessVersionFixture("failed_probe"),
			},
			AuthSelector: func(t *testing.T) registry.AuthSelector {
				return registry.AuthSelector{AuthSource: filepath.Join(t.TempDir(), "local-auth.json")}
			},
		})
	})
}

func readinessVersionFixture(label string) func(*testing.T) registry.CheckRequest {
	return func(t *testing.T) registry.CheckRequest {
		return registry.CheckRequest{
			Config: json.RawMessage(`{"label":"` + label + `"}`), Workspace: t.TempDir(), Preflight: new(false),
		}
	}
}

func registrationFixture(t *testing.T, name string, caps executor.Capabilities, defaults executor.SecurityBoundary) registry.Registration {
	t.Helper()
	type config struct {
		Label string `json:"label,omitempty"`
	}
	encode := func(doc config) (json.RawMessage, error) {
		switch doc.Label {
		case "", "provided", "overridden", "readiness", "unknown_version", "incompatible_version", "failed_probe":
			return json.Marshal(doc)
		default:
			return nil, errors.New("invalid fixture label")
		}
	}
	validate := func(raw json.RawMessage) (json.RawMessage, error) {
		var doc config
		if err := registry.DecodeConfig(raw, &doc); err != nil {
			return nil, err
		}
		return encode(doc)
	}
	support := registry.VersionSupport{VerifiedVersions: []string{"1.0.0"}, IncompatibleVersions: []string{"0.9.0"}}
	binaryPath := filepath.Join(t.TempDir(), "fixture-binary")
	probe := func(ctx context.Context, raw json.RawMessage) registry.CLIVersionReport {
		report := registry.CLIVersionReport{}
		var doc config
		switch {
		case ctx.Err() != nil:
			report.ProbeError = "Version probe canceled."
		case registry.DecodeConfig(raw, &doc) != nil:
			report.ProbeError = "Invalid version probe configuration."
		case doc.Label == "failed_probe":
			report.ProbeError = "Version command failed."
		default:
			version := "1.0.0"
			switch doc.Label {
			case "unknown_version":
				version = "2.0.0-beta.1"
			case "incompatible_version":
				version = "0.9.0"
			}
			report.BinaryPath = binaryPath
			report.BinarySHA256 = strings.Repeat("a", 64)
			report.Raw, report.Normalized, report.ProbeOK = name+" "+version, version, true
		}
		return registry.EvaluateCompatibility(support, report)
	}
	return registry.Registration{
		Name:             name,
		Summary:          "Offline registration fixture",
		Roles:            []string{"builder"},
		Capabilities:     caps,
		SecurityDefaults: defaults,
		ConfigSchema:     map[string]string{"label": "string"},
		VersionSupport:   support,
		ProbeVersion:     probe,
		DefaultConfig:    func() json.RawMessage { return json.RawMessage(`{}`) },
		ValidateConfig:   validate,
		ApplyFlagOverrides: func(raw json.RawMessage, values map[string]any) (json.RawMessage, error) {
			var doc config
			if err := registry.DecodeConfig(raw, &doc); err != nil {
				return nil, err
			}
			if value, exists := values["label"]; exists {
				label, ok := value.(string)
				if !ok {
					return nil, errors.New("label must be a string")
				}
				doc.Label = label
			}
			return encode(doc)
		},
		Build: func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
			if _, err := validate(raw); err != nil {
				return nil, err
			}
			if err := opts.Auth.Validate(); err != nil {
				return nil, err
			}
			return registrationFixtureExecutor{name: name, caps: caps}, nil
		},
		InspectLocal: func(raw json.RawMessage, auth registry.AuthSelector) registry.LocalInspection {
			effective, err := validate(raw)
			if err != nil || auth.Validate() != nil {
				return registry.LocalInspection{}
			}
			return registry.LocalInspection{
				EffectiveConfig: effective,
				Binary:          registry.BinaryInfo{Available: true, Source: "fixture"},
				AuthPrerequisites: registry.AuthPrerequisites{
					EnvAPIKeySet: os.Getenv(auth.EnvVar) != "",
					AuthFilePath: auth.AuthSource,
				},
			}
		},
		Check: func(ctx context.Context, req registry.CheckRequest) registry.ReadinessReport {
			if req.Preflight == nil || *req.Preflight || req.Workspace == "" {
				t.Error("fixture requires explicitly offline readiness and a workspace")
			}
			report := registry.ReadinessReport{OK: true, Executor: name}
			err := req.ConfigError
			if err == nil {
				_, err = validate(req.Config)
			}
			report.Validate("config", err, "Configuration is valid.", "")
			if err == nil {
				report.AddCLIVersion(probe(ctx, req.Config))
			}
			return report
		},
	}
}

type registrationFixtureExecutor struct {
	name string
	caps executor.Capabilities
}

func (ex registrationFixtureExecutor) Name() string                        { return ex.name }
func (ex registrationFixtureExecutor) Capabilities() executor.Capabilities { return ex.caps }
func (registrationFixtureExecutor) Preflight(context.Context, executor.PreflightRequest) error {
	panic("registration suite must not call executor preflight")
}
func (registrationFixtureExecutor) Execute(context.Context, executor.ExecuteRequest) (executor.ExecuteResult, error) {
	panic("registration suite must not execute an agent")
}
