package cli

import (
	"context"
	"errors"
	"flag"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/permission"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// Keep launch state (including credential references) out of public explanations.
type policyField struct {
	Value  string `json:"value"`
	Source string `json:"source"`
}
type resolution struct {
	Permissions   *permission.Snapshot `json:"effective_permissions,omitempty"`
	instanceName  string
	identity      *registry.CLIVersionReport
	PolicyStatus  string              `json:"policy_status,omitempty"`
	PolicyDigest  string              `json:"policy_digest,omitempty"`
	Warnings      []preferenceWarning `json:"warnings,omitempty"`
	executor      string
	WorkspaceMode workflow.WorkspaceMode `json:"workspace_mode,omitempty"`
	Deferred      []string               `json:"deferred_checks,omitempty"`
	Blocker       *problem               `json:"blocker,omitempty"`
	Effective     map[string]policyField `json:"effective,omitempty"`
	Policy        instance.Policy        `json:"policy"`
	Unchecked     []string               `json:"unchecked"`
}

func (r *resolution) merge(reg registry.Registration, cfg runtimeConfig, base instance.Policy, flags *flag.FlagSet, prefix string) error {
	r.executor = reg.Name
	r.Effective = make(map[string]policyField)
	p, err := applyExecutorPolicyFlags(flags, base, prefix)
	if err != nil {
		return err
	}
	inherit := func(name string, value *string, fallback string) {
		source := "instance"
		switch {
		case flagWasSet(flags, prefix+name):
			source = "flag"
		case *value != "":
		case fallback != "":
			*value, source = fallback, "global.default_"+name
		default:
			source = "native_default"
		}
		r.Effective[name] = policyField{*value, source}
	}
	inherit("model", &p.Model, cfg.DefaultModel)
	inherit("effort", &p.Effort, cfg.DefaultEffort)
	if p.SandboxMode == "" {
		p.SandboxMode = reg.SecurityDefaults.SandboxMode
	}
	if p.ApprovalMode == "" {
		p.ApprovalMode = reg.SecurityDefaults.ApprovalMode
	}
	p.RequireNativeSandbox = p.RequireNativeSandbox || reg.SecurityDefaults.NativeSandboxEnforced
	p.RequireNetworkIsolation = p.RequireNetworkIsolation || reg.SecurityDefaults.NetworkIsolated
	if reg.Plugin != nil && !reg.Simulated && !flagWasSet(flags, prefix+"network-access") && !p.RequireNetworkIsolation && !base.NetworkExplicit {
		p.NetworkAccess = true
		var preset permission.Profile
		if base.Permissions != nil {
			preset = *base.Permissions
		}
		for _, profile := range []permission.Profile{cfg.Permissions, preset} {
			for _, name := range []string{"internet", "lan", "local_service", "local_listen"} {
				if d := profile[name]; d.Allow != nil && !*d.Allow {
					p.NetworkAccess = false
				}
			}
		}
	}
	if p.SessionAction == "" {
		p.SessionAction = executor.SessionActionNew
	}
	r.Policy = p
	r.Unchecked = []string{"account_model_access", "quota", "runtime_tool_access"}
	if p.SessionAction != executor.SessionActionNew {
		return executorVersionError{"policy_unsupported", "session_action requires a saved session. Start with new and request continuation on resume."}
	}
	return reg.ValidatePolicy(p.ExecutionPolicy(), executor.ManagedResources{})
}

func (r *resolution) prepare(ctx context.Context, reg registry.Registration, req *registry.CheckRequest, def instance.Definition, flags *flag.FlagSet, prefix string) error {
	pinned, err := prepareExecutorRun(ctx, reg, req.Config, req.Auth, def.Name, req.Workspace)
	if err != nil {
		return err
	}
	if def.Name != "" && (pinned.Auth != def.Auth || pinned.InstanceName != def.Name) {
		return errors.New("executor changed the selected instance authentication or identity")
	}
	if r.Policy.IdleTimeoutMs == 0 && !flagWasSet(flags, prefix+"idle-timeout") {
		r.Policy.IdleTimeoutMs = millis(pinned.DefaultIdleTimeout)
	}
	if err := r.match(ctx, reg, pinned); err != nil {
		return err
	}
	r.instanceName = pinned.InstanceName
	req.Config, req.Auth, req.Policy = pinned.Config, pinned.Auth, r.Policy.ExecutionPolicy()
	return nil
}

func (r *resolution) check(ctx context.Context, reg registry.Registration, cfg runtimeConfig, def instance.Definition, flags *flag.FlagSet, req *registry.CheckRequest) {
	err := r.merge(reg, cfg, def.Policy, flags, "")
	r.Unchecked = append(r.Unchecked, "task", "run_resources", "execution_directories")
	if req.Workspace == "" {
		r.Unchecked = append(r.Unchecked, "workspace")
	}
	if req.ConfigError == nil {
		req.ConfigError = err
	}
	if req.ConfigError != nil {
		return
	}
	req.Policy = r.Policy.ExecutionPolicy()
	if err := r.resolvePermissions(reg, cfg, def.Policy, nil, req.Resources); err != nil {
		req.ConfigError = err
		return
	}
	if err := r.prepare(ctx, reg, req, def, flags, ""); err != nil {
		// A missing executable is diagnosed alongside the independent auth checks.
		if executorErrorCode(err, "") != string(executor.FailureBinaryNotFound) {
			req.ConfigError = err
		}
	}
}

func checkFailure(report registry.ReadinessReport, version workflow.CLIVersionSnapshot) error {
	if report.OK {
		return nil
	}
	failedVersion := false
	for _, c := range report.Checks {
		if c.OK || c.Skipped {
			continue
		}
		switch c.Name {
		case "cli_version":
			failedVersion = true
			continue
		case "auth", "auth_prerequisites":
			return executorVersionError{"auth_error", "Local authentication prerequisites failed. Check the selected credential source with executors check."}
		case "policy", "config":
			return executorVersionError{"policy_unsupported", "Adapter rejected the policy without a field diagnosis. Inspect the selected executor and its overrides."}
		default:
			return executorVersionError{"env_error", "Executor readiness failed. Use executors check with the same workspace and policy."}
		}
	}
	if failedVersion && version.UnverifiedAllowed {
		return nil
	}
	return executorVersionError{"env_error", "Adapter did not confirm local readiness."}
}
