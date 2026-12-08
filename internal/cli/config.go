package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/GilbertXD/CSM/internal/executor/registry"
)

type runtimeConfig struct {
	BuilderModel  string
	BuilderEffort string
	Executors     map[string]json.RawMessage
}

func (cfg runtimeConfig) MarshalJSON() ([]byte, error) {
	fields := make(map[string]any, len(cfg.Executors)+2)
	for name, raw := range cfg.Executors {
		fields[name] = raw
	}
	fields["builder_model"], fields["builder_effort"] = cfg.BuilderModel, cfg.BuilderEffort
	return json.Marshal(fields)
}

type configLocation struct {
	ConfigPath   string `json:"config_path"`
	ConfigSource string `json:"config_source"`
	ConfigFound  bool   `json:"config_found"`
}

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

func locateConfig(flags *flag.FlagSet) (configLocation, error) {
	location := configLocation{ConfigPath: flagValue[string](flags, "config"), ConfigSource: "flag"}
	switch {
	case flagWasSet(flags, "config"):
		if location.ConfigPath == "" {
			return location, errors.New("--config must name a file")
		}
	case os.Getenv("CSM_CONFIG") != "":
		location.ConfigSource, location.ConfigPath = "env", os.Getenv("CSM_CONFIG")
	default:
		location.ConfigSource = "default"
		location.ConfigPath, _ = defaultCSMPath("config.json")
	}
	return location, nil
}

func (app application) loadRuntimeConfig(flags *flag.FlagSet) (runtimeConfig, configLocation, error) {
	cfg := runtimeConfig{Executors: make(map[string]json.RawMessage)}
	location, err := locateConfig(flags)
	if err != nil || location.ConfigPath == "" {
		return cfg, location, err
	}
	info, err := os.Stat(location.ConfigPath)
	if errors.Is(err, os.ErrNotExist) && location.ConfigSource == "default" {
		return cfg, location, nil
	}
	if err != nil {
		return cfg, location, configReadError(err)
	}
	location.ConfigFound = true
	if !info.Mode().IsRegular() {
		return cfg, location, errors.New("CSM configuration must be a regular JSON file")
	}
	data, err := os.ReadFile(location.ConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && location.ConfigSource == "default" {
			location.ConfigFound = false
			return cfg, location, nil
		}
		return cfg, location, configReadError(err)
	}
	err = app.decodeRuntimeConfig(data, &cfg)
	return cfg, location, err
}

func (app application) decodeRuntimeConfig(data []byte, cfg *runtimeConfig) error {
	var fields map[string]json.RawMessage
	if err := registry.DecodeConfig(data, &fields); err != nil {
		return errors.New("invalid CSM configuration JSON or unknown field")
	}
	for _, option := range []struct {
		name   string
		target *string
	}{{"builder_model", &cfg.BuilderModel}, {"builder_effort", &cfg.BuilderEffort}} {
		if field, ok := fields[option.name]; ok {
			field = bytes.TrimSpace(field)
			if len(field) == 0 || field[0] != '"' || json.Unmarshal(field, option.target) != nil {
				return fmt.Errorf("%s must be a string", option.name)
			}
			delete(fields, option.name)
		}
	}
	for _, reg := range app.registry.List() {
		if raw, ok := fields[reg.Name]; ok {
			normalized, err := reg.ValidateConfig(raw)
			if err != nil {
				return fmt.Errorf("invalid %s configuration: %w", reg.Name, err)
			}
			cfg.Executors[reg.Name] = normalized
			delete(fields, reg.Name)
		}
	}
	if len(fields) != 0 {
		return errors.New("invalid CSM configuration JSON or unknown field")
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

// overlayConfig merges object fields recursively. Scalar values and arrays
// supplied by the more specific layer replace the inherited value.
func overlayConfig(base, overrides json.RawMessage) (json.RawMessage, error) {
	if len(overrides) == 0 {
		return base, nil
	}
	var dst, src map[string]json.RawMessage
	if err := registry.DecodeConfig(base, &dst); err != nil {
		return nil, err
	}
	if err := registry.DecodeConfig(overrides, &src); err != nil {
		return nil, err
	}
	for key, value := range src {
		previous := dst[key]
		if bytes.HasPrefix(bytes.TrimSpace(previous), []byte("{")) && bytes.HasPrefix(bytes.TrimSpace(value), []byte("{")) {
			merged, err := overlayConfig(previous, value)
			if err != nil {
				return nil, err
			}
			value = merged
		}
		dst[key] = value
	}
	return json.Marshal(dst)
}

func executorFlagValues(reg registry.Registration, flags *flag.FlagSet) map[string]any {
	values := make(map[string]any)
	if flags != nil {
		flags.Visit(func(f *flag.Flag) {
			if slices.ContainsFunc(reg.Flags, func(option registry.FlagOption) bool { return option.Name == f.Name }) {
				values[f.Name] = f.Value.(flag.Getter).Get()
			}
		})
	}
	return values
}

func (cfg runtimeConfig) executorConfig(reg registry.Registration, instanceConfig json.RawMessage, explicit map[string]any) (json.RawMessage, error) {
	raw, err := overlayConfig(reg.DefaultConfig(), cfg.Executors[reg.Name])
	if err == nil {
		raw, err = overlayConfig(raw, instanceConfig)
	}
	if err == nil && len(explicit) != 0 {
		raw, err = reg.ApplyFlagOverrides(raw, explicit)
	}
	if err != nil {
		return nil, err
	}
	return reg.ValidateConfig(raw)
}

func (app application) effectiveConfig(cfg runtimeConfig) (runtimeConfig, error) {
	effective := runtimeConfig{BuilderModel: cfg.BuilderModel, BuilderEffort: cfg.BuilderEffort, Executors: make(map[string]json.RawMessage)}
	for _, reg := range app.registry.List() {
		raw, err := cfg.executorConfig(reg, nil, nil)
		if err != nil {
			return runtimeConfig{}, err
		}
		effective.Executors[reg.Name] = raw
	}
	return effective, nil
}

func (app application) runConfig(action string, flags *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	parseErr := flags.Parse(args)
	if parseErr != nil || flags.NArg() != 0 {
		return commandError(stdout, stderr, "invalid_arguments", "invalid configuration command options. See csm config "+action+" --help.")
	}
	if action == "init" {
		location, err := locateConfig(flags)
		if err == nil && location.ConfigPath == "" {
			err = errors.New("cannot resolve the default configuration path")
		}
		if err == nil {
			cfg, configErr := app.effectiveConfig(runtimeConfig{})
			if configErr == nil {
				err = initializeConfig(location.ConfigPath, cfg)
			} else {
				err = configErr
			}
		}
		if err != nil {
			return commandError(stdout, stderr, "config_init", err.Error())
		}
		location.ConfigFound = true
		if !writeJSON(stdout, stderr, location) {
			return 1
		}
		return 0
	}
	cfg, location, err := app.loadRuntimeConfig(flags)
	if err == nil {
		cfg, err = app.effectiveConfig(cfg)
	}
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

func initializeConfig(path string, cfg runtimeConfig) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".csm-config-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(append(data, '\n'))
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	// Link publishes an already complete file with no replacement.
	if err := os.Link(file.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return errors.New("configuration file already exists")
		}
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}
