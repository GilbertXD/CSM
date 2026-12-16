package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/permission"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type instanceInspection struct {
	PolicyEvidence registry.PolicyStatus `json:"policy_evidence"`
	instance.Inspection
	VersionSupport     registry.VersionSupport     `json:"version_support"`
	VerificationStatus registry.VerificationStatus `json:"verification_status"`
}

func (app application) openInstanceStore(flags *flag.FlagSet) (*instance.Store, error) {
	dir := flagValue[string](flags, "instances-dir")
	if flagWasSet(flags, "instances-dir") && dir == "" {
		return nil, errors.New("--instances-dir must name a directory")
	}
	return instance.New(dir, app.registry)
}

func (app application) runInstances(ctx context.Context, action string, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	var name string
	var err error
	switch action {
	case "list", "create":
		err = flags.Parse(args)
		if err == nil && flags.NArg() != 0 {
			err = errors.New("unexpected positional arguments")
		}
	default:
		name, err = parseNamedCommand(flags, args)
	}
	if err != nil {
		return commandError(stdout, stderr, "invalid_arguments", err.Error())
	}
	store, err := app.openInstanceStore(flags)
	if err != nil {
		return commandError(stdout, stderr, "instances_dir", err.Error())
	}
	switch action {
	case "list":
		items, err := store.List()
		if err != nil {
			return commandError(stdout, stderr, "instance_list", err.Error())
		}
		return reportJSON(stdout, stderr, struct {
			InstancesDir string              `json:"instances_dir"`
			Instances    []instance.ListItem `json:"instances"`
		}{store.Dir(), items})
	case "create":
		return app.createInstance(store, flags, stdout, stderr)
	case "update":
		change := flagWasSet(flags, "description") || flagWasSet(flags, "permissions")
		for _, option := range executorPolicyFlags("") {
			change = change || flagWasSet(flags, option.Name)
		}
		if !change {
			return commandError(stdout, stderr, "invalid_arguments", "provide a description or policy change")
		}
		err = store.Update(name, func(policy *instance.Policy, description *string) error {
			if flagWasSet(flags, "description") {
				*description = flagValue[string](flags, "description")
			}
			updated, err := applyExecutorPolicyFlags(flags, *policy, "")
			*policy = updated
			return err
		})
		if err != nil {
			return commandError(stdout, stderr, "instance_update", err.Error())
		}
		return reportJSON(stdout, stderr, map[string]string{"updated": name})
	case "remove":
		runs, err := openStore(flags)
		if err == nil {
			err = store.Remove(name, runs.HasActiveLockedRunForInstance)
		}
		if err != nil {
			var inUse *instance.ErrInstanceInUse
			if errors.As(err, &inUse) {
				return commandError(stdout, stderr, "instance_in_use", err.Error())
			}
			return commandError(stdout, stderr, "instance_remove", err.Error())
		}
		return reportJSON(stdout, stderr, map[string]string{"removed": name})
	case "check":
		inspection, err := store.InspectStatic(name)
		if err != nil {
			return commandError(stdout, stderr, "instance_inspect", err.Error())
		}
		return app.checkInstance(ctx, inspection, flags, stdout, stderr)
	default:
		inspection, err := store.Inspect(name)
		if err != nil {
			return commandError(stdout, stderr, "instance_inspect", err.Error())
		}
		reg, ok := app.registry.Lookup(inspection.Executor)
		if !ok {
			return commandError(stdout, stderr, "unknown_executor", "instance executor is not registered")
		}
		status := registry.VerificationStatus{Status: "missing"}
		policy := registry.PolicyStatus{Status: "unknown"}
		refresh := flagValue[bool](flags, "refresh-policy")
		if reg.Plugin != nil {
			cfg, _, configErr := app.loadRuntimeConfig(flags)
			if configErr == nil {
				var raw json.RawMessage
				raw, configErr = cfg.executorConfig(reg, inspection.ExecutorConfig, nil)
				if configErr == nil {
					var probeErr error
					status, policy, probeErr = app.inspectBinding(ctx, reg, raw, inspection.Auth, inspection.Name, "", refresh)
					if refresh && probeErr != nil {
						return commandError(stdout, stderr, "policy_unavailable", "Local instance policy refresh failed. Check the selected configuration and CLI.")
					}
				}
			}
			if configErr != nil {
				if refresh {
					return commandError(stdout, stderr, "invalid_config", "Cannot resolve the selected instance configuration.")
				}
				status = registry.VerificationStatus{Status: "stale", Reason: "Could not resolve effective Instance configuration."}
			}
		}
		return reportJSON(stdout, stderr, instanceInspection{PolicyEvidence: policy, Inspection: inspection, VersionSupport: reg.VersionSupport, VerificationStatus: status})
	}
}

func (app application) createInstance(store *instance.Store, flags *flag.FlagSet, stdout, stderr io.Writer) int {
	name := flagValue[string](flags, "name")
	reg, err := app.selectedRegistration(flagValue[string](flags, "executor"))
	if name == "" || err != nil {
		return commandError(stdout, stderr, "invalid_arguments", "--name and a registered --executor are required")
	}
	policy, err := applyExecutorPolicyFlags(flags, instance.Policy{}, "")
	if err != nil {
		return commandError(stdout, stderr, "invalid_arguments", err.Error())
	}
	config, err := executorConfigInput(flagValue[string](flags, "executor-config"))
	if err == nil {
		err = validateExecutorOverrides(config)
	}
	if err == nil {
		config, err = reg.ValidateConfig(config)
	}
	if err != nil {
		return commandError(stdout, stderr, "invalid_config", err.Error())
	}
	opts := instance.CreateOptions{
		SkillsDir: flagValue[string](flags, "skills-dir"), MCPFile: flagValue[string](flags, "mcp-file"),
		SystemInstruction:     flagValue[string](flags, "system-instruction"),
		SystemInstructionFile: flagValue[string](flags, "system-instruction-file"),
	}
	skillsEnabled := flagValue[bool](flags, "skills-enabled")
	if opts.SkillsDir != "" && !flagWasSet(flags, "skills-enabled") {
		skillsEnabled = true
	}
	def := instance.Definition{
		Name: name, Executor: reg.Name, Description: flagValue[string](flags, "description"),
		Policy: policy, ExecutorConfig: config, Auth: authFlagsSelection(flags, registry.AuthSelector{}),
		Resources: instance.Resources{SkillsEnabled: skillsEnabled, MCPEnabled: flagValue[bool](flags, "mcp-enabled")},
	}
	if err := store.Create(def, opts); err != nil {
		switch {
		case errors.Is(err, instance.ErrInstanceExists):
			return commandError(stdout, stderr, "instance_exists", err.Error())
		default:
			return commandError(stdout, stderr, executorErrorCode(err, "instance_create"), err.Error())
		}
	}
	return reportJSON(stdout, stderr, map[string]string{"name": name, "executor": reg.Name})
}

func (app application) checkInstance(ctx context.Context, inspection instance.Inspection, flags *flag.FlagSet, stdout, stderr io.Writer) int {
	reg, err := app.selectedRegistration(inspection.Executor)
	if err != nil {
		return commandError(stdout, stderr, "unknown_executor", err.Error())
	}
	req := readinessRequest(flags)
	if inspection.PolicyError != "" {
		req.ConfigError = errors.New(inspection.PolicyError)
	}
	var cfg runtimeConfig
	if req.ConfigError == nil {
		cfg, _, err = app.loadRuntimeConfig(flags)
		req.ConfigError = err
		if err == nil {
			req.Config, req.ConfigError = cfg.executorConfig(reg, inspection.ExecutorConfig, flags)

		}
	}
	if req.ConfigError != nil {
		report := registry.ReadinessReport{OK: true, Executor: reg.Name}
		report.Validate("config", req.ConfigError, "", "Check the instance definition and executor policy.")
		return reportReadiness(stdout, stderr, report)
	}
	req.Auth = inspection.Auth
	req.Resources.MCPEnabled = inspection.Resources.MCPEnabled
	if req.Resources.MCPEnabled {
		req.Resources.MCPServerNames = inspection.MCP.ServerNames
	}
	if inspection.Resources.PromptEnabled {
		req.Resources.InstructionsFile = "prompt.md"
	}
	if inspection.Resources.SkillsEnabled {
		req.Resources.SkillsDir = "skills"
	}
	app.resolved.check(ctx, reg, cfg, inspection.Definition, flags, &req)
	if flagValue[bool](flags, "live-auth") {
		req.Policy.Env = cfg.proxyEnv()
	}
	return app.checkExecutor(ctx, reg, req, inspection.Name, flagValue[bool](flags, "live-auth"), stdout, stderr)
}

func readPermissions(flags *flag.FlagSet, name string) (permission.Profile, error) {
	if !flagWasSet(flags, name) {
		return nil, nil
	}
	src := flagValue[string](flags, name)
	if src == "" {
		return nil, fmt.Errorf("--%s needs a JSON object or file", name)
	}
	raw, err := executorConfigInput(src)
	var p permission.Profile
	if err != nil || registry.DecodeConfig(raw, &p) != nil {
		return nil, fmt.Errorf("invalid --%s profile", name)
	}
	return p, p.Validate()
}

func (r *resolution) resolvePermissions(reg registry.Registration, cfg runtimeConfig, base instance.Policy, task permission.Profile, res executor.ManagedResources) error {
	var preset permission.Profile
	if base.Permissions != nil {
		preset = *base.Permissions
	}
	snapshot, err := permission.Resolve(reg, r.Policy.ExecutionPolicy(), cfg.Proxy, res, cfg.Permissions, preset, task)
	if err != nil {
		return executorVersionError{"policy_unsupported", err.Error()}
	}
	r.Permissions = &snapshot
	return nil
}

func applyExecutorPolicyFlags(flags *flag.FlagSet, policy instance.Policy, prefix string) (instance.Policy, error) {
	if prefix == "" && flagWasSet(flags, "permissions") {
		p, err := readPermissions(flags, "permissions")
		if err != nil {
			return policy, err
		}
		policy.Permissions = &p
	}
	for _, field := range []struct {
		name   string
		target *string
	}{
		{prefix + "model", &policy.Model}, {prefix + "effort", &policy.Effort},
		{prefix + "sandbox-mode", &policy.SandboxMode}, {prefix + "approval-mode", &policy.ApprovalMode},
	} {
		if flagWasSet(flags, field.name) {
			*field.target = flagValue[string](flags, field.name)
		}
	}
	for _, field := range []struct {
		name   string
		target *bool
	}{
		{"require-native-sandbox", &policy.RequireNativeSandbox}, {"require-network-isolation", &policy.RequireNetworkIsolation},
		{prefix + "network-access", &policy.NetworkAccess},
	} {
		if flagWasSet(flags, field.name) {
			*field.target = flagValue[bool](flags, field.name)
		}
	}
	if flagWasSet(flags, prefix+"network-access") {
		policy.NetworkExplicit = true
	}
	idleFlag := prefix + "idle-timeout"
	if flagWasSet(flags, idleFlag) {
		idleTimeout := flagValue[time.Duration](flags, idleFlag)
		if idleTimeout < 0 {
			return policy, fmt.Errorf("--%s must be non-negative", idleFlag)
		}
		policy.IdleTimeoutMs = millis(idleTimeout)
	}
	sessionFlag := prefix + "session-action"
	if flagWasSet(flags, sessionFlag) {
		policy.SessionAction = executor.SessionAction(flagValue[string](flags, sessionFlag))
		if policy.SessionAction != executor.SessionActionNew && policy.SessionAction != executor.SessionActionContinue {
			return policy, fmt.Errorf("--%s must be new or continue", sessionFlag)
		}
	}
	return policy, nil
}

func millis(duration time.Duration) int64 {
	if duration > 0 {
		return max(1, duration.Milliseconds())
	}
	return duration.Milliseconds()
}

func workflowPolicy(policy instance.Policy) workflow.BuilderPolicy {
	return workflow.BuilderPolicy{
		Model: policy.Model, Effort: policy.Effort, SandboxMode: policy.SandboxMode, ApprovalMode: policy.ApprovalMode,
		RequireNativeSandbox: policy.RequireNativeSandbox, RequireNetworkIsolation: policy.RequireNetworkIsolation,
		NetworkAccess: policy.NetworkAccess, IdleTimeoutMs: policy.IdleTimeoutMs, SessionAction: workflow.SessionAction(policy.SessionAction),
	}
}

func executorErrorCode(err error, fallback string) string {
	var tagged workflow.CodedError
	if errors.As(err, &tagged) && tagged.ErrorCode() != "" {
		return tagged.ErrorCode()
	}
	return fallback
}

func (app application) configureBuilder(ctx context.Context, req *workflow.RunRequest, globals runtimeConfig, def instance.Definition, flags *flag.FlagSet, baseline *instance.Instance, input instance.RunAssemblyInput, task permission.Profile) error {
	reg, err := app.selectedRegistration(req.ExecutorSelection.Builder)
	if err != nil {
		return err
	}
	raw, err := globals.executorConfig(reg, def.ExecutorConfig, flags)
	if err != nil {
		return err
	}
	if err := app.resolved.merge(reg, globals, def.Policy, flags, "builder-"); err != nil {
		return err
	}
	for _, name := range []string{"internet", "lan", "local_service", "local_listen"} {
		if d := task[name]; d.Allow != nil && !*d.Allow {
			app.resolved.Policy.NetworkAccess = false
		}
	}
	auth := authFlagsSelection(flags, def.Auth)
	if def.Name != "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		resolved, err := reg.ResolveAuth(auth, home, req.Workspace)
		if err != nil || resolved != def.Auth {
			return executorVersionError{"invalid_arguments", "run authentication options conflict with the selected instance"}
		}
		auth = resolved
	}
	check := registry.CheckRequest{Config: raw, Auth: auth, Workspace: req.Workspace, Preflight: new(false)}
	if err := app.resolved.prepare(ctx, reg, &check, def, flags, "builder-"); err != nil {
		if executorErrorCode(err, "") == string(executor.FailureBinaryNotFound) {
			return executorVersionError{"executor_version_probe_failed", err.Error()}
		}
		return err
	}
	if baseline != nil || !input.IsZero() {
		snapshot, err := instance.PreviewRun(baseline, input, reg, check.Auth)
		if err != nil {
			return executorVersionError{executorErrorCode(err, "invalid_instance_snapshot"), err.Error()}
		}
		req.BuilderResources = workflow.ResourceSnapshot(snapshot)
	}
	if req.VerifierConfig.VerifyRepairSessionAction == workflow.SessionActionContinue && !reg.Capabilities.SessionResume {
		return executorVersionError{"policy_unsupported", "Verification repair continuation requires session resume capability."}
	}
	check.Resources = managedResources(req.BuilderResources)
	if err := app.resolved.resolvePermissions(reg, globals, def.Policy, task, check.Resources); err != nil {
		return err
	}
	if err := reg.ValidatePolicy(check.Policy, check.Resources); err != nil {
		return err
	}
	report := reg.Check(ctx, check)
	version, err := pinReadinessVersion(ctx, reg, check.Config, report.CLIVersion, flagValue[bool](flags, "allow-unverified-cli"))
	if err != nil {
		return err
	}
	if err := app.resolved.verifyIdentity(report.CLIVersion); err != nil {
		return err
	}
	if err := checkFailure(report, version); err != nil {
		return err
	}
	req.BuilderConfig, req.BuilderAuth, req.BuilderPolicy = check.Config, check.Auth, workflowPolicy(app.resolved.Policy)
	req.BuilderPolicy.RoleVersion = workflow.RoleVersion
	req.BuilderPolicy.Permissions = app.resolved.Permissions
	req.ExecutorSelection.BuilderInstance = app.resolved.instanceName
	req.BuilderCLIVersion = version
	if reg.Plugin != nil {
		req.BuilderPlugin = pluginSnapshot(reg.Name, *reg.Plugin)
	}
	return nil
}
