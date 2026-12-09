package daphnis

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

type configFlag struct {
	registry.FlagOption
	apply func(*configDocument, any) bool
}

func bindConfigFlag[T string | bool | time.Duration](name string, value T, description string, apply func(*configDocument, T)) configFlag {
	return configFlag{
		FlagOption: registry.FlagOption{Name: name, Default: value, Description: description},
		apply: func(doc *configDocument, value any) bool {
			typed, ok := value.(T)
			if ok {
				apply(doc, typed)
			}
			return ok
		},
	}
}

func stringConfigFlag(name, description string, field func(*configDocument) **string) configFlag {
	return bindConfigFlag(name, "", description, func(doc *configDocument, value string) {
		*field(doc) = &value
	})
}

var configFlags = []configFlag{
	stringConfigFlag("daphnis-bin", "Daphnis CLI executable", func(doc *configDocument) **string { return &doc.BinaryPath }),
	stringConfigFlag("daphnis-auth-source", "source path for the private .env copy", func(doc *configDocument) **string { return &doc.AuthSource }),
	stringConfigFlag("daphnis-provider", "Daphnis model provider (deepseek or mimo)", func(doc *configDocument) **string { return &doc.Provider }),
	stringConfigFlag("daphnis-model", "Daphnis model ID", func(doc *configDocument) **string { return &doc.Model }),
	stringConfigFlag("daphnis-thinking", "Daphnis thinking mode (off, on, low, high, max)", func(doc *configDocument) **string { return &doc.Thinking }),
	stringConfigFlag("daphnis-base-url", "Daphnis provider base URL override", func(doc *configDocument) **string { return &doc.BaseURL }),
	stringConfigFlag("daphnis-http-proxy", "Daphnis HTTP proxy URL", func(doc *configDocument) **string { return &doc.Proxy.HTTPProxy }),
	stringConfigFlag("daphnis-https-proxy", "Daphnis HTTPS proxy URL", func(doc *configDocument) **string { return &doc.Proxy.HTTPSProxy }),
	stringConfigFlag("daphnis-all-proxy", "Daphnis fallback proxy URL", func(doc *configDocument) **string { return &doc.Proxy.ALLProxy }),
	stringConfigFlag("daphnis-no-proxy", "Daphnis proxy bypass list", func(doc *configDocument) **string { return &doc.Proxy.NOProxy }),
	bindConfigFlag("daphnis-allow-managed-mcp", false, "explicitly opt in to unsandboxed Daphnis managed MCP servers", func(doc *configDocument, allow bool) {
		doc.AllowManagedMCP = &allow
	}),
	bindConfigFlag("daphnis-preflight", true, "enable Daphnis upstream connectivity preflight", func(doc *configDocument, enabled bool) {
		doc.PreflightEnabled = &enabled
	}),
	bindConfigFlag("daphnis-preflight-timeout", defaultPreflightTimeout, "Daphnis preflight timeout", func(doc *configDocument, timeout time.Duration) {
		ms := timeout.Milliseconds()
		if timeout > 0 {
			ms = max(1, ms)
		}
		doc.PreflightTimeoutMs = &ms
	}),
}

func Registration() registry.Registration {
	flags := make([]registry.FlagOption, 0, len(configFlags))
	for _, flag := range configFlags {
		flags = append(flags, flag.FlagOption)
	}
	return registry.Registration{
		Name:             Name,
		Summary:          "Run Daphnis CLI as a Builder with streaming JSONL events, session continuation, turn recovery, managed skills, and opt-in unsandboxed managed MCP.",
		Roles:            []string{"builder"},
		Capabilities:     New(Config{}).Capabilities(),
		SecurityDefaults: securityDefaults(),
		ConfigSchema: map[string]string{
			"instance_name":        "string",
			"binary_path":          "string",
			"auth_source":          "string",
			"provider":             "string",
			"model":                "string",
			"thinking":             "string",
			"base_url":             "string",
			"proxy":                "object",
			"proxy.http_proxy":     "string",
			"proxy.https_proxy":    "string",
			"proxy.all_proxy":      "string",
			"proxy.no_proxy":       "string",
			"allow_managed_mcp":    "bool",
			"preflight_enabled":    "bool",
			"preflight_timeout_ms": "int64",
		},
		UnsupportedPolicies: []string{
			"native OS filesystem sandbox",
			"tool network isolation",
			"sandbox modes other than none",
			"approval modes other than full",
			"structured output schema",
			"sandboxed or network-isolated MCP execution",
		},
		Flags:          flags,
		VersionSupport: versionSupport(),
		DefaultConfig: func() json.RawMessage {
			raw, _ := json.Marshal(configDocument{}.withDefaults())
			return raw
		},
		ValidateConfig:     validateConfigDocument,
		ApplyFlagOverrides: applyConfigFlags,
		InspectLocal:       inspectLocal,
		Check:              checkReadiness,
		ProbeVersion:       probeVersion,
		PrepareRun:         prepareRun,
		Build: func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
			doc, err := decodeConfig(raw)
			if err != nil {
				return nil, err
			}
			cfg, err := doc.runtime(opts)
			if err != nil {
				return nil, err
			}
			return New(cfg), nil
		},
	}
}

func versionSupport() registry.VersionSupport {
	return registry.VersionSupport{VerifiedVersions: []string{"0.2.0"}}
}

func probeVersion(ctx context.Context, raw json.RawMessage) registry.CLIVersionReport {
	doc, err := decodeConfig(raw)
	if err != nil {
		return registry.EvaluateCompatibility(versionSupport(), registry.CLIVersionReport{
			ProbeError: "Invalid Daphnis configuration for the CLI version probe.",
		})
	}
	binary, err := ResolveBinary(configString(doc.BinaryPath))
	if err != nil {
		return registry.EvaluateCompatibility(versionSupport(), registry.CLIVersionReport{ProbeError: err.Error()})
	}
	return probeResolvedVersion(ctx, binary)
}

func probeResolvedVersion(ctx context.Context, binary string) registry.CLIVersionReport {
	report := registry.ProbeBinaryVersion(ctx, binary, []string{"--version"}, extractDaphnisVersion)
	return registry.EvaluateCompatibility(versionSupport(), report)
}

func extractDaphnisVersion(output string) string {
	fields := strings.Fields(output)
	if len(fields) != 2 || fields[0] != Name {
		return ""
	}
	return fields[1]
}

func prepareRun(config registry.RunConfig, flags map[string]any) (registry.RunConfig, error) {
	doc, err := decodeConfig(config.Config)
	if err != nil {
		return config, err
	}
	doc = doc.withDefaults()
	binary, err := ResolveBinary(configString(doc.BinaryPath))
	if err != nil {
		return config, err
	}
	doc.BinaryPath = &binary
	if config.InstanceName == "" && doc.InstanceName != Name {
		config.InstanceName = doc.InstanceName
	}
	if config.InstanceName != "" {
		doc.InstanceName = config.InstanceName
	}
	if _, explicit := flags["daphnis-auth-source"]; explicit || config.Auth.AuthSource == "" {
		config.Auth.AuthSource = configString(doc.AuthSource)
	}
	doc.AuthSource = nil
	config.Config, err = encodeConfig(doc)
	return config, err
}

func decodeConfig(raw json.RawMessage) (configDocument, error) {
	var doc configDocument
	if err := registry.DecodeConfig(raw, &doc); err != nil {
		return doc, err
	}
	return doc, doc.validate()
}

func encodeConfig(doc configDocument) (json.RawMessage, error) {
	if err := doc.validate(); err != nil {
		return nil, err
	}
	for _, target := range []**string{&doc.AuthSource, &doc.BinaryPath} {
		if value := configString(*target); value != "" {
			absolute, err := filepath.Abs(value)
			if err != nil {
				return nil, errors.New("cannot resolve Daphnis configuration file reference")
			}
			*target = &absolute
		}
	}
	return json.Marshal(doc)
}

func validateConfigDocument(raw json.RawMessage) (json.RawMessage, error) {
	doc, err := decodeConfig(raw)
	if err != nil {
		return nil, err
	}
	return encodeConfig(doc)
}

func applyConfigFlags(raw json.RawMessage, values map[string]any) (json.RawMessage, error) {
	doc, err := decodeConfig(raw)
	if err != nil {
		return nil, err
	}
	for _, option := range configFlags {
		if value, ok := values[option.Name]; ok && !option.apply(&doc, value) {
			return nil, errors.New("invalid value for --" + option.Name)
		}
	}
	return encodeConfig(doc)
}

func inspectLocal(raw json.RawMessage, auth registry.AuthSelector) registry.LocalInspection {
	doc, err := decodeConfig(raw)
	if err != nil {
		return registry.LocalInspection{}
	}
	cfg, err := doc.runtime(registry.BuildOptions{Auth: auth})
	if err != nil {
		return registry.LocalInspection{}
	}
	return inspectConfig(doc, cfg)
}

func inspectConfig(doc configDocument, cfg Config) registry.LocalInspection {
	path, err := ResolveBinary(cfg.BinaryPath)
	binary := registry.BinaryInfo{Available: err == nil, ResolvedPath: path, Source: "unresolved"}
	switch {
	case cfg.BinaryPath != "":
		binary.Source = "config"
	case binary.Available:
		binary.Source = "uv_local_bin"
		if found, err := exec.LookPath(Name); err == nil {
			if absolute, err := filepath.Abs(found); err == nil && absolute == path {
				binary.Source = "path"
			}
		}
	}

	envKeySet := os.Getenv(cfg.authEnvVar()) != ""
	if !envKeySet && cfg.AuthEnvVar == "" && cfg.Provider == "" {
		envKeySet = os.Getenv("DEEPSEEK_API_KEY") != "" || os.Getenv("MIMO_API_KEY") != ""
	}
	auth := registry.AuthPrerequisites{
		EnvAPIKeySet: envKeySet,
		AuthFilePath: cfg.authSource(),
		Note:         "Local credential presence does not prove live authentication, token validity, or available quota.",
	}
	if auth.AuthFilePath != "" {
		info, err := os.Stat(auth.AuthFilePath)
		auth.AuthFilePresent = err == nil && info.Mode().IsRegular()
	}
	auth.LocalPrerequisitesMet = auth.EnvAPIKeySet || auth.AuthFilePresent

	doc = doc.withDefaults()
	if cfg.AuthSource != "" {
		doc.AuthSource = &cfg.AuthSource
	}
	effective, _ := json.Marshal(doc)
	return registry.LocalInspection{Binary: binary, AuthPrerequisites: auth, EffectiveConfig: effective}
}

func checkReadiness(ctx context.Context, req registry.CheckRequest) registry.ReadinessReport {
	report := registry.ReadinessReport{OK: true, Executor: Name}
	doc, err := decodeConfig(req.Config)
	if req.ConfigError != nil {
		err = req.ConfigError
	}
	var cfg Config
	if err == nil {
		cfg, err = doc.runtime(registry.BuildOptions{Auth: req.Auth})
	}
	if err == nil {
		err = cfg.validatePolicy(req.Policy, New(cfg).Capabilities(), req.Resources)
	}
	if err == nil && req.Timeout < 0 {
		err = errors.New("--timeout must be non-negative")
	}
	report.Validate("config", err, "CSM configuration is valid.", "Run csm config validate and check executor flag values.")
	if err != nil {
		report.AddSkipped("binary", "Resolve the configuration error first.")
		report.AddSkipped("cli_version", "Resolve the configuration error first.")
		report.AddSkipped("auth_prerequisites", "Resolve the configuration error first.")
		var proxyErr proxyConfigError
		if errors.As(err, &proxyErr) {
			report.Validate("proxy", proxyErr, "", "Check Daphnis proxy URLs and remove embedded credentials.")
		} else {
			report.AddSkipped("proxy", "Resolve the configuration error first.")
		}
	} else {
		local := inspectConfig(doc, cfg)
		var binaryErr, authErr error
		if !local.Binary.Available {
			binaryErr = errors.New("Executor binary is unavailable.")
		}
		if !local.AuthPrerequisites.LocalPrerequisitesMet {
			authErr = errors.New("No local Daphnis credentials found. " + local.AuthPrerequisites.Note)
		}
		report.Validate("binary", binaryErr, "Executor binary is available.", "Install daphnis on PATH or set --daphnis-bin to an executable file.")
		if binaryErr == nil {
			report.AddCLIVersion(probeResolvedVersion(ctx, local.Binary.ResolvedPath))
		} else {
			report.AddSkipped("cli_version", "Resolve the binary availability check first.")
		}
		report.Validate("auth_prerequisites", authErr, local.AuthPrerequisites.Note, "Set the authentication environment variable or provide a .env source file.")
		report.Validate("proxy", nil, "Daphnis proxy configuration is valid.", "")
		cfg.BinaryPath = local.Binary.ResolvedPath
	}

	workspace := req.Workspace
	if workspace != "" {
		workspaceErr := executor.ValidateWorkspace(workspace)
		report.Validate("workspace", workspaceErr, "Workspace is available.", "Choose an existing directory.")
	} else {
		workspace = os.TempDir()
	}
	if req.Preflight != nil {
		cfg.PreflightEnabled = req.Preflight
	}
	switch {
	case !enabled(cfg.PreflightEnabled):
		report.AddSkipped("preflight", "Daphnis upstream preflight is disabled.")
	case !report.OK:
		report.AddSkipped("preflight", "Resolve the failed readiness checks before checking upstream connectivity.")
	default:
		if req.Timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, req.Timeout)
			defer cancel()
		}
		err := New(cfg).Preflight(ctx, executor.PreflightRequest{Workspace: workspace, Policy: req.Policy})
		report.Validate("preflight", err, "Upstream connectivity preflight passed.", "Check upstream connectivity, proxy settings, and TLS trust.")
	}
	return report
}
