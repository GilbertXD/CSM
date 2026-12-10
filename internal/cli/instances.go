package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type instanceInspection struct {
	instance.Inspection
	VersionSupport registry.VersionSupport `json:"version_support"`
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
	default:
		inspection, err := store.Inspect(name)
		if err != nil {
			return commandError(stdout, stderr, "instance_inspect", err.Error())
		}
		if action == "check" {
			return app.checkInstance(ctx, inspection, flags, stdout, stderr)
		}
		reg, ok := app.registry.Lookup(inspection.Executor)
		if !ok {
			return commandError(stdout, stderr, "unknown_executor", "instance executor is not registered")
		}
		return reportJSON(stdout, stderr, instanceInspection{Inspection: inspection, VersionSupport: reg.VersionSupport})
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
	config, err := instanceConfigInput(flagValue[string](flags, "executor-config"))
	if err == nil {
		config, err = reg.ValidateConfig(config)
	}
	if explicit := executorFlagValues(reg, flags); err == nil && len(explicit) != 0 {
		config, err = reg.ApplyFlagOverrides(config, explicit)
	}
	if err != nil {
		return commandError(stdout, stderr, "invalid_config", err.Error())
	}
	opts := instance.CreateOptions{
		SkillsDir: flagValue[string](flags, "skills-dir"), MCPFile: flagValue[string](flags, "mcp-file"),
	}
	skillsEnabled := flagValue[bool](flags, "skills-enabled")
	if opts.SkillsDir != "" && !flagWasSet(flags, "skills-enabled") {
		skillsEnabled = true
	}
	def := instance.Definition{
		Name: name, Executor: reg.Name, Description: flagValue[string](flags, "description"),
		Policy: policy, ExecutorConfig: config, Auth: registry.AuthSelector{
			EnvVar: flagValue[string](flags, "auth-env-var"), AuthSource: flagValue[string](flags, "auth-source"),
		},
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

func instanceConfigInput(source string) (json.RawMessage, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return json.RawMessage("{}"), nil
	}
	if strings.HasPrefix(source, "{") || json.Valid([]byte(source)) {
		return json.RawMessage(source), nil
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return nil, errors.New("cannot read --executor-config as a JSON object or file")
	}
	return data, nil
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
	if req.ConfigError == nil {
		cfg, _, err := app.loadRuntimeConfig(flags)
		req.ConfigError = err
		if err == nil {
			req.Config, req.ConfigError = cfg.executorConfig(reg, inspection.ExecutorConfig, executorFlagValues(reg, flags))
		}
	}
	if req.ConfigError != nil {
		report := registry.ReadinessReport{OK: true, Executor: reg.Name}
		report.Validate("config", req.ConfigError, "", "Check the instance definition and executor policy.")
		return reportReadiness(stdout, stderr, report)
	}
	req.Auth, req.Policy = inspection.Auth, inspection.Policy.ExecutionPolicy()
	req.Resources.MCPEnabled = inspection.Resources.MCPEnabled
	req.Resources.MCPServerNames = inspection.MCP.ServerNames
	if inspection.Resources.SkillsEnabled {
		req.Resources.SkillsDir = "skills"
	}
	return reportReadiness(stdout, stderr, reg.Check(ctx, req))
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
	explicit := executorFlagValues(reg, flags)
	raw, err := globals.executorConfig(reg, def.ExecutorConfig, explicit)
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
		if def.Resources.SkillsEnabled {
			resources.SkillsDir = "skills"
		}
		if err := reg.ValidatePolicy(effective, resources); err != nil {
			return err
		}
	}
	pinned := registry.RunConfig{
		Config: raw, BuildOptions: registry.BuildOptions{InstanceName: req.ExecutorSelection.BuilderInstance, Auth: def.Auth},
	}
	if reg.PrepareRun != nil {
		pinned, err = reg.PrepareRun(pinned, explicit)
		if err != nil {
			if executorErrorCode(err, "") == string(executor.FailureBinaryNotFound) {
				return executorVersionError{"executor_version_probe_failed", err.Error()}
			}
			return err
		}
	}
	if policy.IdleTimeoutMs == 0 && !flagWasSet(flags, "builder-idle-timeout") {
		policy.IdleTimeoutMs = millis(pinned.DefaultIdleTimeout)
	}
	if err := pinned.Auth.Validate(); err != nil {
		return err
	}
	pinned.Config, err = reg.ValidateConfig(pinned.Config)
	if err != nil {
		return err
	}
	version, err := pinBuilderVersion(ctx, reg, pinned.Config, flagValue[bool](flags, "allow-unverified-cli"))
	if err != nil {
		return err
	}
	req.ExecutorSelection.BuilderInstance = pinned.InstanceName
	req.BuilderConfig, req.BuilderAuth, req.BuilderPolicy = pinned.Config, pinned.Auth, workflowPolicy(policy)
	req.BuilderCLIVersion = version
	return nil
}
