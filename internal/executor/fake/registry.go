package fake

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const cliVersion = "1.0.0"

type configDocument struct {
	Scenario *string `json:"scenario,omitempty"`
}

func securityDefaults() executor.SecurityBoundary {
	return executor.SecurityBoundary{
		SandboxMode: "none",
		Notes:       []string{"The simulated worker does not enforce a native sandbox or network isolation."},
	}
}

func decodeConfig(raw json.RawMessage) (configDocument, error) {
	var doc configDocument
	if err := registry.DecodeConfig(raw, &doc); err != nil {
		return doc, err
	}
	if doc.Scenario != nil && !validScenario(*doc.Scenario) {
		return doc, errors.New("unknown fake executor scenario")
	}
	return doc, nil
}

func fakeAuthContract() registry.AuthContract {
	return registry.AuthContract{SupportedModes: []registry.AuthMode{registry.AuthNone}}
}

var fakeEnvironmentContract = registry.EnvironmentContract{
	StandardProfile: registry.StandardEnvironmentProfile, Mechanism: registry.IsolationBuiltinSimulated,
}

func validateAuth(auth registry.AuthSelector) error {
	if auth.Mode == "" {
		auth.Mode = registry.AuthNone
	}
	return auth.ValidateAgainst(fakeAuthContract(), "", fakeEnvironmentContract)
}

func Registration() registry.Registration {
	return registry.Registration{
		Name: Name, Source: "builtin", Simulated: true, Summary: "Run a built-in scripted agent to simulate executor behavior.",
		Capabilities:        New(Config{}).Capabilities(),
		AuthContract:        fakeAuthContract(),
		EnvironmentContract: fakeEnvironmentContract,
		SecurityDefaults:    securityDefaults(),
		ConfigSchema:        map[string]string{"scenario": "string"},
		VersionSupport:      versionSupport(),
		UnsupportedPolicies: []string{"native sandbox enforcement", "network isolation enforcement", "approval enforcement", "managed skills", "managed MCP runtime execution"},
		DefaultConfig:       func() json.RawMessage { return json.RawMessage(`{"scenario":"` + ScenarioHappyPath + `"}`) },
		ValidateConfig: func(raw json.RawMessage) (json.RawMessage, error) {
			doc, err := decodeConfig(raw)
			if err != nil {
				return nil, err
			}
			return json.Marshal(doc)
		},
		InspectLocal: inspectLocal,
		Check:        checkReadiness,
		ProbeVersion: probeVersion,
		RunWorker:    MaybeRunWorker,
		PrepareRun: func(_ context.Context, config registry.RunConfig) (registry.RunConfig, error) {
			doc, err := decodeConfig(config.Config)
			if err == nil && doc.Scenario != nil && *doc.Scenario == ScenarioIdleTimeout {
				config.DefaultIdleTimeout = 500 * time.Millisecond
			}
			if err == nil {
				err = validateAuth(config.Auth)
				config.Auth.Mode = registry.AuthNone
			}
			return config, err
		},
		Build: func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
			doc, err := decodeConfig(raw)
			if err != nil {
				return nil, err
			}
			if err := validateAuth(opts.Auth); err != nil {
				return nil, err
			}
			cfg := Config{}
			if doc.Scenario != nil {
				cfg.Scenario = *doc.Scenario
			}
			return New(cfg), nil
		},
	}
}

func versionSupport() registry.VersionSupport {
	return registry.VersionSupport{VerifiedVersions: []string{cliVersion}}
}

func resolveBuiltInBinary() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func probeVersion(ctx context.Context, raw json.RawMessage) registry.CLIVersionReport {
	if _, err := decodeConfig(raw); err != nil {
		return registry.EvaluateCompatibility(versionSupport(), registry.CLIVersionReport{
			ProbeError: "Invalid fake executor configuration for the CLI version probe.",
		})
	}
	path, err := resolveBuiltInBinary()
	if err != nil {
		return registry.EvaluateCompatibility(versionSupport(), registry.CLIVersionReport{
			ProbeError: "Could not resolve the CSM executable for the built-in CLI version probe.",
		})
	}
	return probeResolvedVersion(ctx, path)
}

func probeResolvedVersion(ctx context.Context, path string) registry.CLIVersionReport {
	report := registry.CLIVersionReport{BinaryPath: path}
	if err := ctx.Err(); err != nil {
		report.ProbeError = "Built-in CLI version probe did not complete: " + err.Error()
	} else {
		report.Raw = "csm-fake " + cliVersion
		report.Normalized = cliVersion
		report.ProbeOK = true
	}
	return registry.EvaluateCompatibility(versionSupport(), report)
}

func inspectLocal(raw json.RawMessage, auth registry.AuthSelector) registry.LocalInspection {
	doc, err := decodeConfig(raw)
	if err != nil || validateAuth(auth) != nil {
		return registry.LocalInspection{}
	}
	if doc.Scenario == nil {
		doc.Scenario = new(ScenarioHappyPath)
	}
	effective, _ := json.Marshal(doc)
	path, err := resolveBuiltInBinary()
	return registry.LocalInspection{
		Binary: registry.BinaryInfo{Available: err == nil, ResolvedPath: path, Source: "built_in"},
		AuthPrerequisites: registry.AuthPrerequisites{
			ResolvedMode: registry.AuthNone, SupportedModes: []registry.AuthMode{registry.AuthNone}, IsolationCompatible: true, LocalPrerequisitesMet: true, Note: "The built-in fake executor requires no credentials.",
		},
		EffectiveConfig: effective,
	}
}

func checkReadiness(ctx context.Context, req registry.CheckRequest) registry.ReadinessReport {
	report := registry.ReadinessReport{OK: true, Executor: Name,
		AuthVerification:   registry.AuthVerification{Level: registry.AuthVerifyNotApplicable, AuthMode: registry.AuthNone},
		VerificationStatus: registry.VerificationStatus{Status: "missing"}}
	_, err := decodeConfig(req.Config)
	if req.ConfigError != nil {
		err = req.ConfigError
	}
	if err == nil {
		err = validateAuth(req.Auth)
	}
	if err == nil {
		err = New(Config{}).validatePolicy(req.Policy, req.Resources)
	}
	if err == nil && req.Timeout < 0 {
		err = errors.New("--timeout must be non-negative")
	}
	report.Validate("config", err, "CSM configuration is valid.", "Check the fake executor scenario and policy.")
	if err != nil {
		report.AddSkipped("binary", "Resolve the configuration error first.")
		report.AddSkipped("cli_version", "Resolve the configuration error first.")
		report.AddSkipped("auth_prerequisites", "Resolve the configuration error first.")
	} else {
		path, err := resolveBuiltInBinary()
		report.Validate("binary", err, "Executor binary is available.", "Check the CSM executable.")
		if err == nil {
			report.AddCLIVersion(probeResolvedVersion(ctx, path))
		} else {
			report.AddSkipped("cli_version", "Resolve the binary availability check first.")
		}
		report.AuthPrerequisites = inspectLocal(req.Config, req.Auth).AuthPrerequisites
		report.Validate("auth_prerequisites", nil, "The built-in fake executor requires no credentials.", "")
	}
	report.AddSkipped("proxy", "This executor does not use an upstream proxy.")
	if req.Workspace != "" {
		report.Validate("workspace", executor.ValidateWorkspace(req.Workspace), "Workspace is available.", "Choose an existing directory.")
	}
	report.AddSkipped("preflight", "This executor has no upstream preflight.")
	return report
}
