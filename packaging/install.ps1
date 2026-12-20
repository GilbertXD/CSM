#requires -Version 5.1
# Install one local host package. Do not discover executors or change PATH.
[CmdletBinding()]
param(
    [Parameter(Position=0)][ValidateSet('codex','antigravity','dsh')][string]$Target,
    [Parameter(Position=1)][string]$DshProfile,
    [switch]$Monitor
)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

function Invoke-HostCommand([string]$Program, [string[]]$Arguments) {
    & $Program @Arguments
    if ($LASTEXITCODE -ne 0) { throw "$Program exited with code $LASTEXITCODE." }
}

function Write-JsonFile([string]$Path, $Value) {
    [IO.File]::WriteAllText($Path, ($Value | ConvertTo-Json -Depth 10), [Text.UTF8Encoding]::new($false))
}

if (-not $Target -or ($Target -ne 'dsh' -and $PSBoundParameters.ContainsKey('DshProfile')) -or
    ($Target -eq 'dsh' -and ($Monitor -or $DshProfile -cnotmatch '\A[a-zA-Z0-9_][a-zA-Z0-9_.-]*\z'))) {
    throw 'Usage: .\install.ps1 codex|antigravity [-Monitor] or .\install.ps1 dsh PROFILE'
}
if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) { throw 'Use this package on Windows.' }
$arch = [Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
if ($arch -eq 'x64') { $arch = 'amd64' }
if ("windows/$arch" -ne '@TARGET@') { throw "Use the windows/$arch CSM package." }

$payload = Join-Path $PSScriptRoot 'payload'
$metadata = Get-Content -LiteralPath (Join-Path $payload 'csm-package.json') -Encoding UTF8 -Raw | ConvertFrom-Json
$hash = Get-FileHash -LiteralPath (Join-Path $payload 'bin/csm.exe') -Algorithm SHA256
if ($metadata.target -ne '@TARGET@' -or $metadata.version -ne '@VERSION@' -or $hash.Hash -ne $metadata.core_sha256) {
    throw 'CSM package mismatch. Verify the download and re-extract the ZIP.'
}
$Target = $Target.ToLowerInvariant()
$program = if ($Target -eq 'antigravity') { 'agy' } else { $Target }
$cli = (Get-Command -Name $program -CommandType Application -ErrorAction Stop | Select-Object -First 1).Source
if ($Monitor) {
    if (-not $metadata.monitor -or -not (Test-Path -LiteralPath (Join-Path $payload 'monitor/start.mjs') -PathType Leaf)) {
        throw 'This archive omits Monitor.'
    }
    $node = (Get-Command -Name node -CommandType Application -ErrorAction Stop | Select-Object -First 1).Source
    $version = & $node --version
    if ($LASTEXITCODE -ne 0 -or $version -notmatch '^v(\d+)\.' -or [int]$Matches[1] -lt 20) { throw 'Monitor requires Node.js 20+.' }
}

if ($env:CSM_INSTALL_DIR) {
    $stage = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($env:CSM_INSTALL_DIR)
    if (-not (Test-Path -LiteralPath (Split-Path -Parent $stage) -PathType Container)) {
        throw 'Create the parent of CSM_INSTALL_DIR first.'
    }
} else {
    $base = Join-Path $env:LOCALAPPDATA 'CSM/packages'
    [void][IO.Directory]::CreateDirectory($base)
    $stage = Join-Path $base "$Target-@VERSION@.$([guid]::NewGuid().ToString('N'))"
}
# Keep package paths out of batch expansion when a host uses an npm shim.
if ($cli -match '\.(cmd|bat)$' -and $stage -match '[&|<>^%!\r\n]') {
    throw 'Use a CSM_INSTALL_DIR without cmd.exe metacharacters for this host shim.'
}
[void](New-Item -ItemType Directory -Path $stage)
Write-Output "CSM package directory: $stage"
$plugin = Join-Path $stage 'plugins/csm'
[void][IO.Directory]::CreateDirectory((Split-Path -Parent $plugin))
Copy-Item -LiteralPath $payload -Destination $plugin -Recurse
$source = Join-Path $PSScriptRoot "hosts/$Target"
switch ($Target) {
    'codex' {
        $market = Join-Path $stage '.agents/plugins'
        $manifest = Join-Path $plugin '.codex-plugin'
        [void][IO.Directory]::CreateDirectory($market)
        [void][IO.Directory]::CreateDirectory($manifest)
        Copy-Item -LiteralPath (Join-Path $source 'marketplace.json') -Destination $market
        Copy-Item -LiteralPath (Join-Path $source 'plugin.json') -Destination $manifest
        if ($Monitor) {
            $file = Join-Path $manifest 'plugin.json'
            $meta = Get-Content -LiteralPath $file -Encoding UTF8 -Raw | ConvertFrom-Json
            $meta | Add-Member -NotePropertyName mcpServers -NotePropertyValue './.mcp.json'
            Write-JsonFile $file $meta
            $server = @{command=$node; args=@((Join-Path $plugin 'monitor/start.mjs'))}
            Write-JsonFile (Join-Path $plugin '.mcp.json') @{mcpServers=@{'csm-monitor'=$server}}
        }
        Invoke-HostCommand $cli @('plugin','marketplace','add',$stage)
        Invoke-HostCommand $cli @('plugin','add','csm@csm-local')
    }
    'antigravity' {
        Copy-Item -LiteralPath (Join-Path $source 'plugin.json') -Destination $plugin
        if ($Monitor) {
            $server = @{command=$node; args=@('${PLUGIN_ROOT}/monitor/start.mjs')}
            Write-JsonFile (Join-Path $plugin 'mcp_config.json') @{mcpServers=@{'csm-monitor'=$server}}
        }
        Invoke-HostCommand $cli @('plugin','validate',$plugin,'--strict')
        Invoke-HostCommand $cli @('plugin','install',$plugin)
    }
    'dsh' {
        Get-ChildItem -LiteralPath $source -File | Copy-Item -Destination $plugin
        Invoke-HostCommand $cli @('plugin','--profile',$DshProfile,'add',$plugin)
    }
}
