package pluginhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/cepp"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

// Registration exposes static metadata and hooks that are pinned to this
// discovery record. Each live hook rechecks that pin under the store lock.
func (s *Store) Registration(record PluginRecord) registry.Registration {
	manifest := record.Manifest
	adapter := &pluginExecutor{store: s, record: record}
	return registry.Registration{
		Name: manifest.Name, Source: "plugin", Simulated: manifest.Simulated, Summary: manifest.Summary,
		Plugin: &registry.PluginMetadata{
			PluginVersion: manifest.PluginVersion, ProtocolVersion: manifest.ProtocolVersion,
			ManifestSHA256: record.ManifestSHA256, EntryPath: record.EntryPath, EntrySHA256: manifest.EntrySHA256,
		},
		Capabilities: executor.Capabilities(manifest.Capabilities), SecurityDefaults: executor.SecurityBoundary(manifest.SecurityDefaults),
		ConfigSchema: manifest.ConfigSchema, UnsupportedPolicies: manifest.UnsupportedPolicies,
		VersionSupport: registry.VersionSupport(manifest.VersionSupport),
		DefaultConfig:  func() json.RawMessage { return bytes.Clone(manifest.DefaultConfig) },
		ValidateConfig: adapter.validateConfig, InspectLocal: adapter.inspectLocal, ProbeVersion: adapter.probeVersion,
		Check: adapter.check, PrepareRun: adapter.prepareRun, Build: adapter.build,
	}
}

type pluginExecutor struct {
	store  *Store
	record PluginRecord
	config json.RawMessage
	opts   registry.BuildOptions
}

var _ executor.Executor = (*pluginExecutor)(nil)

func (e *pluginExecutor) Name() string { return e.record.Manifest.Name }

func (e *pluginExecutor) Capabilities() executor.Capabilities {
	return executor.Capabilities(e.record.Manifest.Capabilities)
}

func (e *pluginExecutor) build(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
	if err := opts.Auth.Validate(); err != nil {
		return nil, err
	}
	if opts.InstanceName != "" && !registry.ValidName(opts.InstanceName) {
		return nil, errors.New("invalid plugin instance name")
	}
	config, err := e.validateConfig(raw)
	if err != nil {
		return nil, err
	}
	return &pluginExecutor{store: e.store, record: e.record, config: config, opts: opts}, nil
}

func (e *pluginExecutor) call(ctx context.Context, authEnv string, method cepp.Method, params, result any) error {
	return callControl(ctx, e.record.EntryPath, authEnv, method, params, result, func(ctx context.Context, cmd *exec.Cmd) error {
		return e.store.start(ctx, e.record, func(string) error { return cmd.Start() })
	})
}

func (e *pluginExecutor) validateConfig(raw json.RawMessage) (json.RawMessage, error) {
	if !validObject(raw) {
		return nil, errors.New("invalid plugin configuration object")
	}
	var result cepp.ValidateConfigResult
	if err := e.call(context.Background(), "", cepp.MethodValidateConfig, cepp.ConfigParams{Config: raw}, &result); err != nil {
		return nil, err
	}
	if err := configResultError(result.Config, result.Error); err != nil {
		return nil, err
	}
	return result.Config, nil
}

func validObject(raw json.RawMessage) bool {
	value := jsontext.Value(raw)
	return value.Kind() == '{' && value.IsValid()
}

func configResultError(config json.RawMessage, detail *cepp.ErrorDetail) error {
	if detail != nil {
		if jsontext.Value(config).Kind() != 'n' {
			return protocolError("plugin returned configuration together with a domain error")
		}
		return decodeFailure(detail, executor.NewRedactor(nil))
	}
	if !validObject(config) {
		return protocolError("plugin returned an invalid configuration object")
	}
	return nil
}

func (e *pluginExecutor) inspectLocal(raw json.RawMessage, auth registry.AuthSelector) registry.LocalInspection {
	var result cepp.InspectLocalResult
	if !validObject(raw) || auth.Validate() != nil ||
		e.call(context.Background(), auth.EnvVar, cepp.MethodInspectLocal, cepp.InspectLocalParams{Config: raw, Auth: cepp.AuthSelector(auth)}, &result) != nil ||
		configResultError(result.EffectiveConfig, result.Error) != nil {
		return registry.LocalInspection{}
	}
	redactor := authRedactor(auth)
	return registry.LocalInspection{
		Binary: registry.BinaryInfo{
			Available: result.Binary.Available, ResolvedPath: redactor.String(result.Binary.ResolvedPath), Source: redactor.String(result.Binary.Source),
		},
		AuthPrerequisites: registry.AuthPrerequisites{
			EnvAPIKeySet: result.AuthPrerequisites.EnvAPIKeySet, AuthFilePath: redactor.String(result.AuthPrerequisites.AuthFilePath),
			AuthFilePresent: result.AuthPrerequisites.AuthFilePresent, LocalPrerequisitesMet: result.AuthPrerequisites.LocalPrerequisitesMet,
			Note: redactor.String(result.AuthPrerequisites.Note),
		},
		EffectiveConfig: redactor.AgentOutput(executor.AgentOutput{Structured: result.EffectiveConfig}).Structured,
	}
}

func (e *pluginExecutor) prepareRun(ctx context.Context, run registry.RunConfig) (registry.RunConfig, error) {
	var result cepp.PrepareRunResult
	params := cepp.PrepareRunParams{Config: run.Config, InstanceName: run.InstanceName, Auth: cepp.AuthSelector(run.Auth)}
	if err := e.call(ctx, "", cepp.MethodPrepareRun, params, &result); err != nil {
		return run, err
	}
	if err := configResultError(result.Config, result.Error); err != nil {
		return run, err
	}
	auth := registry.AuthSelector(result.Auth)
	if auth.Validate() != nil || auth.EnvVar != run.Auth.EnvVar ||
		(run.InstanceName != "" && run.InstanceName != result.InstanceName) ||
		(result.InstanceName != "" && !registry.ValidName(result.InstanceName)) ||
		result.DefaultIdleTimeoutMs < 0 || result.DefaultIdleTimeoutMs > math.MaxInt64/int64(time.Millisecond) {
		return run, protocolError("invalid plugin run preparation result")
	}
	run.Config, run.Auth, run.InstanceName = result.Config, auth, result.InstanceName
	run.DefaultIdleTimeout = time.Duration(result.DefaultIdleTimeoutMs) * time.Millisecond
	return run, nil
}

func (e *pluginExecutor) probeVersion(ctx context.Context, raw json.RawMessage) registry.CLIVersionReport {
	var result cepp.ProbeVersionResult
	if !validObject(raw) {
		result.ProbeError = "Invalid configuration for plugin version probe."
	} else if err := e.call(ctx, "", cepp.MethodProbeVersion, cepp.ConfigParams{Config: raw}, &result); err != nil {
		result = cepp.ProbeVersionResult{ProbeError: err.Error()}
	}
	return e.evaluateVersion(ctx, result)
}

func (e *pluginExecutor) evaluateVersion(ctx context.Context, result cepp.ProbeVersionResult) registry.CLIVersionReport {
	report := registry.CLIVersionReport{ProbeError: result.ProbeError}
	if result.ProbeOK && result.ProbeError == "" {
		path, digest, err := targetIdentity(ctx, result.BinaryPath)
		switch {
		case err != nil || !validSHA256(result.BinarySHA256) || digest != result.BinarySHA256:
			report.ProbeError = "Could not verify the target CLI path and SHA-256 reported by the plugin."
		case len(result.Raw) > 256 || strings.TrimSpace(result.Raw) == "" ||
			strings.ContainsFunc(result.Raw, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }):
			report.ProbeError = "Plugin returned invalid target CLI version text."
		default:
			report.BinaryPath, report.BinarySHA256, report.ProbeOK = path, digest, true
			report.Raw, report.Normalized = result.Raw, result.Normalized
		}
	}
	return registry.EvaluateCompatibility(registry.VersionSupport(e.record.Manifest.VersionSupport), report)
}

func targetIdentity(ctx context.Context, path string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	if !filepath.IsAbs(path) {
		return "", "", errors.New("expected absolute target path")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", err
	}
	file, err := os.OpenFile(resolved, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", "", errors.New("expected a regular executable target")
	}
	hash := sha256.New()
	_, err = io.Copy(hash, contextReader{ctx, file})
	return resolved, hex.EncodeToString(hash.Sum(nil)), err
}

func (e *pluginExecutor) check(ctx context.Context, req registry.CheckRequest) registry.ReadinessReport {
	report := registry.ReadinessReport{OK: true, Executor: e.Name()}
	err := req.ConfigError
	if err == nil {
		err = req.Auth.Validate()
	}
	if err == nil {
		err = e.validatePolicy(req.Policy, req.Resources)
	}
	if err == nil && (!validObject(req.Config) || req.Timeout < 0) {
		err = errors.New("invalid plugin readiness input")
	}
	if err != nil {
		report.Validate("config", err, "", "Check plugin configuration and policy.")
		return report
	}
	params := cepp.CheckReadinessParams{
		Config: req.Config, Auth: cepp.AuthSelector(req.Auth), Workspace: req.Workspace,
		TimeoutMs: millis(req.Timeout), Preflight: req.Preflight, Policy: wirePolicy(req.Policy), Resources: cepp.ManagedResources(req.Resources),
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	var result cepp.CheckReadinessResult
	redactor := authRedactor(req.Auth)
	if err := e.call(ctx, req.Auth.EnvVar, cepp.MethodCheckReadiness, params, &result); err != nil {
		report.Validate("plugin", errors.New(redactor.String(err.Error())), "", "Check the plugin installation.")
		return report
	}
	report.OK = result.OK
	// Readiness leaves live auth unverified because the host cannot verify the plugin's claim.
	for _, check := range result.Checks {
		if check.Name == "cli_version" {
			continue
		}
		if !check.OK {
			report.OK = false
		}
		report.Checks = append(report.Checks, registry.ReadinessCheck{
			Name: redactor.String(check.Name), OK: check.OK, Skipped: check.Skipped,
			Message: redactor.String(check.Message), Hint: redactor.String(check.Hint),
		})
	}
	if result.CLIVersion != nil {
		version := e.evaluateVersion(ctx, *result.CLIVersion)
		version.ProbeError = redactor.String(version.ProbeError)
		version.Raw = redactor.String(version.Raw)
		if redactor.String(version.BinaryPath) != version.BinaryPath {
			version = e.evaluateVersion(ctx, cepp.ProbeVersionResult{ProbeError: "Plugin CLI path contained a credential."})
		}
		report.AddCLIVersion(version)
	} else if report.OK || len(report.Checks) == 0 {
		report.AddCLIVersion(e.evaluateVersion(ctx, cepp.ProbeVersionResult{ProbeError: "Plugin readiness omitted target CLI version evidence."}))
	}
	return report
}

func authRedactor(auth registry.AuthSelector) executor.Redactor {
	return executor.NewRedactorForValues([]string{os.Getenv(auth.EnvVar)})
}

func millis(d time.Duration) int64 {
	if d > 0 {
		return max(1, d.Milliseconds())
	}
	return d.Milliseconds()
}

func wirePolicy(p executor.Policy) cepp.Policy {
	return cepp.Policy{
		RequireNativeSandbox: p.RequireNativeSandbox, RequireNetworkIsolation: p.RequireNetworkIsolation,
		NetworkAccess: p.NetworkAccess, SandboxMode: p.SandboxMode, ApprovalMode: p.ApprovalMode,
		Model: p.Model, Effort: p.Effort, TimeoutMs: millis(p.Timeout), IdleTimeoutMs: millis(p.IdleTimeout),
		MaxStderrBytes: int64(p.MaxStderrBytes), MaxStdoutLineBytes: int64(p.MaxStdoutLineBytes),
	}
}

func (e *pluginExecutor) validatePolicy(p executor.Policy, resources ...executor.ManagedResources) error {
	if err := executor.ValidatePolicy(e.Capabilities(), p, resources...); err != nil {
		return err
	}
	return executor.ValidateSecurityDefaults(executor.SecurityBoundary(e.record.Manifest.SecurityDefaults), p)
}

func (e *pluginExecutor) Preflight(ctx context.Context, req executor.PreflightRequest) error {
	if err := e.validatePolicy(req.Policy); err != nil {
		return err
	}
	if err := executor.ValidateWorkspace(req.Workspace); err != nil {
		return err
	}
	params := cepp.PreflightParams{Config: e.config, InstanceName: e.opts.InstanceName, Auth: cepp.AuthSelector(e.opts.Auth),
		Workspace: req.Workspace, Policy: wirePolicy(req.Policy)}
	if req.Policy.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Policy.Timeout)
		defer cancel()
	}
	redactor := authRedactor(e.opts.Auth)
	var result cepp.PreflightResult
	if err := e.call(ctx, e.opts.Auth.EnvVar, cepp.MethodPreflight, params, &result); err != nil {
		if ctx.Err() != nil {
			return contextFailure(ctx.Err())
		}
		return protocolError(redactor.String(err.Error()))
	}
	if result.Error != nil {
		return decodeFailure(result.Error, redactor)
	}
	return nil
}

func decodeFailure(detail *cepp.ErrorDetail, redactor executor.Redactor) *executor.ExecutionError {
	if detail.ValidateFailure() != nil {
		return protocolError("invalid plugin domain failure")
	}
	return &executor.ExecutionError{Outcome: executor.OutcomeStatus(detail.Outcome), Kind: executor.FailureKind(detail.FailureKind),
		Message: redactor.String(detail.Message), Retryable: detail.Retryable}
}
