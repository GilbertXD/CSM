// Package daphnis adapts Daphnis CLI to the shared executor contract.
package daphnis

import (
	"context"
	"crypto/x509"
	"errors"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const Name = "daphnis"

const defaultPreflightTimeout = 15 * time.Second

type ProxyConfig = executor.ProxyConfig

type Config struct {
	BinaryPath         string
	InstanceName       string
	AuthSource         string
	AuthEnvVar         string
	RefreshAuth        bool
	Provider           string
	Model              string
	Thinking           string
	BaseURL            string
	Proxy              ProxyConfig
	AllowManagedMCP    *bool // Defaults to false; requires explicit opt-in.
	PreflightEnabled   *bool // Defaults to true.
	PreflightTimeout   time.Duration
	PreflightTargetURL string
	PreflightDialer    func(context.Context, string, string) (net.Conn, error)
	preflightRootCAs   *x509.CertPool
}

func enabled(setting *bool) bool { return setting == nil || *setting }

func enabledDefaultFalse(setting *bool) bool { return setting != nil && *setting }

// configDocument is the non-secret, persistable subset of Config.
type configDocument struct {
	InstanceName       string        `json:"instance_name,omitempty"`
	BinaryPath         *string       `json:"binary_path,omitempty"`
	AuthSource         *string       `json:"auth_source,omitempty"`
	Provider           *string       `json:"provider,omitempty"`
	Model              *string       `json:"model,omitempty"`
	Thinking           *string       `json:"thinking,omitempty"`
	BaseURL            *string       `json:"base_url,omitempty"`
	Proxy              proxyDocument `json:"proxy,omitzero"`
	AllowManagedMCP    *bool         `json:"allow_managed_mcp,omitempty"`
	PreflightEnabled   *bool         `json:"preflight_enabled,omitempty"`
	PreflightTimeoutMs *int64        `json:"preflight_timeout_ms,omitempty"`
}

type proxyDocument struct {
	HTTPProxy  *string `json:"http_proxy,omitempty"`
	HTTPSProxy *string `json:"https_proxy,omitempty"`
	ALLProxy   *string `json:"all_proxy,omitempty"`
	NOProxy    *string `json:"no_proxy,omitempty"`
}

func configString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (doc proxyDocument) runtime() ProxyConfig {
	return ProxyConfig{
		HTTPProxy: configString(doc.HTTPProxy), HTTPSProxy: configString(doc.HTTPSProxy),
		ALLProxy: configString(doc.ALLProxy), NOProxy: configString(doc.NOProxy),
	}
}

type proxyConfigError struct{ error }

func validProvider(provider string) bool {
	return provider == "" || provider == "deepseek" || provider == "mimo"
}

func validThinking(thinking string) bool {
	switch thinking {
	case "", "off", "on", "low", "high", "max":
		return true
	default:
		return false
	}
}

func validBaseURL(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && u.User == nil && u.Hostname() != "" && (u.Scheme == "https" || u.Scheme == "http") && u.Fragment == ""
}

func (doc configDocument) validate() error {
	if doc.InstanceName != "" && !registry.ValidName(doc.InstanceName) {
		return errors.New("invalid Daphnis executor instance name")
	}
	if doc.PreflightTimeoutMs != nil && (*doc.PreflightTimeoutMs <= 0 || *doc.PreflightTimeoutMs > math.MaxInt64/int64(time.Millisecond)) {
		return errors.New("Daphnis preflight timeout must be positive and representable as a duration")
	}
	if err := (registry.AuthSelector{AuthSource: configString(doc.AuthSource)}).Validate(); err != nil {
		return err
	}
	if path := configString(doc.BinaryPath); strings.ContainsAny(path, "\x00\r\n") || strings.Contains(path, "://") {
		return errors.New("Daphnis binary must be a local file path")
	}
	if !validProvider(configString(doc.Provider)) {
		return errors.New("Daphnis provider must be deepseek or mimo")
	}
	if model := configString(doc.Model); strings.ContainsAny(model, "\x00\r\n") || (doc.Model != nil && model != "" && strings.TrimSpace(model) == "") {
		return errors.New("Daphnis model name is invalid")
	}
	if !validThinking(configString(doc.Thinking)) {
		return errors.New("Daphnis thinking mode must be off, on, low, high, or max")
	}
	if !validBaseURL(configString(doc.BaseURL)) {
		return errors.New("Daphnis base URL must be an HTTP(S) URL without embedded credentials")
	}
	if err := doc.Proxy.runtime().Validate(); err != nil {
		return proxyConfigError{err}
	}
	return nil
}

func (doc configDocument) withDefaults() configDocument {
	if doc.InstanceName == "" {
		doc.InstanceName = Name
	}
	if doc.AllowManagedMCP == nil {
		doc.AllowManagedMCP = new(false)
	}
	if doc.PreflightEnabled == nil {
		doc.PreflightEnabled = new(true)
	}
	if doc.PreflightTimeoutMs == nil {
		doc.PreflightTimeoutMs = new(defaultPreflightTimeout.Milliseconds())
	}
	return doc
}

func (doc configDocument) runtime(opts registry.BuildOptions) (Config, error) {
	doc = doc.withDefaults()
	if opts.InstanceName != "" {
		doc.InstanceName = opts.InstanceName
	}
	authSource := opts.Auth.AuthSource
	if authSource == "" {
		authSource = configString(doc.AuthSource)
	}
	cfg := Config{
		BinaryPath: configString(doc.BinaryPath), InstanceName: doc.InstanceName,
		AuthSource: authSource, AuthEnvVar: opts.Auth.EnvVar,
		Provider: configString(doc.Provider), Model: configString(doc.Model),
		Thinking: configString(doc.Thinking), BaseURL: configString(doc.BaseURL),
		Proxy: doc.Proxy.runtime(), AllowManagedMCP: doc.AllowManagedMCP,
		PreflightEnabled: doc.PreflightEnabled,
		PreflightTimeout: time.Duration(*doc.PreflightTimeoutMs) * time.Millisecond,
	}
	return cfg, cfg.validate()
}

func (cfg Config) validate() error {
	if err := cfg.Proxy.Validate(); err != nil {
		return err
	}
	if cfg.PreflightTimeout < 0 {
		return errors.New("Daphnis preflight timeout must be non-negative")
	}
	if cfg.InstanceName != "" && !sessionIDPattern.MatchString(cfg.InstanceName) {
		return errors.New("invalid Daphnis executor instance name")
	}
	if !validProvider(cfg.Provider) {
		return errors.New("Daphnis provider must be deepseek or mimo")
	}
	if strings.ContainsAny(cfg.Model, "\x00\r\n") {
		return errors.New("Daphnis model name is invalid")
	}
	if !validThinking(cfg.Thinking) {
		return errors.New("Daphnis thinking mode must be off, on, low, high, or max")
	}
	if !validBaseURL(cfg.BaseURL) {
		return errors.New("Daphnis base URL must be an HTTP(S) URL without embedded credentials")
	}
	return (registry.AuthSelector{EnvVar: cfg.AuthEnvVar, AuthSource: cfg.AuthSource}).Validate()
}

func localToolBinary() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "bin", Name)
}

// ResolveBinary resolves an executable Daphnis CLI to an absolute path.
func ResolveBinary(path string) (string, error) {
	var err error
	if path == "" {
		path, err = exec.LookPath(Name)
		if err == nil {
			path, err = filepath.Abs(path)
		}
		if err != nil {
			path = localToolBinary()
		}
	}
	if path != "" {
		absolute, err := filepath.Abs(path)
		if err == nil {
			info, err := os.Stat(absolute)
			if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
				return absolute, nil
			}
		}
	}
	return "", &executor.ExecutionError{
		Outcome: executor.OutcomeFailed, Kind: executor.FailureBinaryNotFound,
		Message: "Daphnis CLI executable unavailable. Install daphnis on PATH or set --daphnis-bin to an executable file.",
	}
}

type runtimeEnv struct {
	base      map[string]string
	dotEnv    map[string]string
	provider  string
	authKey   string
	hasAPIKey bool
}

func providerAPIKeyVar(provider string) string {
	if provider == "mimo" {
		return "MIMO_API_KEY"
	}
	return "DEEPSEEK_API_KEY"
}

func providerBaseURLVar(provider string) string {
	if provider == "mimo" {
		return "MIMO_BASE_URL"
	}
	return "DEEPSEEK_BASE_URL"
}

func (cfg Config) authEnvVar() string {
	if cfg.AuthEnvVar != "" {
		return cfg.AuthEnvVar
	}
	return providerAPIKeyVar(cfg.Provider)
}

func inferProviderFromModel(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if p, m, ok := strings.Cut(raw, "/"); ok && validProvider(p) && p != "" && m != "" {
		return p
	}
	if p, m, ok := strings.Cut(raw, ":"); ok && validProvider(p) && p != "" && m != "" {
		return p
	}
	switch {
	case strings.HasPrefix(raw, "deepseek-"):
		return "deepseek"
	case strings.HasPrefix(raw, "mimo-"):
		return "mimo"
	default:
		return ""
	}
}

func (cfg Config) resolveActiveProvider(policy executor.Policy) string {
	if p := inferProviderFromModel(policy.Model); p != "" {
		return p
	}
	if cfg.Provider != "" {
		return cfg.Provider
	}
	if p := strings.TrimSpace(policy.Env["LLM_PROVIDER"]); p != "" && validProvider(p) {
		return p
	}
	if p := strings.TrimSpace(os.Getenv("LLM_PROVIDER")); p != "" && validProvider(p) {
		return p
	}
	switch cfg.AuthEnvVar {
	case "MIMO_API_KEY":
		return "mimo"
	case "DEEPSEEK_API_KEY":
		return "deepseek"
	}
	return ""
}

func (cfg Config) resolveEnv(policy executor.Policy) runtimeEnv {
	env := runtimeEnv{
		base:     make(map[string]string),
		dotEnv:   make(map[string]string),
		provider: cfg.resolveActiveProvider(policy),
	}
	allowHost := []string{
		"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "TZ",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE",
	}
	for _, key := range allowHost {
		if value, ok := os.LookupEnv(key); ok {
			env.base[key] = value
		}
		if value, ok := policy.Env[key]; ok {
			env.base[key] = value
		}
	}
	for _, key := range []string{"LLM_PROVIDER", "LLM_MODEL"} {
		value, ok := os.LookupEnv(key)
		if pval, pok := policy.Env[key]; pok {
			value, ok = pval, true
		}
		if !ok || value == "" || strings.ContainsAny(value, "\x00\r\n") {
			continue
		}
		if key == "LLM_PROVIDER" && !validProvider(value) {
			continue
		}
		env.base[key] = value
	}

	// Only forward the active provider's base URL (never unrelated providers or embedded creds).
	baseURLKeys := []string{"DEEPSEEK_BASE_URL", "MIMO_BASE_URL"}
	if env.provider != "" {
		baseURLKeys = []string{providerBaseURLVar(env.provider)}
	}
	for _, key := range baseURLKeys {
		value, ok := os.LookupEnv(key)
		if pval, pok := policy.Env[key]; pok {
			value, ok = pval, true
		}
		if ok && value != "" && validBaseURL(value) {
			env.base[key] = value
		}
	}

	// Strict credential allowlist: forward only the single active provider's API key.
	if cfg.AuthEnvVar != "" {
		key := os.Getenv(cfg.AuthEnvVar)
		if value, ok := policy.Env[cfg.AuthEnvVar]; ok {
			key = value
		}
		if key != "" {
			targetVar := providerAPIKeyVar(env.provider)
			env.authKey, env.hasAPIKey = key, true
			env.base[targetVar] = key
		}
	} else if env.provider != "" {
		targetVar := providerAPIKeyVar(env.provider)
		key := os.Getenv(targetVar)
		if value, ok := policy.Env[targetVar]; ok {
			key = value
		}
		if key != "" {
			env.authKey, env.hasAPIKey = key, true
			env.base[targetVar] = key
		}
	} else {
		// Unspecified provider: select at most one provider key, preferring policy.Env over host env.
		selected := false
		for _, source := range []func(string) string{
			func(k string) string { return policy.Env[k] },
			os.Getenv,
		} {
			for _, candidate := range []struct {
				provider, keyVar string
			}{
				{"deepseek", "DEEPSEEK_API_KEY"},
				{"mimo", "MIMO_API_KEY"},
			} {
				if value := source(candidate.keyVar); value != "" {
					env.provider = candidate.provider
					env.authKey, env.hasAPIKey = value, true
					env.base[candidate.keyVar] = value
					selected = true
					break
				}
			}
			if selected {
				break
			}
		}
		if env.provider != "" {
			otherURLVar := providerBaseURLVar("deepseek")
			if env.provider == "deepseek" {
				otherURLVar = providerBaseURLVar("mimo")
			}
			delete(env.base, otherURLVar)
		}
	}

	// Only allow TAVILY_API_KEY from policy when web tools are explicitly enabled.
	if policy.NetworkAccess {
		if value, ok := policy.Env["TAVILY_API_KEY"]; ok && value != "" {
			env.base["TAVILY_API_KEY"] = value
		}
	}

	if cfg.Provider != "" {
		env.base["LLM_PROVIDER"] = cfg.Provider
	}
	if cfg.Model != "" {
		env.base["LLM_MODEL"] = cfg.Model
	}
	if cfg.BaseURL != "" {
		targetProvider := env.provider
		if targetProvider == "" {
			targetProvider = env.base["LLM_PROVIDER"]
		}
		env.base[providerBaseURLVar(targetProvider)] = cfg.BaseURL
	}

	proxyVars := map[string]string{
		"HTTP_PROXY": cfg.Proxy.HTTPProxy, "HTTPS_PROXY": cfg.Proxy.HTTPSProxy, "ALL_PROXY": cfg.Proxy.ALLProxy,
	}
	proxyVars["NO_PROXY"] = cfg.Proxy.NOProxy
	for key, value := range proxyVars {
		if value != "" {
			env.base[key] = value
			env.base[strings.ToLower(key)] = value
		}
	}
	return env
}

func (env runtimeEnv) lookup(key string) string {
	if value, ok := env.base[key]; ok && value != "" {
		return value
	}
	return env.dotEnv[key]
}

func (env runtimeEnv) sortedBase() []string {
	entries := make([]string, 0, len(env.base))
	for key, value := range env.base {
		entries = append(entries, key+"="+value)
	}
	slices.Sort(entries)
	return entries
}
