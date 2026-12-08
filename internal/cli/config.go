package cli

import (
	"errors"
	"flag"
	"fmt"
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

type runtimeFlags struct {
	config, model, effort, binary, auth, httpProxy, httpsProxy, allProxy, noProxy string
	preflight, disableDocs                                                        bool
	preflightTimeout                                                              time.Duration
}

func bindRuntimeFlags(flags *flag.FlagSet) *runtimeFlags {
	values := new(runtimeFlags)
	flags.StringVar(&values.config, "config", "", "non-sensitive CSM JSON configuration file")
	flags.StringVar(&values.model, "builder-model", "", "Builder model override")
	flags.StringVar(&values.effort, "builder-effort", "", "Builder reasoning effort override")
	flags.StringVar(&values.binary, "codex-bin", "", "Codex CLI executable")
	flags.StringVar(&values.auth, "codex-auth-source", "", "source path for the private auth.json copy")
	flags.StringVar(&values.httpProxy, "codex-http-proxy", "", "Codex HTTP proxy URL")
	flags.StringVar(&values.httpsProxy, "codex-https-proxy", "", "Codex HTTPS proxy URL")
	flags.StringVar(&values.allProxy, "codex-all-proxy", "", "Codex fallback proxy URL")
	flags.StringVar(&values.noProxy, "codex-no-proxy", "", "Codex proxy bypass list")
	flags.BoolVar(&values.preflight, "codex-preflight", true, "check upstream connectivity before launching Codex")
	flags.DurationVar(&values.preflightTimeout, "codex-preflight-timeout", 15*time.Second, "Codex preflight timeout")
	flags.BoolVar(&values.disableDocs, "codex-disable-project-docs", false, "disable Codex project AGENTS.md loading")
	return values
}

func (values *runtimeFlags) resolve(flags *flag.FlagSet) (runtimeConfig, error) {
	cfg := runtimeConfig{Codex: workflow.ExecutorRuntimeConfig{
		InstanceName: codex.Name, PreflightEnabled: true, PreflightTimeoutMs: 15000, AllowProjectDocs: true,
	}}
	path := values.config
	explicit := flagWasSet(flags, "config")
	if explicit && path == "" {
		return cfg, errors.New("--config must name a file")
	}
	if path == "" {
		path = os.Getenv("CSM_CONFIG")
		explicit = path != ""
	}
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, ".csm", "config.json")
		}
	}
	if path != "" {
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			if decodeObject(data, &cfg) != nil {
				return cfg, errors.New("invalid CSM configuration JSON")
			}
			if err := cfg.Codex.Validate(); err != nil {
				return cfg, fmt.Errorf("invalid CSM configuration: %w", err)
			}
		case explicit || !errors.Is(err, os.ErrNotExist):
			return cfg, fmt.Errorf("read CSM configuration: %w", err)
		}
	}
	for _, override := range []struct {
		flag, value string
		target      *string
	}{
		{"builder-model", values.model, &cfg.BuilderModel}, {"builder-effort", values.effort, &cfg.BuilderEffort},
		{"codex-bin", values.binary, &cfg.Codex.BinaryPath}, {"codex-auth-source", values.auth, &cfg.Codex.AuthSource},
		{"codex-http-proxy", values.httpProxy, &cfg.Codex.Proxy.HTTPProxy},
		{"codex-https-proxy", values.httpsProxy, &cfg.Codex.Proxy.HTTPSProxy},
		{"codex-all-proxy", values.allProxy, &cfg.Codex.Proxy.ALLProxy},
		{"codex-no-proxy", values.noProxy, &cfg.Codex.Proxy.NOProxy},
	} {
		if flagWasSet(flags, override.flag) {
			*override.target = override.value
		}
	}
	if flagWasSet(flags, "codex-preflight") {
		cfg.Codex.PreflightEnabled = values.preflight
	}
	if flagWasSet(flags, "codex-disable-project-docs") {
		cfg.Codex.AllowProjectDocs = !values.disableDocs
	}
	if flagWasSet(flags, "codex-preflight-timeout") {
		if values.preflightTimeout <= 0 {
			return cfg, errors.New("Codex preflight timeout must be positive")
		}
		cfg.Codex.PreflightTimeoutMs = max(1, values.preflightTimeout.Milliseconds())
	}
	if cfg.Codex.PreflightTimeoutMs == 0 {
		cfg.Codex.PreflightTimeoutMs = 15000
	}
	if cfg.Codex.InstanceName == "" {
		cfg.Codex.InstanceName = codex.Name
	}
	if cfg.Codex.AuthSource != "" {
		absolute, err := filepath.Abs(cfg.Codex.AuthSource)
		if err != nil {
			return cfg, fmt.Errorf("resolve Codex auth source: %w", err)
		}
		cfg.Codex.AuthSource = absolute
	}
	return cfg, cfg.Codex.Validate()
}
