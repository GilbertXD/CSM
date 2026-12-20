// Package resources verifies and stages CEPP managed resource snapshots.
package resources

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// MCPSchemaVersion is the managed MCP declaration version.
const MCPSchemaVersion = 1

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
	if err := cepp.DecodeObject(data, &cfg); err != nil {
		return MCPConfig{}, errors.New("invalid mcp.json schema or unknown field")
	}
	if cfg.SchemaVersion != MCPSchemaVersion || cfg.Servers == nil {
		return MCPConfig{}, errors.New("mcp.json requires schema version 1 and an object of servers")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Servers)) {
		if !serverName.MatchString(name) {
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

var serverName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// DecodeMCPFile reads a digest-pinned MCP declaration.
func DecodeMCPFile(path, expectedSHA256 string) (MCPConfig, error) {
	data, err := VerifyFile(path, expectedSHA256)
	if err != nil {
		return MCPConfig{}, err
	}
	return DecodeMCP(data)
}
