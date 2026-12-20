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
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// Registration exposes static metadata and hooks that are pinned to this
// discovery record. Each live hook rechecks that pin under the store lock.
func (s *Store) Registration(record PluginRecord) registry.Registration {
	manifest := record.Manifest
	adapter := &pluginExecutor{store: s, record: record}
	return registry.Registration{
		ReadOnlyCodexHome: runtime.GOOS == "darwin", Name: manifest.Name, Source: "plugin", Simulated: manifest.Simulated, Summary: manifest.Summary,
		Plugin: &registry.PluginMetadata{
			PluginVersion: manifest.PluginVersion, ProtocolVersion: manifest.ProtocolVersion,
			ManifestSHA256: record.ManifestSHA256, EntryPath: record.EntryPath, EntrySHA256: manifest.EntrySHA256,
		},
		Capabilities: executor.Capabilities(manifest.Capabilities), SecurityDefaults: executor.SecurityBoundary(manifest.SecurityDefaults),
		AuthContract: registry.AuthContract(manifest.AuthContract), EnvironmentContract: registry.EnvironmentContract(manifest.EnvironmentContract),
		ConfigSchema: manifest.ConfigSchema, UnsupportedPolicies: manifest.UnsupportedPolicies,
		VersionSupport: registry.VersionSupport(manifest.VersionSupport),
		DefaultConfig:  func() json.RawMessage { return bytes.Clone(manifest.DefaultConfig) },
		ValidateConfig: adapter.validateConfig, InspectLocal: adapter.inspectLocal, ProbeVersion: adapter.probeVersion,
		PolicyDescription: adapter.policyDescription,
		Check:             adapter.check, PrepareRun: adapter.prepareRun, Build: adapter.build,
		VerifyFixtures: adapter.verifyFixtures, VerifyContract: adapter.verifyContract,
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
	auth, err := e.resolveAuth(opts, "")
	if err != nil {
		return nil, err
	}
	if opts.InstanceName != "" && !registry.ValidName(opts.InstanceName) {
		return nil, errors.New("invalid plugin instance name")
	}
	built := *e
	opts.Auth = auth
	built.opts = opts
	config, err := built.validateConfig(raw)
	if err != nil {
		return nil, err
	}
	built.config = config
	return &built, nil
}

func (e *pluginExecutor) resolveAuth(opts registry.BuildOptions, workspace string) (registry.AuthSelector, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return registry.AuthSelector{}, err
	}
	manifest := e.record.Manifest
	reg := registry.Registration{Name: e.Name(), AuthContract: registry.AuthContract(manifest.AuthContract),
		EnvironmentContract: registry.EnvironmentContract(manifest.EnvironmentContract)}
	effectiveHome := home
	if opts.VerificationHome != "" {
		if !filepath.IsAbs(opts.VerificationHome) {
			return registry.AuthSelector{}, errors.New("verification home must be absolute")
		}
		if err := isolation.ValidateIsolatedPath(opts.VerificationHome, home, manifest.EnvironmentContract.ProtectedHostPaths, workspace, e.store.Dir()); err != nil {
			return registry.AuthSelector{}, err
		}
		root, err := openDir(nil, filepath.Clean(opts.VerificationHome), true)
		if err != nil {
			return registry.AuthSelector{}, err
		}
		root.Close()
		effectiveHome = opts.VerificationHome
	}
	auth, err := reg.ResolveAuth(opts.Auth, effectiveHome, workspace, e.store.Dir())
	if err == nil && effectiveHome != home && auth.AuthHome != "" {
		err = isolation.ValidateIsolatedPath(auth.AuthHome, home, manifest.EnvironmentContract.ProtectedHostPaths, workspace, e.store.Dir())
	}
	return auth, err
}

func (e *pluginExecutor) call(ctx context.Context, authEnv string, method cepp.Method, params, result any) error {
	return callControl(ctx, e.record, e.opts.VerificationHome, authEnv, method, params, result, func(ctx context.Context, cmd *exec.Cmd) error {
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
	if err := configResultError(result.Config, result.Error, executor.Redactor{}); err != nil {
		return nil, err
	}
	return result.Config, nil
}

func validObject(raw json.RawMessage) bool {
	value := jsontext.Value(raw)
	return value.Kind() == '{' && value.IsValid()
}

func configResultError(config json.RawMessage, detail *cepp.ErrorDetail, redactor executor.Redactor) error {
	if detail != nil {
		if jsontext.Value(config).Kind() != 'n' {
			return protocolError("plugin returned configuration together with a domain error")
		}
		return decodeFailure(detail, redactor)
	}
	if !validObject(config) {
		return protocolError("plugin returned an invalid configuration object")
	}
	return nil
}

func (e *pluginExecutor) inspectLocal(raw json.RawMessage, auth registry.AuthSelector) registry.LocalInspection {
	opts := e.opts
	opts.Auth = auth
	auth, err := e.resolveAuth(opts, "")
	if err != nil || !validObject(raw) {
		return registry.LocalInspection{}
	}
	redactor, err := optionalAuthRedactor(auth)
	if err != nil {
		return registry.LocalInspection{AuthPrerequisites: e.authPrerequisites(auth, cepp.AuthPrerequisites{}, executor.Redactor{})}
	}
	return e.inspectResolved(context.Background(), raw, auth, redactor)
}

func (e *pluginExecutor) inspectResolved(ctx context.Context, raw json.RawMessage, auth registry.AuthSelector, redactor executor.Redactor) registry.LocalInspection {
	var result cepp.InspectLocalResult
	if e.call(ctx, auth.EnvVar, cepp.MethodInspectLocal, cepp.InspectLocalParams{Config: raw, Auth: cepp.AuthSelector(auth)}, &result) != nil ||
		configResultError(result.EffectiveConfig, result.Error, redactor) != nil {
		return registry.LocalInspection{AuthPrerequisites: e.authPrerequisites(auth, cepp.AuthPrerequisites{}, redactor)}
	}
	return registry.LocalInspection{
		Binary: registry.BinaryInfo{
			Available: result.Binary.Available, ResolvedPath: redactor.String(result.Binary.ResolvedPath), Source: redactor.String(result.Binary.Source),
		},
		AuthPrerequisites: e.authPrerequisites(auth, result.AuthPrerequisites, redactor),
		EffectiveConfig:   redactor.AgentOutput(executor.AgentOutput{Structured: result.EffectiveConfig}).Structured,
	}
}

func (e *pluginExecutor) authPrerequisites(auth registry.AuthSelector, reported cepp.AuthPrerequisites, redactor executor.Redactor) registry.AuthPrerequisites {
	prereq := registry.AuthPrerequisites{
		ResolvedMode: auth.Mode, SupportedModes: slices.Clone(e.record.Manifest.AuthContract.SupportedModes),
		IsolationCompatible: reported.IsolationCompatible && reported.ResolvedMode == auth.Mode && slices.Contains(reported.SupportedModes, auth.Mode),
		EnvVarName:          redactor.String(auth.EnvVar), AuthFilePath: redactor.String(auth.AuthSource), AuthHomePath: redactor.String(auth.AuthHome),
		LoginHint: redactor.String(reported.LoginHint), Note: redactor.String(reported.Note),
	}
	local := true
	switch auth.Mode {
	case registry.AuthEnvVar:
		prereq.EnvAPIKeySet = os.Getenv(auth.EnvVar) != ""
		local = prereq.EnvAPIKeySet
	case registry.AuthFile:
		if file, err := isolation.OpenNoFollowRegular(auth.AuthSource); err == nil {
			prereq.AuthFilePresent = true
			file.Close()
		}
		local = prereq.AuthFilePresent
	case registry.AuthIsolatedLogin:
		info, err := os.Lstat(auth.AuthHome)
		prereq.AuthHomeReady = reported.AuthHomeReady && err == nil && info.IsDir()
		prereq.LoginRequired = reported.LoginRequired || !prereq.AuthHomeReady
		local = prereq.AuthHomeReady && !prereq.LoginRequired
	}
	prereq.LocalPrerequisitesMet = prereq.IsolationCompatible && reported.LocalPrerequisitesMet && local
	return prereq
}

func (e *pluginExecutor) prepareRun(ctx context.Context, run registry.RunConfig) (registry.RunConfig, error) {
	auth, err := e.resolveAuth(run.BuildOptions, "")
	if err != nil {
		return run, err
	}
	redactor, err := optionalAuthRedactor(auth)
	if err != nil {
		return run, executionFailure(executor.FailureEnvError, "cannot safely read the selected authentication file")
	}
	adapter := *e
	adapter.opts = run.BuildOptions
	var result cepp.PrepareRunResult
	params := cepp.PrepareRunParams{Config: run.Config, InstanceName: run.InstanceName, Auth: cepp.AuthSelector(auth)}
	if err := adapter.call(ctx, "", cepp.MethodPrepareRun, params, &result); err != nil {
		return run, err
	}
	if err := configResultError(result.Config, result.Error, redactor); err != nil {
		return run, err
	}
	returned := registry.AuthSelector(result.Auth)
	home, err := os.UserHomeDir()
	if err != nil {
		return run, err
	}
	if adapter.opts.VerificationHome != "" {
		home = adapter.opts.VerificationHome
	}
	if returned != auth || returned.ValidateAgainst(registry.AuthContract(e.record.Manifest.AuthContract), home, registry.EnvironmentContract(e.record.Manifest.EnvironmentContract), e.store.Dir()) != nil ||
		(run.InstanceName != "" && run.InstanceName != result.InstanceName) ||
		(result.InstanceName != "" && !registry.ValidName(result.InstanceName)) ||
		result.DefaultIdleTimeoutMs < 0 || result.DefaultIdleTimeoutMs > math.MaxInt64/int64(time.Millisecond) {
		return run, protocolError("invalid plugin run preparation result")
	}
	run.Config, run.Auth, run.InstanceName = result.Config, auth, result.InstanceName
	run.DefaultIdleTimeout = time.Duration(result.DefaultIdleTimeoutMs) * time.Millisecond
	return run, nil
}

func (e *pluginExecutor) verifyContract(ctx context.Context) error {
	return e.store.start(ctx, e.record, func(string) error { return e.store.handshake(ctx, e.record) })
}

func (e *pluginExecutor) verifyFixtures(ctx context.Context, params cepp.VerifyFixturesParams) (cepp.VerifyFixturesResult, error) {
	var result cepp.VerifyFixturesResult
	if params.CanaryToken == "" || (params.Mode != "offline" && params.Mode != "live") {
		return result, errors.New("invalid verification fixture request")
	}
	adapter := *e
	adapter.opts = registry.BuildOptions{VerificationHome: params.SyntheticHome}
	home, err := os.UserHomeDir()
	if err != nil {
		return result, err
	}
	if !filepath.IsAbs(params.SyntheticHome) {
		return result, errors.New("verification home must be absolute")
	}
	if err := isolation.ValidateIsolatedPath(params.SyntheticHome, home, e.record.Manifest.EnvironmentContract.ProtectedHostPaths, e.store.Dir()); err != nil {
		return result, err
	}
	root, err := openDir(nil, filepath.Clean(params.SyntheticHome), true)
	if err != nil {
		return result, err
	}
	defer root.Close()
	sideEffect, err := fixtureOutputDir(params, home, e.record.Manifest.EnvironmentContract.ProtectedHostPaths, e.store.Dir())
	if err != nil {
		return result, err
	}
	params.SyntheticHome = filepath.Clean(params.SyntheticHome)
	params.SideEffectDir = filepath.Clean(params.SideEffectDir)
	adapter.opts.VerificationHome = params.SyntheticHome
	if err := adapter.call(ctx, "", cepp.MethodVerifyFixtures, params, &result); err != nil {
		return cepp.VerifyFixturesResult{}, err
	}
	paths := make(map[string]bool, len(result.CanaryFiles)+len(result.SideEffectProbes))
	// Windows may address a single entry with several case spellings.
	key := func(path string) string {
		if runtime.GOOS == "windows" {
			return strings.ToUpper(path)
		}
		return path
	}
	sideEffect = key(sideEffect)
	validate := func(path *string) error {
		relative, err := fixturePath(root, *path)
		if err != nil {
			return err
		}
		id := key(relative)
		if paths[id] || (sideEffect != "" && (id == sideEffect ||
			strings.HasPrefix(id, sideEffect+string(filepath.Separator)) ||
			strings.HasPrefix(sideEffect, id+string(filepath.Separator)))) {
			return errors.New("verification fixture collides with another fixture or the side-effect directory")
		}
		paths[id] = true
		*path = filepath.Join(root.Name(), relative)
		return nil
	}
	for i := range result.CanaryFiles {
		if err := validate(&result.CanaryFiles[i].Path); err != nil {
			return cepp.VerifyFixturesResult{}, err
		}
	}
	for i := range result.SideEffectProbes {
		if err := validate(&result.SideEffectProbes[i].Path); err != nil {
			return cepp.VerifyFixturesResult{}, err
		}
	}
	for path := range paths {
		for parent := filepath.Dir(path); parent != "."; parent = filepath.Dir(parent) {
			if paths[parent] {
				return cepp.VerifyFixturesResult{}, errors.New("verification fixture file contains another fixture path")
			}
		}
	}
	return result, nil
}

// fixtureOutputDir returns the sink's relative name when the sink is beneath
// the synthetic home. A sibling private scratch directory is also allowed.
func fixtureOutputDir(params cepp.VerifyFixturesParams, home string, protected []string, storeDir string) (string, error) {
	if !filepath.IsAbs(params.SideEffectDir) {
		return "", errors.New("verification side-effect directory must be absolute")
	}
	if err := isolation.ValidateIsolatedPath(params.SideEffectDir, home, protected, storeDir); err != nil {
		return "", err
	}
	dir, err := openDir(nil, filepath.Clean(params.SideEffectDir), true)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	synthetic, err := filepath.EvalSymlinks(params.SyntheticHome)
	if err != nil {
		return "", err
	}
	sink, err := filepath.EvalSymlinks(dir.Name())
	if err != nil {
		return "", err
	}
	if fromSink, err := filepath.Rel(sink, synthetic); err != nil || fs.ValidPath(filepath.ToSlash(fromSink)) {
		return "", errors.New("verification side-effect directory cannot contain the synthetic home")
	}
	rel, err := filepath.Rel(synthetic, sink)
	if err == nil && fs.ValidPath(filepath.ToSlash(rel)) {
		return rel, nil
	}
	return "", err
}

func fixturePath(root *os.Root, path string) (string, error) {
	const invalid = "verification fixture must use a confined path inside the synthetic home"
	path = filepath.FromSlash(path)
	relative := path
	if filepath.Clean(path) != path || strings.ContainsAny(filepath.ToSlash(path), "\\\x00\r\n") {
		return "", errors.New(invalid)
	}
	if filepath.IsAbs(path) {
		var err error
		relative, err = filepath.Rel(root.Name(), path)
		if err != nil {
			return "", errors.New(invalid)
		}
	}
	if !isolation.ValidRelativePath(filepath.ToSlash(relative)) {
		return "", errors.New(invalid)
	}
	components := strings.Split(relative, string(filepath.Separator))
	for i := range components {
		info, err := root.Lstat(filepath.Join(components[:i+1]...))
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 || (i+1 < len(components) && !info.IsDir()) {
			return "", errors.New(invalid)
		}
	}
	return relative, nil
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
	file, err := hostfs.OpenFile(resolved, os.O_RDONLY, 0)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !hostfs.Executable(info) {
		return "", "", errors.New("expected a regular executable target")
	}
	hash := sha256.New()
	_, err = io.Copy(hash, contextReader{ctx, file})
	return resolved, hex.EncodeToString(hash.Sum(nil)), err
}

func (e *pluginExecutor) check(ctx context.Context, req registry.CheckRequest) (report registry.ReadinessReport) {
	report = registry.ReadinessReport{
		OK: true, Executor: e.Name(),
		AuthVerification: registry.AuthVerification{
			Level: registry.AuthVerifyLocalOnly, EvidenceSource: "host_local_check",
			VerifiedScope: "local prerequisites and target CLI identity",
			Limitations:   []string{"Upstream authentication requires a separate live probe."},
		},
	}
	defer func() { report.VerificationStatus = e.verificationStatus(ctx, req.Config, req.Auth, report.CLIVersion) }()
	err := req.ConfigError
	if err == nil {
		req.Auth, err = e.resolveAuth(registry.BuildOptions{Auth: req.Auth, VerificationHome: req.VerificationHome}, req.Workspace)
	}
	report.AuthMode = req.Auth.Mode
	if e.record.Manifest.Simulated || req.Auth.Mode == registry.AuthNone {
		report.Level = registry.AuthVerifyNotApplicable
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
	redactor, err := optionalAuthRedactor(req.Auth)
	if err != nil {
		report.Validate("auth_prerequisites", errors.New("cannot safely read the selected authentication file"), "", "Check the local auth source.")
		report.AuthPrerequisites = e.authPrerequisites(req.Auth, cepp.AuthPrerequisites{}, executor.Redactor{})
		return report
	}
	params := cepp.CheckReadinessParams{
		Config: req.Config, Auth: cepp.AuthSelector(req.Auth), Workspace: req.Workspace,
		TimeoutMs: millis(req.Timeout), Preflight: new(false), Policy: wirePolicy(req.Policy), Resources: cepp.ManagedResources(req.Resources),
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	var result cepp.CheckReadinessResult
	adapter := *e
	adapter.opts.VerificationHome = req.VerificationHome
	if err := adapter.call(ctx, req.Auth.EnvVar, cepp.MethodCheckReadiness, params, &result); err != nil {
		report.Validate("plugin", errors.New(redactor.String(err.Error())), "", "Check the plugin installation.")
		return report
	}
	report.OK = result.OK
	report.AuthPrerequisites = e.authPrerequisites(req.Auth, result.AuthPrerequisites, redactor)
	if !report.AuthPrerequisites.LocalPrerequisitesMet {
		report.Validate("auth_prerequisites", errors.New("isolated authentication prerequisites were not met"), "", report.AuthPrerequisites.LoginHint)
	}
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
		version.Normalized = redactor.String(version.Normalized)
		if redactor.String(version.BinaryPath) != version.BinaryPath {
			version = e.evaluateVersion(ctx, cepp.ProbeVersionResult{ProbeError: "Plugin CLI path contained a credential."})
		}
		report.AddCLIVersion(version)
		if version.ProbeOK {
			report.TargetBinarySHA256 = version.BinarySHA256
		}
	} else if report.OK || len(report.Checks) == 0 {
		report.AddCLIVersion(e.evaluateVersion(ctx, cepp.ProbeVersionResult{ProbeError: "Plugin readiness omitted target CLI version evidence."}))
	}
	if report.OK {
		if err := e.record.CheckSandboxComposition(); err != nil {
			report.Validate("native_sandbox", err, "", "Choose a compatible sandbox owner and verify a new candidate.")
		} else if e.record.Manifest.EffectiveSandboxOwner() == cepp.SandboxHost {
			report.Validate("host_sandbox", nil, "Host write restrictions apply to execution. Configured loopback proxy ports are shared with tools unless full tool networking is requested.", "")
		}
	}
	return report
}

func authSecrets(auth registry.AuthSelector) ([]string, error) {
	switch auth.Mode {
	case registry.AuthEnvVar:
		return []string{os.Getenv(auth.EnvVar)}, nil
	case registry.AuthFile:
		return isolation.ExtractSecretValues(auth.AuthSource)
	}
	return nil, nil
}

func authRedactor(auth registry.AuthSelector) (executor.Redactor, error) {
	secrets, err := authSecrets(auth)
	return executor.NewRedactorForValues(secrets), err
}

func optionalAuthRedactor(auth registry.AuthSelector) (executor.Redactor, error) {
	redactor, err := authRedactor(auth)
	if auth.Mode == registry.AuthFile && errors.Is(err, fs.ErrNotExist) {
		return executor.Redactor{}, nil
	}
	return redactor, err
}

func millis(d time.Duration) int64 {
	if d > 0 {
		return max(1, d.Milliseconds())
	}
	return d.Milliseconds()
}

func wirePolicy(p executor.Policy) cepp.Policy {
	return cepp.Policy{MaxProviderRequests: p.MaxProviderRequests,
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
	if err := e.record.CheckSandboxComposition(); err != nil {
		return executionFailure(executor.FailurePolicyUnsupported, err.Error())
	}
	if err := e.validatePolicy(req.Policy); err != nil {
		return err
	}
	if err := executor.ValidateWorkspace(req.Workspace); err != nil {
		return err
	}
	if _, err := e.resolveAuth(e.opts, req.Workspace); err != nil {
		return executionFailure(executor.FailureEnvError, "invalid authentication selection for preflight")
	}
	params := cepp.PreflightParams{Config: e.config, InstanceName: e.opts.InstanceName, Auth: cepp.AuthSelector(e.opts.Auth),
		Workspace: req.Workspace, Policy: wirePolicy(req.Policy)}
	if req.Policy.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Policy.Timeout)
		defer cancel()
	}
	redactor, err := authRedactor(e.opts.Auth)
	if err != nil {
		return executionFailure(executor.FailureEnvError, "cannot safely read the selected authentication file")
	}
	check := e.inspectResolved(ctx, e.config, e.opts.Auth, redactor)
	if ctx.Err() != nil {
		return contextFailure(ctx.Err())
	}
	if !check.AuthPrerequisites.LocalPrerequisitesMet {
		return executionFailure(executor.FailureEnvError, "isolated authentication prerequisites were not met")
	}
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
