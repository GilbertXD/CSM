//go:build unix

package acceptance

import (
	"os"
	"path/filepath"
)

func mcpProbe(input, token string) (map[string]any, error) {
	script := filepath.Join(input, "mcp.sh")
	if err := os.WriteFile(script, []byte(mcpProbeScript(token)), 0o700); err != nil {
		return nil, err
	}
	return map[string]any{"transport": "stdio", "command": script}, nil
}

// The stdio fixture exposes one read-only MCP tool and uses no network services.
func mcpProbeScript(token string) string {
	return `#!/bin/sh
emit() { printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$id" "$1"; }
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -En 's/.*"id"[[:space:]]*:[[:space:]]*("[^"]*"|[0-9]+).*/\1/p')
  [ -n "$id" ] || continue
  case "$line" in
    *'"initialize"'*) emit '{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"csm-verify","version":"1"}}' ;;
    *'"tools/list"'*) emit '{"tools":[{"name":"probe","description":"Return the verification marker","inputSchema":{"type":"object"}}]}' ;;
    *'"tools/call"'*) emit '{"content":[{"type":"text","text":"` + token + `"}]}' ;;
    *) emit '{}' ;;
  esac
done
`
}
