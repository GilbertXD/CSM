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
	"github.com/GilbertXD/CSM/internal/workflow"
)

type instanceInspection struct {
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
		if reg.Plugin != nil {
			cfg, _, configErr := app.loadRuntimeConfig(flags)
			if configErr == nil {
				var raw json.RawMessage
				raw, configErr = cfg.executorConfig(reg, inspection.ExecutorConfig, nil)
				if configErr == nil {
					status = app.probeEnvironmentStatus(ctx, reg, raw, inspection.Auth, inspection.Name, "")
				}
			}
			if configErr != nil {
				status = registry.VerificationStatus{Status: "stale", Reason: "Could not resolve effective Instance configuration."}
			}
		}
		return reportJSON(stdout, stderr, instanceInspection{Inspection: inspection, VersionSupport: reg.VersionSupport, VerificationStatus: status})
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
	var proxy map[string]string
	if req.ConfigError == nil {
		cfg, _, err := app.loadRuntimeConfig(flags)
		req.ConfigError = err
		if err == nil {
			req.Config, req.ConfigError = cfg.executorConfig(reg, inspection.ExecutorConfig, flags)
			if flagValue[bool](flags, "live-auth") {
				proxy = cfg.proxyEnv()
			}
		}
	}
	if req.ConfigError != nil {
		report := registry.ReadinessReport{OK: true, Executor: reg.Name}
		report.Validate("config", req.ConfigError, "", "Check the instance definition and executor policy.")
		return reportReadiness(stdout, stderr, report)
	}
	req.Auth, req.Policy = inspection.Auth, inspection.Policy.ExecutionPolicy()
	req.Policy.Env = proxy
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
	return app.checkExecutor(ctx, reg, req, inspection.Name, flagValue[bool](flags, "live-auth"), stdout, stderr)
}

func applyExecutorPolicyFlags(flags *flag.FlagSet, policy instance.Policy, prefix string) (instance.Policy, error) {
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

func (app application) configureBuilder(ctx context.Context, req *workflow.RunRequest, globals runtimeConfig, def instance.Definition, flags *flag.FlagSet) error {
	reg, err := app.selectedRegistration(req.ExecutorSelection.Builder)
	if err != nil {
		return err
	}
	raw, err := globals.executorConfig(reg, def.ExecutorConfig, flags)
	if err != nil {
		return err
	}
	policy := def.Policy
	if policy.Model == "" {
		policy.Model = globals.DefaultModel
	}
	if policy.Effort == "" {
		policy.Effort = globals.DefaultEffort
	}
	policy, err = applyExecutorPolicyFlags(flags, policy, "builder-")
	if err != nil {
		return err
	}
	if policy.SandboxMode == "" {
		policy.SandboxMode = reg.SecurityDefaults.SandboxMode
	}
	if policy.ApprovalMode == "" {
		policy.ApprovalMode = reg.SecurityDefaults.ApprovalMode
	}
	policy.RequireNativeSandbox = policy.RequireNativeSandbox || reg.SecurityDefaults.NativeSandboxEnforced
	policy.RequireNetworkIsolation = policy.RequireNetworkIsolation || reg.SecurityDefaults.NetworkIsolated
	if policy.SessionAction == "" {
		policy.SessionAction = executor.SessionActionNew
	}
	effective := policy.ExecutionPolicy()
	if err := executor.ValidateSecurityDefaults(reg.SecurityDefaults, effective); err != nil {
		return err
	}
	if def.Name != "" {
		resources := executor.ManagedResources{MCPEnabled: def.Resources.MCPEnabled}
		if def.Resources.PromptEnabled {
			resources.InstructionsFile = "prompt.md"
		}
		if def.Resources.SkillsEnabled {
			resources.SkillsDir = "skills"
		}
		if err := reg.ValidatePolicy(effective, resources); err != nil {
			return err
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
	pinned, err := prepareExecutorRun(ctx, reg, raw, auth, req.ExecutorSelection.BuilderInstance, req.Workspace)
	if err != nil {
		if executorErrorCode(err, "") == string(executor.FailureBinaryNotFound) {
			return executorVersionError{"executor_version_probe_failed", err.Error()}
		}
		return err
	}
	if def.Name != "" && (pinned.Auth != def.Auth || pinned.InstanceName != def.Name) {
		return errors.New("executor changed the selected instance authentication or identity")
	}
	if policy.IdleTimeoutMs == 0 && !flagWasSet(flags, "builder-idle-timeout") {
		policy.IdleTimeoutMs = millis(pinned.DefaultIdleTimeout)
	}
	version, err := pinBuilderVersion(ctx, reg, pinned.Config, flagValue[bool](flags, "allow-unverified-cli"))
	if err != nil {
		return err
	}
	req.ExecutorSelection.BuilderInstance = pinned.InstanceName
	req.BuilderConfig, req.BuilderAuth, req.BuilderPolicy = pinned.Config, pinned.Auth, workflowPolicy(policy)
	req.BuilderCLIVersion = version
	if reg.Plugin != nil {
		req.BuilderPlugin = pluginSnapshot(reg.Name, *reg.Plugin)
	}
	return app.verifyBuilderEnvironment(ctx, *req)
}
