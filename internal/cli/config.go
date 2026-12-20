package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/permission"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

const proxyConfigKey = "proxy"

type runtimeConfig struct {
	Permissions   permission.Profile
	DefaultModel  string
	DefaultEffort string
	Proxy         *executor.ProxyConfig
	Executors     map[string]json.RawMessage
}

func (cfg runtimeConfig) MarshalJSON() ([]byte, error) {
	fields := make(map[string]any, len(cfg.Executors)+3)
	for name, raw := range cfg.Executors {
		if name != proxyConfigKey && name != "permissions" {
			fields[name] = raw
		}
	}
	fields["default_model"], fields["default_effort"] = cfg.DefaultModel, cfg.DefaultEffort
	if cfg.Permissions != nil {
		fields["permissions"] = cfg.Permissions
	}
	if cfg.Proxy != nil {
		fields[proxyConfigKey] = cfg.Proxy
	}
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
	// Only inherit credential-free transport values. A supplied legacy block is an explicit override.
	proxy := new(executor.ProxyConfig)
	for _, f := range proxyConfigFields(proxy) {
		val := os.Getenv(f.name)
		if val == "" {
			val = os.Getenv(strings.ToUpper(f.name))
		}
		if val != "" && isolation.ValidateSafeProxyEnvValue(f.name, val) == nil {
			*f.value = val
		}
	}
	if *proxy != (executor.ProxyConfig{}) && proxy.Validate() == nil {
		cfg.Proxy = proxy
	}
	location, err := locateConfig(flags)
	if err != nil || location.ConfigPath == "" {
		return cfg, location, err
	}
	info, err := os.Stat(location.ConfigPath)
	if errors.Is(err, os.ErrNotExist) && location.ConfigSource == "default" {
		return cfg, location, nil
	}
	if err != nil {
		return cfg, location, configReadError(location.ConfigPath, err)
	}
	location.ConfigFound = true
	if !info.Mode().IsRegular() {
		return cfg, location, fmt.Errorf("CSM configuration %q must be a regular JSON file", location.ConfigPath)
	}
	data, err := os.ReadFile(location.ConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && location.ConfigSource == "default" {
			location.ConfigFound = false
			return cfg, location, nil
		}
		return cfg, location, configReadError(location.ConfigPath, err)
	}
	err = app.decodeRuntimeConfig(location.ConfigPath, data, &cfg)
	return cfg, location, err
}

func (app application) decodeRuntimeConfig(path string, data []byte, cfg *runtimeConfig) error {
	var fields map[string]json.RawMessage
	if err := registry.DecodeConfig(data, &fields); err != nil {
		return fmt.Errorf("CSM configuration %q must contain a valid JSON object with unique keys", path)
	}
	registrations := app.registry.List()
	known := map[string]bool{"permissions": true, "default_model": true, "default_effort": true, proxyConfigKey: true}
	for _, reg := range registrations {
		known[reg.Name] = true
	}
	for _, diagnostic := range app.pluginDiagnostics {
		// Keep other executors usable when a configured plugin fails discovery.
		known[diagnostic.Name] = true
	}
	var unknown []string
	for name := range fields {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) != 0 {
		slices.Sort(unknown)
		return fmt.Errorf("CSM configuration %q has unknown fields at the top level %q", path, unknown)
	}
	for _, option := range []struct {
		name   string
		target *string
	}{{"default_model", &cfg.DefaultModel}, {"default_effort", &cfg.DefaultEffort}} {
		if field, ok := fields[option.name]; ok {
			field = bytes.TrimSpace(field)
			if len(field) == 0 || field[0] != '"' || json.Unmarshal(field, option.target) != nil {
				return fmt.Errorf("CSM configuration %q field %s must be a string", path, option.name)
			}
		}
	}
	if raw, ok := fields["permissions"]; ok {
		if err := registry.DecodeConfig(raw, &cfg.Permissions); err != nil {
			return errors.New("invalid permissions object")
		}
		if err := cfg.Permissions.Validate(); err != nil {
			return err
		}
	}
	if raw, ok := fields[proxyConfigKey]; ok {
		proxy, err := decodeProxyConfig(raw)
		if err != nil {
			return fmt.Errorf("CSM configuration %q: %w", path, err)
		}
		cfg.Proxy = proxy
	}
	for _, reg := range registrations {
		if reg.Name == "permissions" || reg.Name == proxyConfigKey {
			continue // Reserved global settings.
		}
		if raw, ok := fields[reg.Name]; ok {
			if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
				return fmt.Errorf("CSM configuration %q field %s must be a JSON object", path, reg.Name)
			}
			cfg.Executors[reg.Name] = raw
		}
	}
	return nil
}

type proxyConfigField struct {
	name  string
	value *string
}

func proxyConfigFields(proxy *executor.ProxyConfig) []proxyConfigField {
	return []proxyConfigField{
		{"http_proxy", &proxy.HTTPProxy}, {"https_proxy", &proxy.HTTPSProxy},
		{"all_proxy", &proxy.ALLProxy}, {"no_proxy", &proxy.NOProxy},
	}
}

func decodeProxyConfig(raw json.RawMessage) (*executor.ProxyConfig, error) {
	var fields map[string]json.RawMessage
	if err := registry.DecodeConfig(raw, &fields); err != nil {
		return nil, errors.New("proxy must be a JSON object with unique keys")
	}
	var proxy executor.ProxyConfig
	for _, field := range proxyConfigFields(&proxy) {
		if value, ok := fields[field.name]; ok {
			value = bytes.TrimSpace(value)
			if len(value) == 0 || value[0] != '"' || json.Unmarshal(value, field.value) != nil {
				return nil, fmt.Errorf("proxy.%s must be a string", field.name)
			}
			if err := isolation.ValidateSafeProxyEnvValue(field.name, *field.value); err != nil {
				return nil, fmt.Errorf("proxy.%s: %w", field.name, err)
			}
			delete(fields, field.name)
		}
	}
	if len(fields) != 0 {
		return nil, fmt.Errorf("proxy has unknown keys %q", slices.Sorted(maps.Keys(fields)))
	}
	return &proxy, nil
}

func (cfg runtimeConfig) proxyEnv() map[string]string {
	if cfg.Proxy == nil {
		return nil
	}
	env := make(map[string]string, 8)
	for _, field := range proxyConfigFields(cfg.Proxy) {
		if value := *field.value; value != "" {
			env[field.name], env[strings.ToUpper(field.name)] = value, value
		}
	}
	return env
}

func configReadError(path string, err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return fmt.Errorf("read CSM configuration %q: %w", path, err)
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

func executorConfigInput(source string) (json.RawMessage, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return json.RawMessage("{}"), nil
	}
	if strings.HasPrefix(source, "{") || json.Valid([]byte(source)) {
		return json.RawMessage(source), nil
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return nil, errors.New("cannot read --executor-config as a JSON object or file")
	}
	if len(data) == 0 {
		return nil, errors.New("--executor-config file must contain a JSON object")
	}
	return data, nil
}

// Reserve policy overrides at user input boundaries. Adapter-generated defaults
// and saved run snapshots retain their original representation.
func validateExecutorOverrides(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := registry.DecodeConfig(raw, &fields); err != nil {
		return err
	}
	for _, name := range []string{"model", "effort"} {
		if fields[name] != nil {
			return fmt.Errorf("%s is an execution policy. Use --builder-%s on run or --%s on check and instance creation", name, name, name)
		}
	}
	return nil
}

func (cfg runtimeConfig) executorConfig(reg registry.Registration, instanceConfig json.RawMessage, flags *flag.FlagSet) (json.RawMessage, error) {
	var explicit json.RawMessage
	if flags != nil && flagWasSet(flags, "executor-config") {
		var err error
		explicit, err = executorConfigInput(flagValue[string](flags, "executor-config"))
		if err != nil {
			return nil, err
		}
	}
	raw := reg.DefaultConfig()
	for _, layer := range []json.RawMessage{cfg.Executors[reg.Name], instanceConfig, explicit} {
		if err := validateExecutorOverrides(layer); err != nil {
			return nil, err
		}
		var err error
		raw, err = overlayConfig(raw, layer)
		if err != nil {
			return nil, err
		}
	}
	return reg.ValidateConfig(raw)
}

func (app application) effectiveConfig(cfg runtimeConfig) (runtimeConfig, error) {
	effective := runtimeConfig{Permissions: cfg.Permissions, DefaultModel: cfg.DefaultModel, DefaultEffort: cfg.DefaultEffort, Proxy: cfg.Proxy, Executors: make(map[string]json.RawMessage)}
	for _, reg := range app.registry.List() {
		raw, err := cfg.executorConfig(reg, nil, nil)
		if err != nil {
			return runtimeConfig{}, fmt.Errorf("invalid %s configuration: %w", reg.Name, err)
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
			cfg := runtimeConfig{Executors: make(map[string]json.RawMessage)}
			for _, reg := range app.registry.List() {
				cfg.Executors[reg.Name] = reg.DefaultConfig()
			}
			err = initializeConfig(location.ConfigPath, cfg)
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
			Valid  bool                  `json:"valid"`
			Errors []string              `json:"errors"`
			Proxy  *executor.ProxyConfig `json:"proxy,omitempty"`
		}{configLocation: location, Valid: err == nil, Errors: []string{}}
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
		} else {
			report.Proxy = cfg.Proxy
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
	if err := hostfs.MkdirAll(dir, 0o700); err != nil {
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
	return hostfs.SyncDir(parent)
}
