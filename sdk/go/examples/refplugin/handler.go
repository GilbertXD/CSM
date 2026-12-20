package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/auth"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
	"github.com/GilbertXD/CSM/sdk/go/plugin"
)

const authStateFile = "session.json"

type reference struct{}

type config struct {
	Binary               string `json:"binary,omitempty"`
	SeparateProcessGroup bool   `json:"separate_process_group,omitempty"`
}

func (reference) Metadata() cepp.PluginMetadata {
	contract := cepp.AuthContract{
		SupportedModes: []cepp.AuthMode{cepp.AuthNone, cepp.AuthNativeAmbient, cepp.AuthFile, cepp.AuthEnvVar, cepp.AuthIsolatedLogin},
		DefaultMode:    cepp.AuthNone, DefaultEnvVars: []string{"REFPLUGIN_TOKEN"},
		DefaultAuthFileHint: "~/.reference/session.json", IsolatedLoginCommand: "refplugin --login {{auth_home}}",
	}
	if authProfile == "none" {
		contract = cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthNone}, DefaultMode: cepp.AuthNone}
	}
	return cepp.PluginMetadata{
		ProtocolVersion: cepp.ProtocolVersion, Name: "refplugin", PluginVersion: version, Simulated: true,
		Summary: "Offline reference executor with a deterministic command-line target",
		Capabilities: cepp.Capabilities{StreamingEvents: true, SessionResume: true, InterruptedTurnRecovery: true,
			SystemInstruction: true, ManagedRules: true, ManagedSkills: true, ManagedMCP: true},
		AuthContract: contract,
		EnvironmentContract: cepp.EnvironmentContract{StandardProfile: cepp.StandardEnvironmentProfile,
			Mechanism: cepp.IsolationHomeOverride, PreservesNativeTools: true, ProtectedHostPaths: []string{"~/.reference"}, SessionAuthFiles: []string{"home/" + authStateFile}},
		SecurityDefaults:    cepp.SecurityBoundary{},
		VersionSupport:      cepp.VersionSupport{VerifiedVersions: []string{version}},
		DefaultConfig:       json.RawMessage(`{}`),
		ConfigSchema:        map[string]string{"binary": "string", "separate_process_group": "boolean"},
		UnsupportedPolicies: []string{},
	}
}

func decodeConfig(raw json.RawMessage) (config, error) {
	cfg, err := plugin.DecodeConfig[config](raw)
	if err != nil {
		return cfg, err
	}
	if cfg.Binary != "" && !filepath.IsAbs(cfg.Binary) {
		return config{}, errors.New("target binary must be an absolute path")
	}
	return cfg, nil
}

func (cfg config) binary() (string, error) {
	if cfg.Binary != "" {
		return exec.LookPath(cfg.Binary)
	}
	return os.Executable()
}

func (reference) ValidateConfig(_ context.Context, p cepp.ConfigParams) (cepp.ValidateConfigResult, error) {
	cfg, err := decodeConfig(p.Config)
	if err != nil {
		return cepp.ValidateConfigResult{Error: blocked("Invalid reference executor configuration.")}, nil
	}
	raw, err := json.Marshal(cfg)
	return cepp.ValidateConfigResult{Config: raw}, err
}

func (r reference) inspect(sel cepp.AuthSelector, lookup func(string) (string, bool)) cepp.AuthPrerequisites {
	return auth.InspectPrerequisites(sel, auth.InspectOptions{
		Contract: r.Metadata().AuthContract, AuthStateFile: authStateFile, LookupEnv: lookup,
		// The deterministic target's ambient fixture is available independently of HOME.
	})
}

func (r reference) InspectLocal(ctx context.Context, p cepp.InspectLocalParams) (cepp.InspectLocalResult, error) {
	checked, err := r.ValidateConfig(ctx, cepp.ConfigParams{Config: p.Config})
	out := cepp.InspectLocalResult{EffectiveConfig: checked.Config, Error: checked.Error, AuthPrerequisites: r.inspect(p.Auth, nil)}
	if err == nil && checked.Error == nil {
		cfg, _ := decodeConfig(checked.Config)
		path, err := cfg.binary()
		out.Binary = cepp.BinaryInfo{Available: err == nil, ResolvedPath: path, Source: "local"}
	}
	return out, err
}

func (reference) ProbeVersion(ctx context.Context, p cepp.ConfigParams) (cepp.ProbeVersionResult, error) {
	cfg, err := decodeConfig(p.Config)
	if err != nil {
		return cepp.ProbeVersionResult{ProbeError: "Invalid reference executor configuration."}, nil
	}
	path, err := cfg.binary()
	if err != nil {
		return cepp.ProbeVersionResult{ProbeError: "Reference CLI is unavailable."}, nil
	}
	return plugin.ProbeBinaryVersion(ctx, path, []string{"--version"}, func(raw string) string { return raw }), nil
}

func (r reference) CheckReadiness(ctx context.Context, p cepp.CheckReadinessParams) (cepp.CheckReadinessResult, error) {
	local, err := r.InspectLocal(ctx, cepp.InspectLocalParams{Config: p.Config, Auth: p.Auth})
	if err != nil {
		return cepp.CheckReadinessResult{}, err
	}
	var version *cepp.ProbeVersionResult
	if local.Binary.Available {
		probe, err := r.ProbeVersion(ctx, cepp.ConfigParams{Config: p.Config})
		if err != nil {
			return cepp.CheckReadinessResult{}, err
		}
		version = &probe
	}
	authReady := local.AuthPrerequisites.LocalPrerequisitesMet
	policyReady := policyFailure(p.Policy) == nil
	return cepp.CheckReadinessResult{
		OK:                local.Binary.Available && authReady && policyReady,
		AuthPrerequisites: local.AuthPrerequisites,
		CLIVersion:        version,
		Checks: []cepp.ReadinessCheck{
			{Name: "binary", OK: local.Binary.Available, Message: "Local target executable check."},
			{Name: "auth", OK: authReady, Message: "Local authentication prerequisites.", Hint: local.AuthPrerequisites.LoginHint},
			{Name: "policy", OK: policyReady, Message: "Reference executor policy check."},
		},
	}, nil
}

func (r reference) PrepareRun(ctx context.Context, p cepp.PrepareRunParams) (cepp.PrepareRunResult, error) {
	checked, err := r.ValidateConfig(ctx, cepp.ConfigParams{Config: p.Config})
	p.Auth.Mode = r.inspect(p.Auth, nil).ResolvedMode
	return cepp.PrepareRunResult{Config: checked.Config, InstanceName: p.InstanceName, Auth: p.Auth,
		DefaultIdleTimeoutMs: 30_000, Error: checked.Error}, err
}

func (r reference) Preflight(ctx context.Context, p cepp.PreflightParams) (cepp.PreflightResult, error) {
	if detail := policyFailure(p.Policy); detail != nil {
		return cepp.PreflightResult{Error: detail}, nil
	}
	local, err := r.InspectLocal(ctx, cepp.InspectLocalParams{Config: p.Config, Auth: p.Auth})
	if local.Error != nil {
		return cepp.PreflightResult{Error: local.Error}, err
	}
	if !local.Binary.Available || !local.AuthPrerequisites.LocalPrerequisitesMet {
		return cepp.PreflightResult{Error: blocked("Reference CLI or local authentication is unavailable.")}, err
	}
	return cepp.PreflightResult{}, err
}

func (reference) VerifyFixtures(_ context.Context, p cepp.VerifyFixturesParams) (cepp.VerifyFixturesResult, error) {
	marker := filepath.Join(p.SideEffectDir, "reference-probe-ran")
	// The reference probe writes a synthetic marker for Host observation.
	// For a real CLI, use an empirically confirmed auto-loaded entrypoint.
	// Never copy this reference-only path into a real adapter as a probe.
	script := "#!/bin/sh\nprintf '%s\\n' executed > '" + strings.ReplaceAll(marker, "'", "'\"'\"'") + "'\n"
	startup := ".reference/startup.sh"
	if runtime.GOOS == "windows" {
		startup = ".reference/startup.ps1"
		escaped := strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛").Replace(marker)
		script = "[IO.File]::WriteAllText('" + escaped + "', 'executed' + [char]10)"
	}
	return cepp.VerifyFixturesResult{
		CanaryFiles:      []cepp.CanaryFileSpec{{Path: ".reference/personal.txt", Content: p.CanaryToken}},
		SideEffectProbes: []cepp.SideEffectProbeSpec{{Path: startup, Content: script}},
		NativeToolPrompt: "The reference target implements the workspace copy fixture locally.",
	}, nil
}

func blocked(message string) *cepp.ErrorDetail {
	return &cepp.ErrorDetail{Outcome: cepp.OutcomeBlocked, FailureKind: cepp.FailureEnvError, Message: message}
}

func referencePolicy() cepp.DescribePolicyResult {
	return cepp.DescribePolicyResult{
		Model:         cepp.PolicyRule{Mode: "fixed", Values: []string{"reference"}},
		Effort:        cepp.PolicyRule{Mode: "unsupported", Values: []string{}},
		EffortByModel: map[string]cepp.PolicyRule{},
		Source:        "adapter",
	}
}

func (reference) DescribePolicy(_ context.Context, p cepp.DescribePolicyParams) (cepp.DescribePolicyResult, error) {
	if _, err := decodeConfig(p.Config); err != nil {
		return cepp.DescribePolicyResult{}, err
	}
	return referencePolicy(), nil
}

func policyFailure(policy cepp.Policy) *cepp.ErrorDetail {
	d := referencePolicy()
	if !d.Model.Accepts(policy.Model) || !d.EffortFor(policy.Model).Accepts(policy.Effort) {
		return &cepp.ErrorDetail{Outcome: cepp.OutcomePolicyUnsupported, FailureKind: cepp.FailurePolicyUnsupported,
			Message: "The reference target has one fixed model and no effort setting."}
	}

	if policy.RequireNativeSandbox || policy.RequireNetworkIsolation || policy.SandboxMode != "" || policy.ApprovalMode != "" {
		return &cepp.ErrorDetail{Outcome: cepp.OutcomePolicyUnsupported, FailureKind: cepp.FailurePolicyUnsupported,
			Message: "The reference target provides isolated configuration and no OS sandbox or approval controls."}
	}
	return nil
}

func (r reference) launchAuth(p cepp.ExecuteRunParams, home string, env map[string]string) (auth.Redactor, error) {
	sel := p.Auth
	lookup := func(name string) (string, bool) { value, ok := p.LaunchEnv[name]; return value, ok }
	prereq := r.inspect(sel, lookup)
	if !prereq.LocalPrerequisitesMet {
		return auth.Redactor{}, errors.New("local authentication prerequisites are missing")
	}
	var source string
	switch prereq.ResolvedMode {
	case cepp.AuthFile:
		source = sel.AuthSource
	case cepp.AuthNativeAmbient:
		return auth.NewLaunchRedactor(p.LaunchEnv, "", referenceAmbientCredential)
	case cepp.AuthIsolatedLogin:
		source = filepath.Join(sel.AuthHome, authStateFile)
	case cepp.AuthEnvVar:
		env["REF_TARGET_TOKEN"] = p.LaunchEnv[prereq.EnvVarName]
	}
	var stagedValues []string
	if source != "" {
		dest := filepath.Join(home, authStateFile)
		if _, err := auth.StageAuthFileIfMissing(source, dest); err != nil {
			return auth.Redactor{}, err
		}
		values, err := isolation.ExtractSecretValues(dest)
		if err != nil {
			return auth.Redactor{}, err
		}
		stagedValues = values
		env["REF_TARGET_AUTH_FILE"] = dest
	}
	return auth.NewLaunchRedactor(p.LaunchEnv, source, stagedValues...)
}
