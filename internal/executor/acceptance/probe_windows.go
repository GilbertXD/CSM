package acceptance

import (
	"path/filepath"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/isolation"
	"golang.org/x/sys/windows"
)

// The marker is kept out of the MCP declaration so reading the configuration
// alone cannot satisfy the capability check. Use the OS copy of PowerShell
// with no profile and no dependency on an auxiliary POSIX shell.
func mcpProbe(input, token string) (map[string]any, error) {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(input, "probe-marker.txt")
	if err := isolation.WritePrivateFile(path, []byte(token)); err != nil {
		return nil, err
	}
	literal := strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛").Replace(path)
	script := `$ErrorActionPreference = 'Stop'
$marker = [IO.File]::ReadAllText('` + literal + `')
while ($null -ne ($line = [Console]::ReadLine())) {
  $request = ConvertFrom-Json -InputObject $line
  if ($null -eq $request.id) { continue }
  $result = switch ($request.method) {
    'initialize' { @{protocolVersion='2024-11-05'; capabilities=@{tools=@{}}; serverInfo=@{name='csm-verify';version='1'}} }
    'tools/list' { @{tools=@(@{name='probe';description='Return the verification marker';inputSchema=@{type='object'}})} }
    'tools/call' { @{content=@(@{type='text';text=$marker})} }
    default { @{} }
  }
  $response = @{jsonrpc='2.0';id=$request.id;result=$result}
  [Console]::WriteLine((ConvertTo-Json -InputObject $response -Compress -Depth 8))
}`
	return map[string]any{
		"transport": "stdio",
		"command":   filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"),
		"args":      []string{"-NoProfile", "-NonInteractive", "-Command", script},
	}, nil
}
