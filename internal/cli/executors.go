package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/executor/audit"
	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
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
	ex, err := reg.Build(raw, registry.BuildOptions{
		InstanceName:   req.ExecutorSelection.BuilderInstance,
		Auth:           req.BuilderAuth,
		DispatchBudget: app.dispatchBudget,
	})
	if err != nil {
		return nil, err
	}
	if reg.Plugin == nil && app.dispatchBudget != nil && app.dispatchBudget.IncludeSimulated() {
		ex = dispatchbudget.WrapExecutor(ex, app.dispatchBudget, req.ExecutorSelection.BuilderInstance)
	}
	return ex, nil
}

type executorVersionError struct {
	code    string
	message string
}

func (err executorVersionError) Error() string     { return err.message }
func (err executorVersionError) ErrorCode() string { return err.code }

func probeBuilderVersion(ctx context.Context, reg registry.Registration, config json.RawMessage) (registry.CLIVersionReport, error) {
	return validateVersionReport(reg, reg.ProbeVersion(ctx, config))
}
func validateVersionReport(reg registry.Registration, report registry.CLIVersionReport) (registry.CLIVersionReport, error) {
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

func pinReadinessVersion(ctx context.Context, reg registry.Registration, config json.RawMessage, evidence *registry.CLIVersionReport, allowUnverified bool) (workflow.CLIVersionSnapshot, error) {
	var report registry.CLIVersionReport
	var err error
	if evidence == nil || evidence.ProbeOK && !reg.Simulated && evidence.BinarySHA256 == "" {
		report, err = probeBuilderVersion(ctx, reg, config)
	} else {
		report, err = validateVersionReport(reg, registry.EvaluateCompatibility(reg.VersionSupport, *evidence))
	}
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
	PolicyStatus      string                     `json:"policy_status"`
	PolicyDigest      string                     `json:"policy_digest,omitempty"`
	PolicyDescription *cepp.DescribePolicyResult `json:"policy_description,omitempty"`
	PolicyProbed      bool                       `json:"policy_probed"`

	Name                     string                       `json:"name"`
	Simulated                bool                         `json:"simulated"`
	Summary                  string                       `json:"summary"`
	Capabilities             executor.Capabilities        `json:"capabilities"`
	SecurityBoundaryDefaults executor.SecurityBoundary    `json:"security_boundary_defaults"`
	Binary                   registry.BinaryInfo          `json:"binary"`
	VersionSupport           registry.VersionSupport      `json:"version_support"`
	AuthPrerequisites        registry.AuthPrerequisites   `json:"auth_prerequisites"`
	AuthContract             registry.AuthContract        `json:"auth_contract"`
	EnvironmentContract      registry.EnvironmentContract `json:"environment_contract"`
	VerificationStatus       registry.VerificationStatus  `json:"verification_status"`
	Audit                    *audit.Report                `json:"audit,omitempty"`
	EffectiveConfig          any                          `json:"effective_config"`
	SupportedConfigKeys      []string                     `json:"supported_config_keys"`
	CommandFlags             map[string][]FlagSpec        `json:"command_flags"`
	SupportedFlagsScope      string                       `json:"supported_flags_scope"`
	SupportedFlags           []FlagSpec                   `json:"supported_flags"`
	UnsupportedPolicies      []string                     `json:"unsupported_policies"`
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
	tree := commandTree()
	commands := map[string][]FlagSpec{"executors check": describeFlags(tree.child("executors").child("check")), "instances check": describeFlags(tree.child("instances").child("check")), "run": describeFlags(tree.child("run"))}
	return executorInspection{
		Name: reg.Name, Simulated: reg.Simulated, Summary: reg.Summary, Capabilities: reg.Capabilities,
		SecurityBoundaryDefaults: reg.SecurityDefaults, Binary: local.Binary, AuthPrerequisites: local.AuthPrerequisites,
		VersionSupport: reg.VersionSupport, AuthContract: reg.AuthContract, EnvironmentContract: reg.EnvironmentContract,
		EffectiveConfig: effective, SupportedConfigKeys: keys, UnsupportedPolicies: reg.UnsupportedPolicies,
		SupportedFlags: commands["executors check"], CommandFlags: commands, SupportedFlagsScope: "command syntax only",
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
		if flagValue[bool](flags, "brief") {
			return app.listBrief(ctx, cfg, stdout, stderr)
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
	auth := authFlagsSelection(flags, registry.AuthSelector{})
	if action == "check" {
		req := readinessRequest(flags)
		live := flagValue[bool](flags, "live-auth")
		req.Config, req.Auth, req.ConfigError = raw, auth, errors.Join(err, req.ConfigError)
		app.resolved.check(ctx, reg, cfg, instance.Definition{}, flags, &req)
		if live && err == nil {
			req.Policy.Env = cfg.proxyEnv()
			guard, budgetErr := resolveCommandDispatchBudget(flags, "", "check-live-auth:"+reg.Name, false)
			if budgetErr != nil {
				return commandError(stdout, stderr, "invalid_arguments", budgetErr.Error())
			}
			if guard != nil {
				app.dispatchBudget = guard
				ctx = dispatchbudget.WithGuard(ctx, guard)
			}
		}
		return app.checkExecutor(ctx, reg, req, "", live, stdout, stderr)
	}
	if err != nil {
		return commandError(stdout, stderr, "invalid_config", err.Error())
	}
	if action == "audit" {
		return app.runExecutorAudit(ctx, reg, flags, raw, auth, stdout, stderr)
	}
	if action == "verify" {
		mode := registry.VerificationMode(flagValue[string](flags, "mode"))
		if mode != registry.VerificationOffline && mode != registry.VerificationLive {
			return commandError(stdout, stderr, "invalid_arguments", "--mode must be offline or live")
		}
		req := readinessRequest(flags)
		req.Config, req.Auth = raw, auth
		if mode == registry.VerificationLive {
			req.Policy.Env = cfg.proxyEnv()
			guard, budgetErr := resolveCommandDispatchBudget(flags, "", "verify-live:"+reg.Name, false)
			if budgetErr != nil {
				return commandError(stdout, stderr, "invalid_arguments", budgetErr.Error())
			}
			if guard != nil {
				app.dispatchBudget = guard
				ctx = dispatchbudget.WithGuard(ctx, guard)
			}
		}
		req.Policy.Timeout = flagValue[time.Duration](flags, "step-timeout")
		if req.Policy.Timeout < 0 {
			return commandError(stdout, stderr, "invalid_arguments", "--step-timeout must be non-negative")
		}
		if req.ConfigError == nil && req.Workspace != "" {
			req.ConfigError = executor.ValidateWorkspace(req.Workspace)
		}
		if req.ConfigError != nil {
			return commandError(stdout, stderr, "invalid_arguments", req.ConfigError.Error())
		}
		if err := app.resolved.merge(reg, cfg, instance.Policy{}, flags, ""); err != nil {
			return commandError(stdout, stderr, executorErrorCode(err, "invalid_arguments"), err.Error())
		}
		if flagValue[bool](flags, "bind-existing-verification") {
			evidencePath := flagValue[string](flags, "audit-evidence")
			if evidencePath == "" {
				return commandError(stdout, stderr, "invalid_arguments", "--bind-existing-verification requires --audit-evidence")
			}
			if reg.Plugin == nil || app.plugins == nil {
				return commandError(stdout, stderr, "invalid_audit_evidence", "plugin verification store is unavailable")
			}
			pinned, err := prepareExecutorRun(ctx, reg, req.Config, req.Auth, "", req.Workspace)
			if err != nil {
				return commandError(stdout, stderr, executorErrorCode(err, "executor_verification"), err.Error())
			}
			stored, err := app.plugins.LoadVerification(ctx, reg.Name)
			if err != nil {
				return commandError(stdout, stderr, "executor_verification", "no existing verification record to bind: "+err.Error())
			}
			if stored.Mode != registry.VerificationLive || !stored.Summary.OK {
				return commandError(stdout, stderr, "executor_verification", "existing verification record is not a passing live verification")
			}
			cliVer := registry.CLIVersionReport{
				BinaryPath:   stored.CLIVersion.BinaryPath,
				BinarySHA256: stored.CLIVersion.BinarySHA256,
				Normalized:   stored.CLIVersion.Normalized,
				ProbeOK:      true,
			}
			if reg.ProbeVersion != nil {
				if probed := reg.ProbeVersion(ctx, pinned.Config); probed.ProbeOK {
					cliVer = probed
				}
			}
			curBinding, err := pluginhost.NewVerificationBinding(*reg.Plugin, cliVer, pinned.Config, pinned.Auth)
			if err != nil {
				return commandError(stdout, stderr, "executor_verification", err.Error())
			}
			if status := stored.ValidateBinding(curBinding); status.Status != "valid" || !status.OK {
				return commandError(stdout, stderr, "executor_verification", "existing live verification binding is stale or invalid: "+status.Reason)
			}
			storedReport := acceptance.Report{
				Executor: reg.Name, Mode: stored.Mode, CLIVersion: cliVer,
				Summary: stored.Summary, Gates: stored.Gates,
			}
			if err := app.persistAuditEvidence(ctx, reg, req, storedReport, evidencePath); err != nil {
				return commandError(stdout, stderr, "invalid_audit_evidence", err.Error())
			}
			return reportJSON(stdout, stderr, map[string]any{
				"executor": reg.Name, "bound_existing_live_verification": true, "mode": stored.Mode,
			})
		}
		report, _, err := app.verifyExecutorEnvironment(ctx, reg, req, "", mode)
		if err != nil {
			return commandError(stdout, stderr, executorErrorCode(err, "executor_verification"), err.Error())
		}
		if evidencePath := flagValue[string](flags, "audit-evidence"); evidencePath != "" {
			if err := app.persistAuditEvidence(ctx, reg, req, report, evidencePath); err != nil {
				return commandError(stdout, stderr, "invalid_audit_evidence", err.Error())
			}
		} else if mode == registry.VerificationLive && report.Summary.OK && reg.Plugin != nil && app.plugins != nil {
			if err := app.persistLiveGateAudit(ctx, reg, req, report); err != nil {
				return commandError(stdout, stderr, "invalid_audit_evidence", err.Error())
			}
		}
		evidence := struct {
			acceptance.Report
			*resolution
			Overrides []string `json:"fixture_overrides"`
		}{report, app.resolved, []string{"isolated_workspace", "tool_network_disabled", "turn_timeout", "provider_request_budget", "fixture_resources"}}
		if writeJSON(stdout, stderr, evidence) && report.Summary.OK {
			return 0
		}
		return 1
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return commandError(stdout, stderr, "invalid_auth", err.Error())
	}
	if _, err := reg.ResolveAuth(auth, home); err != nil {
		return commandError(stdout, stderr, "invalid_auth", err.Error())
	}
	inspection := inspectExecutor(reg, cfg, reg.InspectLocal(raw, auth))
	refresh := flagValue[bool](flags, "refresh-policy")
	verification, policy, err := app.inspectBinding(ctx, reg, raw, auth, "", "", refresh)
	if err != nil && refresh {
		return commandError(stdout, stderr, "policy_unavailable", "Local policy refresh failed. Check the selected CLI, authentication prerequisites and adapter protocol.")
	}
	inspection.VerificationStatus = verification
	inspection.PolicyStatus, inspection.PolicyDescription, inspection.PolicyDigest, inspection.PolicyProbed = policy.Status, policy.Description, policy.SHA256, policy.Probed
	auditReport := app.evaluateStaticAudit(ctx, reg, raw, auth, nil, "")
	inspection.Audit = &auditReport
	return reportJSON(stdout, stderr, inspection)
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
	req := registry.CheckRequest{Preflight: new(false), Timeout: flagValue[time.Duration](flags, "timeout"), Workspace: flagValue[string](flags, "workspace")}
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
	return executor.Policy{HostReadOnly: policy.Permissions != nil && policy.Permissions.Denied("workspace_write"),
		Model: policy.Model, Effort: policy.Effort, IdleTimeout: time.Duration(policy.IdleTimeoutMs) * time.Millisecond,
		SandboxMode: policy.SandboxMode, NetworkAccess: policy.NetworkAccess, ApprovalMode: policy.ApprovalMode,
		RequireNativeSandbox: policy.RequireNativeSandbox, RequireNetworkIsolation: policy.RequireNetworkIsolation,
	}
}

func managedResources(snapshot workflow.ResourceSnapshot) executor.ManagedResources {
	return executor.ManagedResources{
		InstructionsFile: snapshot.InstructionsFile, InstructionsDigest: snapshot.InstructionsDigest,
		RulesDir: snapshot.RulesDir, RuleDigests: snapshot.RuleDigests,
		MCPFile: snapshot.MCPFile, MCPDigest: snapshot.MCPDigest,
		SkillsDir: snapshot.SkillsDir, SkillDigests: snapshot.SkillDigests, MCPEnabled: snapshot.MCPEnabled, MCPServerNames: snapshot.MCPServerNames,
	}
}

func authFlagsSelection(flags *flag.FlagSet, auth registry.AuthSelector) registry.AuthSelector {
	if flagWasSet(flags, "auth-mode") {
		auth.Mode = registry.AuthMode(flagValue[string](flags, "auth-mode"))
	}
	if flagWasSet(flags, "auth-env-var") {
		auth.EnvVar = flagValue[string](flags, "auth-env-var")
	}
	if flagWasSet(flags, "auth-source") {
		auth.AuthSource = flagValue[string](flags, "auth-source")
	}
	if flagWasSet(flags, "auth-home") {
		auth.AuthHome = flagValue[string](flags, "auth-home")
	}
	if flagWasSet(flags, "allow-auth-refresh") {
		auth.AllowNativeAuthRefresh = flagValue[bool](flags, "allow-auth-refresh")
	}
	return auth
}

func prepareExecutorRun(ctx context.Context, reg registry.Registration, config json.RawMessage, auth registry.AuthSelector, name, workspace string) (registry.RunConfig, error) {
	pinned := registry.RunConfig{Config: config, BuildOptions: registry.BuildOptions{Auth: auth, InstanceName: name}}
	var err error
	if reg.PrepareRun != nil {
		pinned, err = reg.PrepareRun(ctx, pinned)
		if err != nil {
			return pinned, err
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return pinned, err
	}
	pinned.Auth, err = reg.ResolveAuth(pinned.Auth, home, workspace)
	if err != nil {
		return pinned, err
	}
	pinned.Config, err = reg.ValidateConfig(pinned.Config)
	return pinned, err
}

type verifiedReadiness struct {
	resolution
	registry.ReadinessReport
	Verification *acceptance.Report `json:"verification,omitempty"`
}

func (app application) checkExecutor(ctx context.Context, reg registry.Registration, req registry.CheckRequest, instanceName string, live bool, stdout, stderr io.Writer) int {
	if live {
		req.Preflight = new(false)
	}
	report := reg.Check(ctx, req)
	if report.OK {
		if err := app.resolved.verifyIdentity(report.CLIVersion); err != nil {
			report.Validate("cli_version", err, "", "Check CLI identity and refresh policy.")
		}
		if req.ConfigError != nil {
			report.Validate("config", req.ConfigError, "", "Check executor configuration and policy.")
		}
	}
	// Reports from all registration sources observe the same trust boundary.
	report.LiveAuthVerified = false
	report.AuthPrerequisites.LiveAuthVerified = false
	if report.Level == registry.AuthVerifyLivePassed || report.Level == registry.AuthVerifyLiveFailed {
		report.AuthVerification = registry.AuthVerification{
			Level: registry.AuthVerifyLocalOnly, AuthMode: report.AuthPrerequisites.ResolvedMode,
		}
	}
	if !live || !report.OK {
		if !writeJSON(stdout, stderr, verifiedReadiness{ReadinessReport: report, resolution: *app.resolved}) || !report.OK {
			return 1
		}
		return 0
	}
	pinned := registry.RunConfig{Config: req.Config, BuildOptions: registry.BuildOptions{InstanceName: instanceName, Auth: req.Auth}}
	verification := acceptance.Run(ctx, acceptance.Request{
		Registration: reg, Config: pinned.Config, Auth: pinned.Auth, Mode: registry.VerificationLive,
		Workspace: req.Workspace, Timeout: req.Timeout, Policy: req.Policy, AuthOnly: true,
	})
	if verification.AuthRejected {
		status, err := app.persistEnvironmentVerification(ctx, reg, pinned, verification)
		if err != nil {
			report.Validate("live_auth", err, "", "")
			return reportReadiness(stdout, stderr, report)
		}
		report.VerificationStatus = status
	}
	report.AuthVerification = verification.Auth
	report.OK = report.OK && verification.Gates[6].Status == registry.GatePassed
	// Return evidence only for the two checks performed. The persisted
	// approval remains a distinct, full eight-gate decision.
	verification.Gates = []registry.GateResult{verification.Gates[0], verification.Gates[6]}
	verification.Summary = registry.SummarizeVerification(verification.Mode, verification.Gates, verification.Auth.LiveAuthVerified)
	verification.Summary.OK = report.OK
	if !writeJSON(stdout, stderr, verifiedReadiness{resolution: *app.resolved, ReadinessReport: report, Verification: &verification}) || !report.OK {
		return 1
	}
	return 0
}

func (app application) verifyExecutorEnvironment(ctx context.Context, reg registry.Registration, req registry.CheckRequest, instanceName string, mode registry.VerificationMode) (acceptance.Report, registry.VerificationStatus, error) {
	ctx, cancel := executionContext(ctx, req.Timeout)
	defer cancel()
	if mode == registry.VerificationLive {
		if err := app.pluginRecords[reg.Name].CheckSandboxComposition(); err != nil {
			return acceptance.Report{}, registry.VerificationStatus{}, err
		}
	}
	pinned, err := prepareExecutorRun(ctx, reg, req.Config, req.Auth, instanceName, req.Workspace)
	if err != nil {
		return acceptance.Report{}, registry.VerificationStatus{}, err
	}
	if err := app.resolved.match(ctx, reg, pinned); err != nil {
		return acceptance.Report{}, registry.VerificationStatus{}, err
	}
	policy := app.resolved.Policy.ExecutionPolicy()
	policy.Timeout, policy.Env = req.Policy.Timeout, req.Policy.Env
	if policy.IdleTimeout == 0 {
		policy.IdleTimeout = pinned.DefaultIdleTimeout
	}
	report := acceptance.Run(ctx, acceptance.Request{
		Registration: reg, Config: pinned.Config, Auth: pinned.Auth, Mode: mode,
		Workspace: req.Workspace, Timeout: req.Timeout, Policy: policy,
		Assemble: app.verificationAssembly,
		NewSessionRun: func(ctx context.Context, sandbox acceptance.SessionRunRequest) (acceptance.SessionRun, error) {
			return verificationSessions(ctx, sandbox, pinned)
		},
	})
	status, err := app.persistEnvironmentVerification(ctx, reg, pinned, report)
	return report, status, err
}

func (app application) verificationAssembly(_ context.Context, req acceptance.AssemblyRequest) (acceptance.Assembly, error) {
	store, err := instance.New(filepath.Join(req.Root, "instances"), app.registry)
	if err != nil {
		return acceptance.Assembly{}, err
	}
	const name = "verification-instance"
	def := instance.Definition{
		Name: name, Executor: req.Registration.Name, Auth: req.Auth, ExecutorConfig: req.Config,
		Resources: instance.Resources{SkillsEnabled: req.Instance.SkillsDir != "", MCPEnabled: req.Instance.MCPFile != ""},
	}
	if err := store.Create(def, instance.CreateOptions{
		SkillsDir: req.Instance.SkillsDir, MCPFile: req.Instance.MCPFile, SystemInstruction: req.Instance.Instructions,
	}); err != nil {
		return acceptance.Assembly{}, err
	}
	baseline, err := store.Open(name)
	if err != nil {
		return acceptance.Assembly{}, err
	}
	defer baseline.Close()
	configDir := filepath.Join(req.Root, "executors", name, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return acceptance.Assembly{}, err
	}
	snapshot, err := instance.AssembleRun(configDir, baseline, instance.RunAssemblyInput{
		Instructions: req.Run.Instructions, RulesDir: req.Run.RulesDir, SkillsDir: req.Run.SkillsDir, MCPFile: req.Run.MCPFile,
	}, req.Registration, req.Auth)
	if err != nil {
		return acceptance.Assembly{}, err
	}
	instruction, err := instance.ReadSnapshotInstruction(configDir, snapshot)
	if err != nil {
		return acceptance.Assembly{}, err
	}
	return acceptance.Assembly{
		InstanceDir: filepath.Join(store.Dir(), name), ConfigDir: configDir, SystemInstruction: instruction,
		Resources: managedResources(workflow.ResourceSnapshot(snapshot)),
	}, nil
}

func verificationSessions(_ context.Context, req acceptance.SessionRunRequest, pinned registry.RunConfig) (acceptance.SessionRun, error) {
	store, err := storage.New(req.Root, orchestration.GraphVersion)
	if err != nil {
		return acceptance.SessionRun{}, err
	}
	const id = "executor-verification"
	lock, err := store.CreateRun(id)
	if err != nil {
		return acceptance.SessionRun{}, err
	}
	if err := store.Commit(storage.RunMetadata{
		RunID: id, Status: workflow.StatusRunning, Workspace: req.Workspace,
		RoleModes:         workflow.RoleModes{Builder: workflow.RoleModeExecutor},
		ExecutorSelection: workflow.ExecutorSelection{Builder: req.Registration.Name},
		BuilderConfig:     pinned.Config, BuilderAuth: pinned.Auth,
	}, workflow.ExecutionTrace{}); err != nil {
		return acceptance.SessionRun{}, errors.Join(err, lock.Close())
	}
	return acceptance.SessionRun{
		Allocate: func(_ context.Context, session executor.SessionRef) (acceptance.Step, error) {
			step, err := store.AllocateStepForSession(id, req.Registration.Name, workflow.ExecutionModeBuild,
				workflow.SessionAction(session.Action), session.EnvID)
			return acceptance.Step{ID: step.StepID, EnvID: step.SessionEnvID, Dirs: executor.ExecutionDirs{
				InstanceConfigDir: step.InstanceConfigDir, SessionDataDir: step.SessionDataDir, StepArtifactDir: step.StepArtifactDir,
			}}, err
		},
		Cleanup: func(context.Context) error {
			err := store.RequireNoResidualProcesses(id)
			if executorErrorCode(err, "") == "residual_process_running" {
				return acceptance.ErrCleanupLocked
			}
			return err
		},
		Close: lock.Close,
	}, nil
}
