package instance

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor/isolation"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const (
	mcpFileName      = "mcp.json"
	mcpSchemaVersion = 1
)

type MCPConfig struct {
	SchemaVersion int                  `json:"schema_version"`
	Servers       map[string]MCPServer `json:"servers"`
}

type MCPServer struct {
	Transport string   `json:"transport"`
	Command   string   `json:"command,omitempty"`
	Args      []string `json:"args,omitempty"`
	URL       string   `json:"url,omitempty"`
	EnvVars   []string `json:"env_vars,omitempty"`
}

func DecodeMCP(data []byte) (MCPConfig, error) {
	var cfg MCPConfig
	if err := registry.DecodeConfig(data, &cfg); err != nil {
		return MCPConfig{}, errors.New("invalid mcp.json schema or unknown field")
	}
	if cfg.SchemaVersion != mcpSchemaVersion || cfg.Servers == nil {
		return MCPConfig{}, errors.New("mcp.json requires schema version 1 and an object of servers")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Servers)) {
		if !registry.ValidName(name) {
			return MCPConfig{}, errors.New("invalid MCP server name")
		}
		if err := cfg.Servers[name].validate(); err != nil {
			return MCPConfig{}, fmt.Errorf("MCP server %q: %w", name, err)
		}
	}
	return cfg, nil
}

func (server MCPServer) validate() error {
	switch server.Transport {
	case "stdio":
		if strings.TrimSpace(server.Command) == "" || strings.ContainsAny(server.Command, "\x00\r\n") || server.URL != "" {
			return errors.New("stdio transport requires a command and accepts no URL")
		}
		if credentialArgument(server.Command) {
			return errors.New("stdio command must exclude credentials and environment assignments")
		}
		for _, arg := range server.Args {
			if strings.ContainsRune(arg, 0) || credentialArgument(arg) {
				return errors.New("stdio arguments must exclude credential options and environment assignments")
			}
		}
	case "http":
		if server.Command != "" || len(server.Args) != 0 {
			return errors.New("http transport accepts no command or arguments")
		}
		u, err := url.Parse(server.URL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return errors.New("http transport requires an HTTP(S) URL")
		}
		if urlCredentials(u) || u.Fragment != "" {
			return errors.New("HTTP URL must exclude credentials and fragments")
		}
	default:
		return errors.New("transport must be stdio or http")
	}
	seen := make(map[string]bool, len(server.EnvVars))
	for _, name := range server.EnvVars {
		if name == "" || isolation.ValidateEnvVarName(name) != nil || seen[name] {
			return errors.New("env_vars must contain distinct environment variable names")
		}
		seen[name] = true
	}
	return nil
}

func credentialKey(key string) bool {
	key = strings.ToLower(strings.TrimLeft(strings.TrimSpace(key), "-"))
	key = strings.ReplaceAll(strings.ReplaceAll(key, "-", ""), "_", "")
	switch key {
	case "apikey", "token", "accesstoken", "refreshtoken", "authtoken", "bearertoken", "password", "passwd",
		"secret", "clientsecret", "credential", "credentials", "authorization", "proxyauthorization", "header", "headers":
		return true
	default:
		return false
	}
}

func urlCredentials(u *url.URL) bool {
	if u.User != nil {
		return true
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return true
	}
	for key := range query {
		if credentialKey(key) {
			return true
		}
	}
	return false
}

func credentialArgument(arg string) bool {
	key, value, assignment := strings.Cut(arg, "=")
	if strings.HasPrefix(key, "-") {
		if credentialKey(key) || key == "-H" || key == "-u" || key == "--env" {
			return true
		}
	} else if assignment && key != "" && isolation.ValidateEnvVarName(key) == nil {
		return true
	}
	if !assignment || !strings.HasPrefix(key, "-") {
		value = arg
	}
	if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		return err != nil || urlCredentials(u) || u.Fragment != ""
	}
	return false
}

type mcpDeclaration struct {
	config MCPConfig
	raw    []byte
	names  []string
}

func readMCP(root *os.Root, name string, private bool) (mcpDeclaration, error) {
	data, err := readJSONFile(root, name, private)
	if err != nil {
		return mcpDeclaration{}, err
	}
	cfg, err := DecodeMCP(data)
	if err != nil {
		return mcpDeclaration{}, err
	}
	return mcpDeclaration{config: cfg, raw: data, names: slices.Sorted(maps.Keys(cfg.Servers))}, nil
}

func optionalMCP(root *os.Root) (mcpDeclaration, error) {
	decl, err := readMCP(root, mcpFileName, true)
	if errors.Is(err, os.ErrNotExist) {
		return mcpDeclaration{}, nil
	}
	return decl, err
}

func (decl mcpDeclaration) digest() string {
	if decl.raw == nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(decl.raw))
}

func validateMCPEnvironment(decl mcpDeclaration, env registry.EnvironmentContract, auth registry.AuthSelector) error {
	reserved := append(slices.Clone(env.ConfigRedirectEnvVars), auth.EnvVar)
	for _, name := range decl.names {
		for _, key := range decl.config.Servers[name].EnvVars {
			if err := isolation.ValidateEnvVar(key, reserved...); err != nil {
				return fmt.Errorf("MCP server %q: %w", name, err)
			}
		}
	}
	return nil
}
