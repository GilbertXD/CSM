package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func (app application) selectedRegistration(name string) (registry.Registration, error) {
	reg, ok := app.registry.Lookup(name)
	if !ok {
		return registry.Registration{}, fmt.Errorf("unsupported executor %q", name)
	}
	return reg, nil
}

func (app application) selectedBuilder(req workflow.RunRequest) (executor.Executor, error) {
	if req.RoleModes.Builder != workflow.RoleModeExecutor {
		return nil, nil
	}
	reg, err := app.selectedRegistration(req.ExecutorSelection.Builder)
	if err != nil {
		return nil, err
	}
	raw, err := reg.ValidateConfig(req.BuilderConfig)
	if err != nil {
		return nil, err
	}
	// Mandatory sandbox settings apply equally when starting and resuming.
	policy := executionPolicy(req.BuilderPolicy)
	if err := executor.ValidateSecurityDefaults(reg.SecurityDefaults, policy); err != nil {
		return nil, err
	}
	// Named instances must remain compatible with the registry on resume.
	if req.ExecutorSelection.BuilderInstance != "" {
		if err := reg.ValidatePolicy(policy, managedResources(req.BuilderResources)); err != nil {
			return nil, err
		}
	}
	return reg.Build(raw, registry.BuildOptions{InstanceName: req.ExecutorSelection.BuilderInstance, Auth: req.BuilderAuth})
}

type executorVersionError struct {
	code    string
	message string
}

func (err executorVersionError) Error() string     { return err.message }
func (err executorVersionError) ErrorCode() string { return err.code }

func probeBuilderVersion(ctx context.Context, reg registry.Registration, config json.RawMessage) (registry.CLIVersionReport, error) {
	report := reg.ProbeVersion(ctx, config)
	if !report.ProbeOK || report.ProbeError != "" || report.Status == registry.CompatibilityProbeFailed {
		reason := report.ProbeError
		if reason == "" {
			reason = "Builder CLI version probe failed."
		}
		return report, executorVersionError{"executor_version_probe_failed", reason}
	}
	switch report.Status {
	case registry.CompatibilityIncompatible:
		reason := report.Reason
		if reason == "" {
			reason = "Builder CLI version is incompatible."
		}
		return report, executorVersionError{"executor_version_incompatible", reason}
	case registry.CompatibilityVerified, registry.CompatibilityUnknown:
		if (reg.Simulated && reg.Plugin == nil) || report.BinarySHA256 != "" {
			return report, nil
		}
		return report, executorVersionError{"executor_version_probe_failed", "Builder CLI version probe omitted the binary SHA-256."}
	default:
		return report, executorVersionError{"executor_version_probe_failed", "Builder CLI version probe returned an invalid compatibility status."}
	}
}

func pinBuilderVersion(ctx context.Context, reg registry.Registration, config json.RawMessage, allowUnverified bool) (workflow.CLIVersionSnapshot, error) {
	report, err := probeBuilderVersion(ctx, reg, config)
	if err != nil {
		return workflow.CLIVersionSnapshot{}, err
	}
	unknown := report.Status == registry.CompatibilityUnknown
	if unknown && !allowUnverified {
		return workflow.CLIVersionSnapshot{}, executorVersionError{"executor_version_unverified",
			"Builder CLI version is unverified. Use csm-maintain to assess it or pass --allow-unverified-cli for this run."}
	}
	pin := workflow.CLIVersionSnapshot{
		BinaryPath: report.BinaryPath, BinarySHA256: report.BinarySHA256, Raw: report.Raw, Normalized: report.Normalized,
		Status: report.Status, VerifiedVersions: slices.Clone(report.VerifiedVersions), UnverifiedAllowed: unknown,
	}
	if err := pin.Validate(); err != nil {
		return workflow.CLIVersionSnapshot{}, executorVersionError{"executor_version_probe_failed", err.Error()}
	}
	return pin, nil
}

func (app application) verifyBuilderVersion(ctx context.Context, req workflow.RunRequest) error {
	if err := app.verifyBuilderPlugin(ctx, req); err != nil {
		return err
	}
	reg, err := app.selectedRegistration(req.ExecutorSelection.Builder)
	if err != nil {
		return executorVersionError{"executor_version_probe_failed", err.Error()}
	}
	report, err := probeBuilderVersion(ctx, reg, req.BuilderConfig)
	if err != nil {
		return err
	}
	pin := req.BuilderCLIVersion
	if report.Normalized != pin.Normalized || report.Raw != pin.Raw || report.BinaryPath != pin.BinaryPath ||
		(pin.BinarySHA256 != "" && report.BinarySHA256 != pin.BinarySHA256) {
		return executorVersionError{"executor_version_changed", "Builder CLI version or executable changed since the run was created."}
	}
	if report.Status == registry.CompatibilityUnknown && !pin.UnverifiedAllowed {
		return executorVersionError{"executor_version_changed", "The pinned Builder CLI version is no longer verified."}
	}
	return nil
}

type executorListItem struct {
	Name                   string                   `json:"name"`
	Source                 string                   `json:"source,omitempty"`
	Plugin                 *registry.PluginMetadata `json:"plugin,omitempty"`
	Manifest               *pluginhost.Manifest     `json:"manifest,omitempty"`
	EntryVerified          bool                     `json:"entry_verified,omitempty"`
	Simulated              bool                     `json:"simulated"`
	Summary                string                   `json:"summary"`
	Capabilities           executor.Capabilities    `json:"capabilities"`
	DefaultSandboxMode     string                   `json:"default_sandbox_mode"`
	DefaultNetworkIsolated bool                     `json:"default_network_isolated"`
	BinaryAvailable        bool                     `json:"binary_available"`
	BinaryPath             string                   `json:"binary_path,omitempty"`
}

type executorInspection struct {
	Name                     string                     `json:"name"`
	Simulated                bool                       `json:"simulated"`
	Summary                  string                     `json:"summary"`
	Capabilities             executor.Capabilities      `json:"capabilities"`
	SecurityBoundaryDefaults executor.SecurityBoundary  `json:"security_boundary_defaults"`
	Binary                   registry.BinaryInfo        `json:"binary"`
	VersionSupport           registry.VersionSupport    `json:"version_support"`
	AuthPrerequisites        registry.AuthPrerequisites `json:"auth_prerequisites"`
	EffectiveConfig          any                        `json:"effective_config"`
	SupportedConfigKeys      []string                   `json:"supported_config_keys"`
	SupportedFlags           []FlagSpec                 `json:"supported_flags"`
	UnsupportedPolicies      []string                   `json:"unsupported_policies"`
}

func inspectExecutor(reg registry.Registration, cfg runtimeConfig, local registry.LocalInspection) executorInspection {
	keys := []string{"default_model", "default_effort", reg.Name}
	for key := range reg.ConfigSchema {
		keys = append(keys, reg.Name+"."+key)
	}
	slices.Sort(keys)
	local.AuthPrerequisites.LiveAuthVerified = false
	effective := runtimeConfig{
		DefaultModel: cfg.DefaultModel, DefaultEffort: cfg.DefaultEffort,
		Executors: map[string]json.RawMessage{reg.Name: local.EffectiveConfig},
	}
	flags := slices.Concat(executorPolicyFlags(""), executorCheckFlags)
	return executorInspection{
		Name: reg.Name, Simulated: reg.Simulated, Summary: reg.Summary, Capabilities: reg.Capabilities,
		SecurityBoundaryDefaults: reg.SecurityDefaults, Binary: local.Binary, AuthPrerequisites: local.AuthPrerequisites,
		VersionSupport:  reg.VersionSupport,
		EffectiveConfig: effective, SupportedConfigKeys: keys, UnsupportedPolicies: reg.UnsupportedPolicies,
		SupportedFlags: describeFlags(&CommandSpec{Name: reg.Name, Flags: flags}),
	}
}

func (app application) runExecutors(ctx context.Context, action string, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	invalid := func() int {
		return commandError(stdout, stderr, "invalid_arguments", "invalid executor command options. See csm executors "+action+" --help.")
	}
	if action == "list" {
		if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
			return invalid()
		}
		cfg, _, err := app.loadRuntimeConfig(flags)
		if err != nil {
			return commandError(stdout, stderr, "invalid_config", err.Error())
		}
		items := make([]executorListItem, 0)
		for _, reg := range app.registry.List() {
			item := executorListItem{
				Name: reg.Name, Source: reg.Source, Plugin: reg.Plugin, Simulated: reg.Simulated, Summary: reg.Summary, Capabilities: reg.Capabilities,
				DefaultSandboxMode: reg.SecurityDefaults.SandboxMode, DefaultNetworkIsolated: reg.SecurityDefaults.NetworkIsolated,
			}
			if reg.Plugin != nil {
				item.EntryVerified = true
				if record, ok := app.pluginRecords[reg.Name]; ok {
					item.Manifest = &record.Manifest
				}
			} else {
				raw, err := cfg.executorConfig(reg, nil, nil)
				if err != nil {
					return commandError(stdout, stderr, "invalid_config", err.Error())
				}
				binary := reg.InspectLocal(raw, registry.AuthSelector{}).Binary
				item.BinaryAvailable, item.BinaryPath = binary.Available, binary.ResolvedPath
			}
			items = append(items, item)
		}
		return reportJSON(stdout, stderr, struct {
			Executors         []executorListItem      `json:"executors"`
			LiveAuthVerified  bool                    `json:"live_auth_verified"`
			PluginDiagnostics []pluginhost.Diagnostic `json:"plugin_diagnostics,omitempty"`
			Note              string                  `json:"note"`
		}{Executors: items, PluginDiagnostics: app.pluginDiagnostics,
			Note: "Plugin entries are verified statically. Use executors check to assess runtime readiness."})
	}

	name, err := parseNamedCommand(flags, args)
	if err != nil {
		return invalid()
	}
	reg, ok := app.registry.Lookup(name)
	if !ok {
		return commandError(stdout, stderr, "unknown_executor", "unknown executor. Use csm executors list to discover available names.")
	}
	cfg, _, err := app.loadRuntimeConfig(flags)
	var raw json.RawMessage
	if err == nil {
		raw, err = cfg.executorConfig(reg, nil, flags)
	}
	if action == "check" {
		req := readinessRequest(flags)
		req.Config, req.ConfigError = raw, errors.Join(err, req.ConfigError)
		return reportReadiness(stdout, stderr, reg.Check(ctx, req))
	}
	if err != nil {
		return commandError(stdout, stderr, "invalid_config", err.Error())
	}
	return reportJSON(stdout, stderr, inspectExecutor(reg, cfg, reg.InspectLocal(raw, registry.AuthSelector{})))
}

func parseNamedCommand(flags *flag.FlagSet, args []string) (string, error) {
	if err := flags.Parse(args); err != nil {
		return "", err
	}
	positional := flags.Args()
	if len(positional) == 0 || positional[0] == "" {
		return "", errors.New("name is required")
	}
	if err := flags.Parse(positional[1:]); err != nil {
		return "", err
	}
	if flags.NArg() != 0 {
		return "", errors.New("unexpected positional arguments")
	}
	return positional[0], nil
}

func readinessRequest(flags *flag.FlagSet) registry.CheckRequest {
	req := registry.CheckRequest{Timeout: flagValue[time.Duration](flags, "timeout"), Workspace: flagValue[string](flags, "workspace")}
	if flagWasSet(flags, "preflight") {
		req.Preflight = new(flagValue[bool](flags, "preflight"))
	}
	if req.Timeout < 0 {
		req.ConfigError = errors.New("--timeout must be non-negative")
	}
	if flagWasSet(flags, "workspace") && req.Workspace == "" {
		req.ConfigError = errors.New("--workspace must name a directory")
	}
	return req
}

func reportReadiness(stdout, stderr io.Writer, report registry.ReadinessReport) int {
	if !writeJSON(stdout, stderr, report) || !report.OK {
		return 1
	}
	return 0
}

func reportJSON(stdout, stderr io.Writer, value any) int {
	if !writeJSON(stdout, stderr, value) {
		return 1
	}
	return 0
}

func executionPolicy(policy workflow.BuilderPolicy) executor.Policy {
	return executor.Policy{
		Model: policy.Model, Effort: policy.Effort, IdleTimeout: time.Duration(policy.IdleTimeoutMs) * time.Millisecond,
		SandboxMode: policy.SandboxMode, NetworkAccess: policy.NetworkAccess, ApprovalMode: policy.ApprovalMode,
		RequireNativeSandbox: policy.RequireNativeSandbox, RequireNetworkIsolation: policy.RequireNetworkIsolation,
	}
}

func managedResources(snapshot workflow.ResourceSnapshot) executor.ManagedResources {
	return executor.ManagedResources{
		SkillsDir: snapshot.SkillsDir, SkillDigests: snapshot.SkillDigests, MCPEnabled: snapshot.MCPEnabled, MCPServerNames: snapshot.MCPServerNames,
	}
}
