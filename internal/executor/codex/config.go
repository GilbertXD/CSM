// Package codex adapts Codex CLI to the shared executor contract.
package codex

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const Name = "codex"

const desktopBinary = "/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex"

const defaultPreflightTimeout = 15 * time.Second

type ProxyConfig = executor.ProxyConfig

type Config struct {
	BinaryPath                    string
	InstanceName                  string
	AuthSource                    string
	AuthEnvVar                    string
	RefreshAuth                   bool
	Proxy                         ProxyConfig
	PreflightEnabled              *bool // Defaults to true.
	PreflightTimeout              time.Duration
	PreflightTargetURL            string
	AllowProjectDocs              *bool // Defaults to true.
	CopyModelsCache               *bool // Defaults to true.
	ExtraWritableDirs             []string
	PostTurnGrace                 time.Duration
	MaxConsecutiveTransportErrors int
	SkipGitRepoCheck              *bool // Defaults to true.
	PreflightDialer               func(context.Context, string, string) (net.Conn, error)
	preflightRootCAs              *x509.CertPool
}

func enabled(setting *bool) bool { return setting == nil || *setting }

// configDocument is the non-secret, persistable subset of Config. Optional
// fields preserve the distinction between an override and an inherited value.
type configDocument struct {
	InstanceName       string        `json:"instance_name,omitempty"`
	BinaryPath         *string       `json:"binary_path,omitempty"`
	AuthSource         *string       `json:"auth_source,omitempty"` // Legacy auth source path.
	Proxy              proxyDocument `json:"proxy,omitzero"`
	PreflightEnabled   *bool         `json:"preflight_enabled,omitempty"`
	PreflightTimeoutMs *int64        `json:"preflight_timeout_ms,omitempty"`
	AllowProjectDocs   *bool         `json:"allow_project_docs,omitempty"`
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

func (doc configDocument) validate() error {
	if doc.InstanceName != "" && !registry.ValidName(doc.InstanceName) {
		return errors.New("invalid Codex executor instance name")
	}
	if doc.PreflightTimeoutMs != nil && (*doc.PreflightTimeoutMs <= 0 || *doc.PreflightTimeoutMs > math.MaxInt64/int64(time.Millisecond)) {
		return errors.New("Codex preflight timeout must be positive and representable as a duration")
	}
	if err := (registry.AuthSelector{AuthSource: configString(doc.AuthSource)}).Validate(); err != nil {
		return err
	}
	if path := configString(doc.BinaryPath); strings.ContainsAny(path, "\x00\r\n") || strings.Contains(path, "://") {
		return errors.New("Codex binary must be a local file path")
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
	if doc.PreflightEnabled == nil {
		doc.PreflightEnabled = new(true)
	}
	if doc.PreflightTimeoutMs == nil {
		doc.PreflightTimeoutMs = new(defaultPreflightTimeout.Milliseconds())
	}
	if doc.AllowProjectDocs == nil {
		doc.AllowProjectDocs = new(true)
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
		BinaryPath: configString(doc.BinaryPath), InstanceName: doc.InstanceName, AuthSource: authSource, AuthEnvVar: opts.Auth.EnvVar,
		Proxy: doc.Proxy.runtime(), PreflightEnabled: doc.PreflightEnabled,
		PreflightTimeout: time.Duration(*doc.PreflightTimeoutMs) * time.Millisecond, AllowProjectDocs: doc.AllowProjectDocs,
	}
	return cfg, cfg.validate()
}

func (cfg Config) validate() error {
	if err := cfg.Proxy.Validate(); err != nil {
		return err
	}
	if cfg.PreflightTimeout < 0 || cfg.PostTurnGrace < 0 || cfg.MaxConsecutiveTransportErrors < 0 {
		return errors.New("Codex timeouts and transport error threshold must be non-negative")
	}
	if cfg.InstanceName != "" && !sessionIDPattern.MatchString(cfg.InstanceName) {
		return errors.New("invalid Codex executor instance name")
	}
	return (registry.AuthSelector{EnvVar: cfg.AuthEnvVar, AuthSource: cfg.AuthSource}).Validate()
}

// ResolveBinary resolves an executable Codex CLI to an absolute path.
func ResolveBinary(path string) (string, error) {
	var err error
	if path == "" {
		path, err = exec.LookPath(Name)
		if err == nil {
			path, err = filepath.Abs(path)
		}
		if err != nil && runtime.GOOS == "darwin" {
			path = desktopBinary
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
		Message: "Codex CLI executable unavailable. Install codex on PATH or set --codex-bin to an executable file.",
	}
}

type runtimeEnv struct {
	base       map[string]string
	authKey    string
	apiKeyAuth bool
}

func (cfg Config) authEnvVar() string {
	if cfg.AuthEnvVar != "" {
		return cfg.AuthEnvVar
	}
	return "OPENAI_API_KEY"
}

func (cfg Config) resolveEnv(policy executor.Policy) runtimeEnv {
	env := runtimeEnv{base: make(map[string]string)}
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR", "OPENAI_BASE_URL"} {
		if value, ok := os.LookupEnv(key); ok {
			env.base[key] = value
		}
		if value, ok := policy.Env[key]; ok {
			env.base[key] = value
		}
	}

	authVar := cfg.authEnvVar()
	key := os.Getenv(authVar)
	if value, ok := policy.Env[authVar]; ok {
		key = value
	}
	if key != "" {
		env.authKey, env.apiKeyAuth = key, true
		env.base["OPENAI_API_KEY"] = key
		env.base["CODEX_API_KEY"] = key
	}

	if !env.apiKeyAuth {
		if data, err := readAuth(cfg.authSource()); err == nil {
			var auth struct {
				Mode   string `json:"auth_mode"`
				APIKey string `json:"OPENAI_API_KEY"`
			}
			if json.Unmarshal(data, &auth) == nil {
				env.apiKeyAuth = auth.Mode == "apikey" || (auth.Mode == "" && auth.APIKey != "")
			}
		}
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
