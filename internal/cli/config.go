package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/codex"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type runtimeConfig struct {
	BuilderModel  string                         `json:"builder_model"`
	BuilderEffort string                         `json:"builder_effort"`
	Codex         workflow.ExecutorRuntimeConfig `json:"codex"`
}

type configLocation struct {
	ConfigPath   string `json:"config_path"`
	ConfigSource string `json:"config_source"`
	ConfigFound  bool   `json:"config_found"`
}

const defaultPreflightTimeout = 15 * time.Second

func defaultCSMPath(name string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".csm", name), nil
}

func resolveStateDir(flags *flag.FlagSet) (path, source string, err error) {
	source = "flag"
	path = flagValue[string](flags, "state-dir")
	switch {
	case flagWasSet(flags, "state-dir"):
		if path == "" {
			return "", source, errors.New("--state-dir must name a directory")
		}
	case os.Getenv("CSM_STATE_DIR") != "":
		source, path = "env", os.Getenv("CSM_STATE_DIR")
	default:
		source = "default"
		path, err = defaultCSMPath("runs")
		if err != nil {
			return "", source, fmt.Errorf("resolve default state directory: %w", err)
		}
	}
	path, err = filepath.Abs(path)
	return path, source, err
}

func loadRuntimeConfig(flags *flag.FlagSet) (runtimeConfig, configLocation, error) {
	cfg := runtimeConfig{Codex: workflow.ExecutorRuntimeConfig{
		InstanceName: codex.Name, PreflightEnabled: true,
		PreflightTimeoutMs: defaultPreflightTimeout.Milliseconds(), AllowProjectDocs: true,
	}}
	location := configLocation{ConfigPath: flagValue[string](flags, "config"), ConfigSource: "flag"}
	switch {
	case flagWasSet(flags, "config"):
		if location.ConfigPath == "" {
			return cfg, location, errors.New("--config must name a file")
		}
	case os.Getenv("CSM_CONFIG") != "":
		location.ConfigSource, location.ConfigPath = "env", os.Getenv("CSM_CONFIG")
	default:
		location.ConfigSource = "default"
		location.ConfigPath, _ = defaultCSMPath("config.json")
	}
	if err := readRuntimeConfig(&cfg, &location); err != nil {
		return cfg, location, err
	}
	if err := applyRuntimeOverrides(&cfg, flags); err != nil {
		return cfg, location, err
	}
	return cfg, location, nil
}

func readRuntimeConfig(cfg *runtimeConfig, location *configLocation) error {
	if location.ConfigPath == "" {
		return nil
	}
	info, err := os.Stat(location.ConfigPath)
	if errors.Is(err, os.ErrNotExist) && location.ConfigSource == "default" {
		return nil
	}
	if err != nil {
		return configReadError(err)
	}
	location.ConfigFound = true
	if !info.Mode().IsRegular() {
		return errors.New("CSM configuration must be a regular JSON file")
	}
	data, err := os.ReadFile(location.ConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && location.ConfigSource == "default" {
			location.ConfigFound = false
			return nil
		}
		return configReadError(err)
	}
	if decodeObject(data, cfg) != nil {
		return errors.New("invalid CSM configuration JSON or unknown field")
	}
	if err := cfg.Codex.Validate(); err != nil {
		return fmt.Errorf("invalid CSM configuration: %w", err)
	}
	return nil
}

func configReadError(err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return fmt.Errorf("read CSM configuration: %w", err)
}

func applyRuntimeOverrides(cfg *runtimeConfig, flags *flag.FlagSet) error {
	for _, override := range []struct {
		name   string
		target *string
	}{
		{"builder-model", &cfg.BuilderModel}, {"builder-effort", &cfg.BuilderEffort},
		{"codex-bin", &cfg.Codex.BinaryPath}, {"codex-auth-source", &cfg.Codex.AuthSource},
		{"codex-http-proxy", &cfg.Codex.Proxy.HTTPProxy}, {"codex-https-proxy", &cfg.Codex.Proxy.HTTPSProxy},
		{"codex-all-proxy", &cfg.Codex.Proxy.ALLProxy}, {"codex-no-proxy", &cfg.Codex.Proxy.NOProxy},
	} {
		if flagWasSet(flags, override.name) {
			*override.target = flagValue[string](flags, override.name)
		}
	}
	if flagWasSet(flags, "codex-preflight") {
		cfg.Codex.PreflightEnabled = flagValue[bool](flags, "codex-preflight")
	}
	if flagWasSet(flags, "codex-disable-project-docs") {
		cfg.Codex.AllowProjectDocs = !flagValue[bool](flags, "codex-disable-project-docs")
	}
	if flagWasSet(flags, "codex-preflight-timeout") {
		timeout := flagValue[time.Duration](flags, "codex-preflight-timeout")
		if timeout <= 0 {
			return errors.New("Codex preflight timeout must be positive")
		}
		cfg.Codex.PreflightTimeoutMs = max(1, timeout.Milliseconds())
	}
	if cfg.Codex.PreflightTimeoutMs == 0 {
		cfg.Codex.PreflightTimeoutMs = defaultPreflightTimeout.Milliseconds()
	}
	if cfg.Codex.InstanceName == "" {
		cfg.Codex.InstanceName = codex.Name
	}
	if cfg.Codex.AuthSource != "" {
		absolute, err := filepath.Abs(cfg.Codex.AuthSource)
		if err != nil {
			return errors.New("cannot resolve Codex auth source")
		}
		cfg.Codex.AuthSource = absolute
	}
	return cfg.Codex.Validate()
}

func resolveRuntimeConfig(flags *flag.FlagSet) (runtimeConfig, error) {
	cfg, _, err := loadRuntimeConfig(flags)
	return cfg, err
}

func runConfig(action string, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	parseErr := flags.Parse(args)
	if parseErr != nil || flags.NArg() != 0 {
		return commandError(stdout, stderr, "invalid_arguments", "invalid configuration command options. See csm config "+action+" --help.")
	}
	cfg, location, err := loadRuntimeConfig(flags)
	if action == "validate" {
		report := struct {
			configLocation
			Valid  bool     `json:"valid"`
			Errors []string `json:"errors"`
		}{configLocation: location, Valid: err == nil, Errors: []string{}}
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
		}
		if !writeJSON(stdout, stderr, report) || !report.Valid {
			return 1
		}
		return 0
	}
	if err != nil {
		return commandError(stdout, stderr, "invalid_config", err.Error())
	}
	stateDir, source, err := resolveStateDir(flags)
	if err != nil {
		return commandError(stdout, stderr, "state_dir", err.Error())
	}
	report := struct {
		configLocation
		StateDir       string        `json:"state_dir"`
		StateDirSource string        `json:"state_dir_source"`
		Config         runtimeConfig `json:"config"`
	}{location, stateDir, source, cfg}
	if !writeJSON(stdout, stderr, report) {
		return 1
	}
	return 0
}
