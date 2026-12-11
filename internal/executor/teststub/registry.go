// Package teststub adapts controlled subprocess fixtures for CSM tests.
// Its security metadata models an external executor's policy for those tests.
package teststub

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const (
	Name                    = "stub"
	Version                 = "1.0.0"
	authEnv                 = "STUB_API_KEY"
	defaultPreflightTimeout = 2 * time.Second
)

type config struct {
	InstanceName       string      `json:"instance_name,omitempty"`
	BinaryPath         *string     `json:"binary_path,omitempty"`
	AuthSource         *string     `json:"auth_source,omitempty"`
	Proxy              proxyConfig `json:"proxy,omitzero"`
	PreflightEnabled   *bool       `json:"preflight_enabled,omitempty"`
	PreflightTimeoutMs *int64      `json:"preflight_timeout_ms,omitempty"`
	AllowProjectDocs   *bool       `json:"allow_project_docs,omitempty"`
}

// An explicit empty proxy clears a value from the global configuration.
type proxyConfig struct {
	HTTP  *string `json:"http_proxy,omitempty"`
	HTTPS *string `json:"https_proxy,omitempty"`
	All   *string `json:"all_proxy,omitempty"`
	No    *string `json:"no_proxy,omitempty"`
}

func (p proxyConfig) effective() executor.ProxyConfig {
	return executor.ProxyConfig{
		HTTPProxy: valueOr(p.HTTP, ""), HTTPSProxy: valueOr(p.HTTPS, ""),
		ALLProxy: valueOr(p.All, ""), NOProxy: valueOr(p.No, ""),
	}
}

func valueOr[T any](value *T, fallback T) T {
	if value == nil {
		return fallback
	}
	return *value
}

func Registration() registry.Registration {
	return registry.Registration{
		Name: Name, Simulated: false, Summary: "Run a controlled external agent fixture.",
		Capabilities: capabilities(), SecurityDefaults: securityDefaults(),
		ConfigSchema: map[string]string{
			"instance_name": "string", "binary_path": "string", "auth_source": "string", "proxy": "object",
			"proxy.http_proxy": "string", "proxy.https_proxy": "string", "proxy.all_proxy": "string", "proxy.no_proxy": "string",
			"preflight_enabled": "bool", "preflight_timeout_ms": "int64", "allow_project_docs": "bool",
		},
		UnsupportedPolicies: []string{"managed MCP runtime execution", "interrupted-turn recovery", "tool network access"},
		VersionSupport:      versionSupport(),
		DefaultConfig: func() json.RawMessage {
			raw, _ := json.Marshal(config{}.withDefaults())
			return raw
		},
		ValidateConfig: validateConfig,
		InspectLocal:   inspectLocal,
		Check:          checkReadiness,
		ProbeVersion:   probeVersion,
		PrepareRun:     prepareRun,
		Build: func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
			return build(raw, opts.Auth)
		},
	}
}

func (cfg config) withDefaults() config {
	cfg.PreflightEnabled = new(valueOr(cfg.PreflightEnabled, true))
	cfg.PreflightTimeoutMs = new(valueOr(cfg.PreflightTimeoutMs, defaultPreflightTimeout.Milliseconds()))
	cfg.AllowProjectDocs = new(valueOr(cfg.AllowProjectDocs, true))
	return cfg
}

func decodeConfig(raw json.RawMessage) (config, error) {
	var cfg config
	if err := registry.DecodeConfig(raw, &cfg); err != nil {
		return cfg, errors.New("invalid stub executor configuration")
	}
	return cfg, cfg.validate()
}

type proxyConfigError struct{ error }

func (cfg config) validate() error {
	if cfg.InstanceName != "" && !registry.ValidName(cfg.InstanceName) {
		return errors.New("invalid stub executor instance name")
	}
	ms := valueOr(cfg.PreflightTimeoutMs, defaultPreflightTimeout.Milliseconds())
	if ms <= 0 || ms > math.MaxInt64/int64(time.Millisecond) {
		return errors.New("stub preflight timeout must be positive and representable as a duration")
	}
	if err := (registry.AuthSelector{AuthSource: valueOr(cfg.AuthSource, "")}).Validate(); err != nil {
		return err
	}
	path := valueOr(cfg.BinaryPath, "")
	if strings.ContainsAny(path, "\x00\r\n") || strings.Contains(path, "://") {
		return errors.New("stub binary must be a local file path")
	}
	if err := cfg.Proxy.effective().Validate(); err != nil {
		return proxyConfigError{err}
	}
	return nil
}

func encodeConfig(cfg config) (json.RawMessage, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	for _, path := range []**string{&cfg.BinaryPath, &cfg.AuthSource} {
		if value := valueOr(*path, ""); value != "" {
			absolute, err := filepath.Abs(value)
			if err != nil {
				return nil, errors.New("cannot resolve stub configuration file path")
			}
			*path = &absolute
		}
	}
	return json.Marshal(cfg)
}

func validateConfig(raw json.RawMessage) (json.RawMessage, error) {
	cfg, err := decodeConfig(raw)
	if err != nil {
		return nil, err
	}
	return encodeConfig(cfg)
}

func prepareRun(_ context.Context, run registry.RunConfig) (registry.RunConfig, error) {
	cfg, err := decodeConfig(run.Config)
	if err != nil {
		return run, err
	}
	cfg = cfg.withDefaults()
	binary, err := resolveBinary(valueOr(cfg.BinaryPath, ""))
	if err != nil {
		return run, err
	}
	cfg.BinaryPath = &binary
	if run.InstanceName == "" {
		run.InstanceName = cfg.InstanceName
	}
	cfg.InstanceName = run.InstanceName
	if run.Auth.AuthSource == "" {
		run.Auth.AuthSource = valueOr(cfg.AuthSource, "")
	}
	cfg.AuthSource = nil
	run.Config, err = encodeConfig(cfg)
	return run, err
}

func build(raw json.RawMessage, auth registry.AuthSelector) (*stub, error) {
	cfg, err := decodeConfig(raw)
	if err != nil {
		return nil, err
	}
	if auth.AuthSource == "" {
		auth.AuthSource = valueOr(cfg.AuthSource, "")
	}
	if err := auth.Validate(); err != nil {
		return nil, err
	}
	if auth.EnvVar == "" {
		auth.EnvVar = authEnv
	}
	return &stub{config: cfg.withDefaults(), auth: auth}, nil
}

func resolveBinary(path string) (string, error) {
	if path == "" {
		path, _ = exec.LookPath(Name)
	}
	if path != "" {
		if abs, err := filepath.Abs(path); err == nil {
			if info, err := os.Stat(abs); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
				return abs, nil
			}
		}
	}
	return "", &executor.ExecutionError{
		Outcome: executor.OutcomeFailed, Kind: executor.FailureBinaryNotFound,
		Message: "stub fixture executable is unavailable. Set binary_path in the executor configuration.",
	}
}

func versionSupport() registry.VersionSupport {
	return registry.VersionSupport{VerifiedVersions: []string{Version}}
}

func probeVersion(ctx context.Context, raw json.RawMessage) registry.CLIVersionReport {
	cfg, err := decodeConfig(raw)
	if err != nil {
		return registry.EvaluateCompatibility(versionSupport(), registry.CLIVersionReport{ProbeError: err.Error()})
	}
	path, err := resolveBinary(valueOr(cfg.BinaryPath, ""))
	if err != nil {
		return registry.EvaluateCompatibility(versionSupport(), registry.CLIVersionReport{ProbeError: err.Error()})
	}
	return probeResolved(ctx, path)
}

func probeResolved(ctx context.Context, binary string) registry.CLIVersionReport {
	probe := registry.ProbeBinaryVersion(ctx, binary, []string{"--version"}, func(output string) string {
		fields := strings.Fields(output)
		if len(fields) == 2 && fields[0] == Name {
			return fields[1]
		}
		return ""
	})
	return registry.EvaluateCompatibility(versionSupport(), probe)
}

func inspectLocal(raw json.RawMessage, auth registry.AuthSelector) registry.LocalInspection {
	ex, err := build(raw, auth)
	if err != nil {
		return registry.LocalInspection{}
	}
	return ex.inspect()
}

func (s *stub) inspect() registry.LocalInspection {
	configured := valueOr(s.config.BinaryPath, "")
	path, err := resolveBinary(configured)
	binary := registry.BinaryInfo{Available: err == nil, ResolvedPath: path, Source: "unresolved"}
	if configured != "" {
		binary.Source = "config"
	} else if binary.Available {
		binary.Source = "path"
	}
	auth := registry.AuthPrerequisites{
		AuthFilePath: s.auth.AuthSource, EnvAPIKeySet: os.Getenv(s.auth.EnvVar) != "",
		Note: "Local fixture credentials do not prove live authentication or token validity.",
	}
	if info, err := os.Lstat(auth.AuthFilePath); err == nil {
		auth.AuthFilePresent = info.Mode().IsRegular()
	}
	auth.LocalPrerequisitesMet = auth.EnvAPIKeySet || auth.AuthFilePresent
	cfg := s.config
	if auth.AuthFilePath != "" {
		cfg.AuthSource = &auth.AuthFilePath
	}
	effective, _ := encodeConfig(cfg)
	return registry.LocalInspection{Binary: binary, AuthPrerequisites: auth, EffectiveConfig: effective}
}

func checkReadiness(ctx context.Context, req registry.CheckRequest) registry.ReadinessReport {
	report := registry.ReadinessReport{OK: true, Executor: Name}
	s, err := build(req.Config, req.Auth)
	if req.ConfigError != nil {
		err = req.ConfigError
	}
	if err == nil {
		err = validatePolicy(req.Policy, req.Resources)
	}
	if err == nil && req.Timeout < 0 {
		err = errors.New("timeout must be non-negative")
	}
	report.Validate("config", err, "Fixture configuration is valid.", "Check the stub executor configuration.")
	if err != nil {
		for _, name := range []string{"binary", "cli_version", "auth_prerequisites"} {
			report.AddSkipped(name, "Resolve the configuration error first.")
		}
		var proxyErr proxyConfigError
		if errors.As(err, &proxyErr) {
			report.Validate("proxy", proxyErr, "", "Check the fixture proxy URL.")
		} else {
			report.AddSkipped("proxy", "Resolve the configuration error first.")
		}
	} else {
		local := s.inspect()
		var binaryErr error
		if !local.Binary.Available {
			binaryErr = errors.New("fixture executable is unavailable")
		}
		report.Validate("binary", binaryErr, "Fixture executable is available.", "Set binary_path to a controlled executable.")
		if binaryErr == nil {
			report.AddCLIVersion(probeResolved(ctx, local.Binary.ResolvedPath))
		} else {
			report.AddSkipped("cli_version", "Resolve the binary availability check first.")
		}
		var authErr error
		if !local.AuthPrerequisites.LocalPrerequisitesMet {
			authErr = errors.New("no local fixture credentials")
		}
		report.Validate("auth_prerequisites", authErr, local.AuthPrerequisites.Note, "Set the selected auth variable or provide an auth source.")
		report.Validate("proxy", nil, "Fixture proxy configuration is valid.", "")
	}
	workspace := req.Workspace
	if workspace != "" {
		report.Validate("workspace", validateWorkspace(workspace), "Workspace is available.", "Choose an existing project directory.")
	} else {
		workspace = os.TempDir()
	}
	preflight := req.Preflight
	if preflight == nil && s != nil {
		preflight = s.config.PreflightEnabled
	}
	switch {
	case !report.OK:
		report.AddSkipped("preflight", "Resolve the failed readiness checks first.")
	case !valueOr(preflight, true):
		report.AddSkipped("preflight", "Fixture preflight is disabled.")
	default:
		if req.Timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, req.Timeout)
			defer cancel()
		}
		s.config.PreflightEnabled = new(true)
		err := s.Preflight(ctx, executor.PreflightRequest{Workspace: workspace, Policy: req.Policy})
		report.Validate("preflight", err, "Offline fixture preflight passed.", "Check the fixture's --preflight command.")
	}
	return report
}
