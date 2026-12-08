package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/codex"
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// ExecutorDescriptor describes a built-in executor and how CLI commands use it.
type ExecutorDescriptor struct {
	Name                string
	Simulated           bool
	Summary             string
	Roles               []string
	Capabilities        executor.Capabilities
	SecurityDefaults    executor.SecurityBoundary
	ConfigKeys          []string
	Flags               []FlagSpec
	UnsupportedPolicies []string

	newBuilder       func(workflow.ExecutorRuntimeConfig, string) executor.Executor
	binary           func(runtimeConfig) binaryInfo
	auth             func(runtimeConfig) authPrerequisites
	effectiveConfig  func(runtimeConfig) any
	preflightEnabled func(runtimeConfig) bool
}

var executorDescriptors = []ExecutorDescriptor{
	{
		Name: codex.Name, Summary: "Run Codex CLI as a sandboxed Builder with streaming events and session continuation.",
		Roles: []string{"builder"}, Capabilities: codex.New(codex.Config{}).Capabilities(),
		SecurityDefaults: executor.SecurityBoundary{
			NativeSandboxEnforced: true, SandboxMode: "workspace-write", NetworkIsolated: true, ApprovalMode: "never",
			Notes: []string{"Tool calls have network isolation. Codex CLI needs upstream model connectivity and may need OAuth refresh connectivity."},
		},
		ConfigKeys:          codexConfigKeys(),
		Flags:               slices.Concat(builderFlags, runtimeFlags, []FlagSpec{timeoutFlag, builderSessionActionFlag}),
		UnsupportedPolicies: []string{"sandbox modes other than workspace-write", "tool network access", "approval modes other than never", "interrupted-turn recovery"},
		newBuilder:          newCodexBuilder,
		binary:              inspectCodexBinary,
		auth:                inspectCodexAuth,
		effectiveConfig:     func(cfg runtimeConfig) any { return cfg },
		preflightEnabled:    func(cfg runtimeConfig) bool { return cfg.Codex.PreflightEnabled },
	},
	{
		Name: fake.Name, Simulated: true, Summary: "Run a built-in scripted Builder to simulate executor behavior.",
		Roles: []string{"builder"}, Capabilities: fake.New(fake.Config{}).Capabilities(),
		SecurityDefaults:    executor.SecurityBoundary{SandboxMode: "none", Notes: []string{"The simulated worker does not enforce a native sandbox or network isolation."}},
		ConfigKeys:          []string{},
		Flags:               slices.Concat(builderFlags, []FlagSpec{configFlag, fakeScenarioFlag, timeoutFlag, builderSessionActionFlag}),
		UnsupportedPolicies: []string{"native sandbox enforcement", "network isolation enforcement", "approval enforcement"},
		newBuilder: func(_ workflow.ExecutorRuntimeConfig, scenario string) executor.Executor {
			return fake.New(fake.Config{Scenario: scenario})
		},
		binary: func(runtimeConfig) binaryInfo {
			path, _ := os.Executable()
			return binaryInfo{Available: true, ResolvedPath: path, Source: "built_in"}
		},
		auth: func(runtimeConfig) authPrerequisites {
			return authPrerequisites{LocalPrerequisitesMet: true, Note: "The built-in fake executor requires no credentials. No live authentication was verified."}
		},
		effectiveConfig: func(runtimeConfig) any { return struct{}{} },
	},
}

func codexConfigKeys() []string {
	var keys []string
	for key := range configSchema() {
		if key == "builder_model" || key == "builder_effort" || key == "codex" || strings.HasPrefix(key, "codex.") {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

func lookupExecutor(name string) *ExecutorDescriptor {
	for i := range executorDescriptors {
		if executorDescriptors[i].Name == name {
			return &executorDescriptors[i]
		}
	}
	return nil
}

func registeredExecutorNames() []string {
	names := make([]string, 0, len(executorDescriptors))
	for i := range executorDescriptors {
		names = append(names, executorDescriptors[i].Name)
	}
	return names
}

func selectedBuilder(req workflow.RunRequest, scenario string) (executor.Executor, error) {
	if req.RoleModes.Builder != workflow.RoleModeExecutor {
		return nil, nil
	}
	desc := lookupExecutor(req.ExecutorSelection.Builder)
	if desc == nil {
		return nil, fmt.Errorf("unsupported builder executor %q", req.ExecutorSelection.Builder)
	}
	return desc.newBuilder(req.BuilderExecutorConfig, scenario), nil
}

func newCodexBuilder(cfg workflow.ExecutorRuntimeConfig, _ string) executor.Executor {
	return codex.New(codex.Config{
		BinaryPath: cfg.BinaryPath, InstanceName: cfg.InstanceName, AuthSource: cfg.AuthSource, Proxy: cfg.Proxy,
		PreflightEnabled: &cfg.PreflightEnabled, PreflightTimeout: time.Duration(cfg.PreflightTimeoutMs) * time.Millisecond,
		AllowProjectDocs: &cfg.AllowProjectDocs,
	})
}

type binaryInfo struct {
	Available    bool   `json:"available"`
	ResolvedPath string `json:"resolved_path"`
	Source       string `json:"source"`
}

func inspectCodexBinary(cfg runtimeConfig) binaryInfo {
	path, err := codex.ResolveBinary(cfg.Codex.BinaryPath)
	info := binaryInfo{Available: err == nil, ResolvedPath: path, Source: "unresolved"}
	switch {
	case cfg.Codex.BinaryPath != "":
		info.Source = "config"
	case info.Available:
		// ResolveBinary prefers PATH and falls back to the desktop application.
		info.Source = "desktop_app"
		if found, err := exec.LookPath(codex.Name); err == nil {
			if absolute, err := filepath.Abs(found); err == nil && absolute == path {
				info.Source = "path"
			}
		}
	}
	return info
}

type authPrerequisites struct {
	EnvAPIKeySet          bool   `json:"env_api_key_set"`
	AuthFilePath          string `json:"auth_file_path"`
	AuthFilePresent       bool   `json:"auth_file_present"`
	LocalPrerequisitesMet bool   `json:"local_prerequisites_met"`
	LiveAuthVerified      bool   `json:"live_auth_verified"`
	Note                  string `json:"note"`
}

func inspectCodexAuth(cfg runtimeConfig) authPrerequisites {
	path := cfg.Codex.AuthSource
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, ".codex", "auth.json")
		}
	}
	report := authPrerequisites{
		EnvAPIKeySet: os.Getenv("OPENAI_API_KEY") != "", AuthFilePath: path,
		Note: "Local credential presence does not prove live authentication, token validity, or available quota.",
	}
	if path != "" {
		info, err := os.Stat(path)
		report.AuthFilePresent = err == nil && info.Mode().IsRegular()
	}
	report.LocalPrerequisitesMet = report.EnvAPIKeySet || report.AuthFilePresent
	return report
}

// Keep public capability names stable and require an explicit description when
// a capability is added to the executor interface.
type capabilityInfo struct {
	NativeSandbox           bool `json:"native_sandbox"`
	NetworkIsolation        bool `json:"network_isolation"`
	OutputSchema            bool `json:"output_schema"`
	SessionResume           bool `json:"session_resume"`
	InterruptedTurnRecovery bool `json:"interrupted_turn_recovery"`
	StreamingEvents         bool `json:"streaming_events"`
	PausedLimit             bool `json:"paused_limit"`
}

type executorListItem struct {
	Name                   string         `json:"name"`
	Simulated              bool           `json:"simulated"`
	Summary                string         `json:"summary"`
	Roles                  []string       `json:"roles"`
	Capabilities           capabilityInfo `json:"capabilities"`
	DefaultSandboxMode     string         `json:"default_sandbox_mode"`
	DefaultNetworkIsolated bool           `json:"default_network_isolated"`
	BinaryAvailable        bool           `json:"binary_available"`
	BinaryPath             string         `json:"binary_path,omitempty"`
}

func listExecutors(cfg runtimeConfig) []executorListItem {
	items := make([]executorListItem, 0, len(executorDescriptors))
	for i := range executorDescriptors {
		desc := &executorDescriptors[i]
		binary := desc.binary(cfg)
		items = append(items, executorListItem{
			Name: desc.Name, Simulated: desc.Simulated, Summary: desc.Summary, Roles: desc.Roles,
			Capabilities: capabilityInfo(desc.Capabilities), DefaultSandboxMode: desc.SecurityDefaults.SandboxMode,
			DefaultNetworkIsolated: desc.SecurityDefaults.NetworkIsolated, BinaryAvailable: binary.Available,
			BinaryPath: binary.ResolvedPath,
		})
	}
	return items
}

type executorInspection struct {
	Name                     string                    `json:"name"`
	Simulated                bool                      `json:"simulated"`
	Summary                  string                    `json:"summary"`
	Roles                    []string                  `json:"roles"`
	Capabilities             capabilityInfo            `json:"capabilities"`
	SecurityBoundaryDefaults executor.SecurityBoundary `json:"security_boundary_defaults"`
	Binary                   binaryInfo                `json:"binary"`
	AuthPrerequisites        authPrerequisites         `json:"auth_prerequisites"`
	EffectiveConfig          any                       `json:"effective_config"`
	SupportedConfigKeys      []string                  `json:"supported_config_keys"`
	SupportedFlags           []FlagSpec                `json:"supported_flags"`
	UnsupportedPolicies      []string                  `json:"unsupported_policies"`
}

func (desc *ExecutorDescriptor) inspect(cfg runtimeConfig) executorInspection {
	return executorInspection{
		Name: desc.Name, Simulated: desc.Simulated, Summary: desc.Summary, Roles: desc.Roles,
		Capabilities: capabilityInfo(desc.Capabilities), SecurityBoundaryDefaults: desc.SecurityDefaults,
		Binary: desc.binary(cfg), AuthPrerequisites: desc.auth(cfg), EffectiveConfig: desc.effectiveConfig(cfg),
		SupportedConfigKeys: desc.ConfigKeys, SupportedFlags: describeFlags(&CommandSpec{Name: desc.Name, Flags: desc.Flags}),
		UnsupportedPolicies: desc.UnsupportedPolicies,
	}
}

type readinessCheck struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Skipped bool   `json:"skipped"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

type executorReadiness struct {
	OK               bool             `json:"ok"`
	Executor         string           `json:"executor"`
	LiveAuthVerified bool             `json:"live_auth_verified"`
	Checks           []readinessCheck `json:"checks"`
}

func (r *executorReadiness) add(check readinessCheck) {
	r.Checks = append(r.Checks, check)
	r.OK = r.OK && (check.OK || check.Skipped)
}

func (r *executorReadiness) skip(name, reason string) {
	r.add(readinessCheck{Name: name, OK: true, Skipped: true, Message: reason})
}

func (r *executorReadiness) validate(name string, err error, message, hint string) {
	if err != nil {
		r.add(readinessCheck{Name: name, Message: err.Error(), Hint: hint})
		return
	}
	r.add(readinessCheck{Name: name, OK: true, Message: message})
}

func (desc *ExecutorDescriptor) check(ctx context.Context, flags *flag.FlagSet, cfg runtimeConfig, configErr error) executorReadiness {
	report := executorReadiness{OK: true, Executor: desc.Name}
	timeout := flagValue[time.Duration](flags, "timeout")
	if timeout < 0 && configErr == nil {
		configErr = errors.New("--timeout must be non-negative")
	}
	report.validate("config", configErr, "CSM configuration is valid.", "Run csm config validate and check executor flag values.")
	var binary binaryInfo
	if configErr != nil {
		report.skip("binary", "Resolve the configuration error first.")
		report.skip("auth_prerequisites", "Resolve the configuration error first.")
	} else {
		binary = desc.binary(cfg)
		binaryCheck := readinessCheck{Name: "binary", OK: binary.Available, Message: "Executor binary is available."}
		if !binary.Available {
			binaryCheck.Message = "Executor binary is unavailable."
			binaryCheck.Hint = "Install Codex CLI on PATH or set --codex-bin to an executable file."
		}
		report.add(binaryCheck)

		auth := desc.auth(cfg)
		authCheck := readinessCheck{Name: "auth_prerequisites", OK: auth.LocalPrerequisitesMet, Message: auth.Note}
		if !auth.LocalPrerequisitesMet {
			authCheck.Message = "No local Codex credentials found. " + auth.Note
			authCheck.Hint = "Set OPENAI_API_KEY or provide an auth.json file via --codex-auth-source."
		}
		report.add(authCheck)
	}

	if desc.preflightEnabled == nil {
		report.skip("proxy", "This executor does not use an upstream proxy.")
	} else if proxyErr := cfg.Codex.Proxy.Validate(); proxyErr != nil || configErr == nil {
		report.validate("proxy", proxyErr, "Codex proxy configuration is valid.", "Check Codex proxy URLs and remove embedded credentials.")
	} else {
		report.skip("proxy", "Resolve the configuration error first.")
	}

	ctx, cancel := executionContext(ctx, timeout)
	defer cancel()
	workspace := flagValue[string](flags, "workspace")
	if flagWasSet(flags, "workspace") {
		var workspaceErr error
		switch {
		case executor.ValidateWorkspace(workspace) != nil:
			workspaceErr = errors.New("workspace must be an existing directory")
		case desc.preflightEnabled != nil && binary.Available:
			localCfg := cfg.Codex
			localCfg.BinaryPath, localCfg.PreflightEnabled = binary.ResolvedPath, false
			workspaceErr = desc.newBuilder(localCfg, "").Preflight(ctx, executor.PreflightRequest{Workspace: workspace})
		}
		report.validate("workspace", workspaceErr, "Workspace is available.", "Choose an existing directory permitted by the executor sandbox.")
	} else {
		// Codex preflight requires a directory even for connectivity-only checks.
		workspace = os.TempDir()
	}

	switch {
	case desc.preflightEnabled == nil:
		report.skip("preflight", "This executor has no upstream preflight.")
	case configErr == nil && !desc.preflightEnabled(cfg):
		report.skip("preflight", "Codex upstream preflight is disabled.")
	case !report.OK:
		report.skip("preflight", "Resolve the failed readiness checks before checking upstream connectivity.")
	default:
		preflightCfg := cfg.Codex
		preflightCfg.BinaryPath = binary.ResolvedPath
		err := desc.newBuilder(preflightCfg, "").Preflight(ctx, executor.PreflightRequest{Workspace: workspace})
		report.validate("preflight", err, "Upstream connectivity preflight passed.", "Check upstream connectivity, proxy settings, and TLS trust.")
	}
	return report
}

func runExecutors(ctx context.Context, action string, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	invalid := func() int {
		return commandError(stdout, stderr, "invalid_arguments", "invalid executor command options. See csm executors "+action+" --help.")
	}
	if err := flags.Parse(args); err != nil {
		return invalid()
	}
	if action == "list" {
		if flags.NArg() != 0 {
			return invalid()
		}
		cfg, _, err := loadRuntimeConfig(flags)
		if err != nil {
			return commandError(stdout, stderr, "invalid_config", err.Error())
		}
		if !writeJSON(stdout, stderr, struct {
			Executors        []executorListItem `json:"executors"`
			LiveAuthVerified bool               `json:"live_auth_verified"`
			Note             string             `json:"note"`
		}{
			Executors: listExecutors(cfg),
			Note:      "Binary availability is a local lookup. Local credential presence does not prove live authentication, token validity, or available quota.",
		}) {
			return 1
		}
		return 0
	}
	positional := flags.Args()
	if len(positional) == 0 {
		return invalid()
	}
	desc := lookupExecutor(positional[0])
	if desc == nil {
		return commandError(stdout, stderr, "unknown_executor", "unknown executor. Use csm executors list to discover available names.")
	}
	if err := flags.Parse(positional[1:]); err != nil || flags.NArg() != 0 {
		return invalid()
	}
	cfg, _, err := loadRuntimeConfig(flags)
	if action == "check" {
		report := desc.check(ctx, flags, cfg, err)
		if !writeJSON(stdout, stderr, report) || !report.OK {
			return 1
		}
		return 0
	}
	if err != nil {
		return commandError(stdout, stderr, "invalid_config", err.Error())
	}
	if !writeJSON(stdout, stderr, desc.inspect(cfg)) {
		return 1
	}
	return 0
}
