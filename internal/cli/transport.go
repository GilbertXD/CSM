package cli

import (
	"context"
	"fmt"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// The allowlist only enters Execute, never the graph or the persisted policy.
func withTransport(ex executor.Executor, proxy *executor.ProxyConfig) executor.Executor {
	if env := (runtimeConfig{Proxy: proxy}).proxyEnv(); ex != nil && len(env) != 0 {
		return proxyExecutor{Executor: ex, env: env}
	}
	return ex
}

type transportStatus struct {
	Enabled    *bool  `json:"enabled,omitempty"`
	Source     string `json:"source"`
	Consistent bool   `json:"consistent"`
}

func describeTransport(proxy *executor.ProxyConfig) transportStatus {
	if proxy == nil {
		return transportStatus{Source: "legacy_unknown"}
	}
	enabled := proxy.HTTPProxy != "" || proxy.HTTPSProxy != "" || proxy.ALLProxy != ""
	return transportStatus{Enabled: &enabled, Source: "run_snapshot", Consistent: true}
}

// Recheck the pinned direct workspace before consuming a pause.
func checkResumeBuilder(ctx context.Context, reg registry.Registration, req workflow.RunRequest, next int, runDir string) error {
	if err := executor.ValidateWorkspace(req.Workspace); err != nil {
		return err
	}
	envID := fmt.Sprintf("env-%03d", next)
	if err := validateLayout(reg, req, runDir, next, envID); err != nil {
		return err
	}
	policy, resources := executionPolicy(req.BuilderPolicy), managedResources(req.BuilderResources)
	if err := reg.ValidatePolicy(policy, resources); err != nil {
		return err
	}
	report := reg.Check(ctx, registry.CheckRequest{
		Config: req.BuilderConfig, Auth: req.BuilderAuth, Workspace: req.Workspace,
		Policy: policy, Resources: resources, Preflight: new(false),
	})
	if err := checkFailure(report, req.BuilderCLIVersion); err != nil {
		return err
	}
	if reg.Plugin != nil && !report.AuthPrerequisites.LocalPrerequisitesMet {
		return executorVersionError{"executor_not_ready", "Local authentication prerequisites failed. The checkpoint is unchanged."}
	}
	return ctx.Err()
}
