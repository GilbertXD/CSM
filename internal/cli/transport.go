package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/storage"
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

// Legacy confirmation deliberately bypasses normal config loading. No current
// preferences or unrelated adapter settings may alter a paused execution.
func confirmTransport(flags *flag.FlagSet, legacyBuilder, real bool) (*executor.ProxyConfig, error) {
	if !flagWasSet(flags, "confirm-transport-from") {
		if legacyBuilder && real {
			return nil, executorVersionError{"transport_unknown", "Schema 12 has no transport snapshot. Confirm the original proxy with --confirm-transport-from <config.json> or use an empty object for no proxy."}
		}
		return nil, nil
	}
	if !legacyBuilder {
		return nil, errors.New("--confirm-transport-from requires a schema 12 Builder resume")
	}
	path := flagValue[string](flags, "confirm-transport-from")
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("transport confirmation requires a regular configuration file")
	}
	data, err := os.ReadFile(path)
	var fields map[string]json.RawMessage
	if err != nil || registry.DecodeConfig(data, &fields) != nil {
		return nil, errors.New("transport confirmation requires a JSON object with unique keys")
	}
	if len(fields) == 0 {
		return &executor.ProxyConfig{}, nil
	}
	proxy, err := decodeProxyConfig(fields[proxyConfigKey])
	if err != nil {
		return nil, errors.New("expected an explicit, credential-free proxy object in the original configuration or {} for no proxy")
	}
	return proxy, nil
}

func checkResumeBuilder(ctx context.Context, reg registry.Registration, req workflow.RunRequest, meta storage.RunMetadata, runDir string) error {
	if err := executor.ValidateWorkspace(req.Workspace); err != nil {
		return err
	}
	envID := fmt.Sprintf("env-%03d", meta.NextSessionEnvSeq)
	if meta.Status != workflow.StatusPausedLimit && !meta.StateSnapshot.ForceNewBuilderSession && req.BuilderPolicy.SessionAction != workflow.SessionActionNew && req.BuilderPolicy.SessionAction != "" {
		session := meta.StateSnapshot.BuilderSession
		if session == nil || meta.BuilderSession == nil || *session != *meta.BuilderSession {
			return executorVersionError{"invalid_resume", "No matching Builder session is available to continue."}
		}
		if err := executor.ValidateSessionRequest(reg.Capabilities, executor.SessionRef{
			Executor: session.Executor, SessionID: session.SessionID, EnvID: session.EnvID, Action: executor.SessionAction(req.BuilderPolicy.SessionAction), RecoveryKey: session.RecoveryKey,
		}); err != nil {
			return err
		}
		envID = session.EnvID
	}
	if err := validateLayout(reg, req, runDir, meta.NextStepSeq, envID); err != nil {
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
