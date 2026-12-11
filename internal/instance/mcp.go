package instance

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
	"github.com/GilbertXD/CSM/sdk/go/resources"
)

const (
	mcpFileName      = "mcp.json"
	mcpSchemaVersion = resources.MCPSchemaVersion
)

type MCPConfig = resources.MCPConfig
type MCPServer = resources.MCPServer

func DecodeMCP(data []byte) (MCPConfig, error) { return resources.DecodeMCP(data) }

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
