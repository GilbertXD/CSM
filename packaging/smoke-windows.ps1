# Exercise a Windows candidate with synthetic host commands and no model access.
[CmdletBinding()]
param([Parameter(Mandatory=$true)][string]$Archive)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

function Assert-Success([string]$Step) {
    if ($LASTEXITCODE -ne 0) { throw "$Step failed with code $LASTEXITCODE." }
}
function Assert-Rejected([scriptblock]$Operation) {
    try { & $Operation } catch { return }
    throw "Expected rejection: $Operation"
}
function Assert-Calls([string[]]$Expected) {
    $actual = [IO.File]::ReadAllLines($env:CSM_TEST_LOG)
    if (($actual -join "`n") -cne ($Expected -join "`n")) { throw "Expected $Expected but received $actual" }
    [IO.File]::WriteAllText($env:CSM_TEST_LOG, '')
}

$python = (Get-Command python -CommandType Application | Select-Object -First 1).Source
$node = (Get-Command node -CommandType Application | Select-Object -First 1).Source
# Python 3.13+ gives mkdtemp() an explicit private Windows ACL.
$root = & $python -c "import tempfile; import os; print(os.path.realpath(tempfile.mkdtemp(prefix='CSM test ')))"
Assert-Success 'Create temporary directory'
$original = @{}
foreach ($name in @('PATH','USERPROFILE','LOCALAPPDATA','HOME','CSM_CONFIG','CSM_PLUGINS_DIR','CSM_STATE_DIR',
    'CSM_INSTANCES_DIR','CSM_RESOURCES_DIR','CSM_INSTALL_DIR','CSM_TEST_LOG','CSM_TEST_NODE','CSM_TEST_FAIL')) {
    $original[$name] = [Environment]::GetEnvironmentVariable($name)
}
try {
    Expand-Archive -LiteralPath $Archive -DestinationPath $root
    $release = Get-ChildItem -LiteralPath $root -Directory -Filter 'csm-*-windows-*'
    $installer = Join-Path $release.FullName 'install.ps1'
    if (Test-Path -LiteralPath (Join-Path $release.FullName 'payload/bin/csm')) { throw 'Mixed payloads' }
    $env:CSM_CONFIG = Join-Path $root 'config.json'
    [IO.File]::WriteAllText($env:CSM_CONFIG, '{}')
    $env:USERPROFILE = $root
    $env:LOCALAPPDATA = Join-Path $root 'AppData/Local'
    $env:HOME = $root
    $env:CSM_STATE_DIR = Join-Path $root 'runs'
    $env:CSM_PLUGINS_DIR = Join-Path $root 'plugins'
    $env:CSM_INSTANCES_DIR = Join-Path $root 'instances'
    $env:CSM_RESOURCES_DIR = Join-Path $root 'resources'
    $env:CSM_TEST_LOG = Join-Path $root 'calls.log'
    $env:CSM_TEST_NODE = $node
    $env:CSM_TEST_FAIL = ''
    [IO.File]::WriteAllText($env:CSM_TEST_LOG, '')
    # Simulate npm command shims. Only the synthetic CLIs and Node are on PATH.
    $env:PATH = "$root;$([IO.Path]::GetDirectoryName($node))"
    $record = @'
require("node:fs").appendFileSync(process.env.CSM_TEST_LOG, process.argv.slice(2).join("|") + "\n");
if (process.env.CSM_TEST_FAIL) process.exit(42);
'@
    [IO.File]::WriteAllText((Join-Path $root 'record.cjs'), $record)
    foreach ($name in @('codex','agy','dsh')) {
        $shim = '@"%CSM_TEST_NODE%" "%~dp0record.cjs" %~n0 %*'
        [IO.File]::WriteAllText((Join-Path $root "$name.cmd"), $shim, [Text.Encoding]::ASCII)
        if ((Get-Command $name -CommandType Application | Select-Object -First 1).Source -ne (Join-Path $root "$name.cmd")) {
            throw "Refusing to run a real $name."
        }
    }

    $env:CSM_INSTALL_DIR = Join-Path $root "Test user's DSH"
    Assert-Rejected { & $installer dsh '../profile' }
    Assert-Rejected { & $installer dsh dev -Monitor }
    Assert-Rejected { & $installer dsh }
    & $installer dsh dev
    $plugin = Join-Path $env:CSM_INSTALL_DIR 'plugins/csm'
    Assert-Rejected { & $installer dsh dev }
    Assert-Calls @("dsh|plugin|--profile|dev|add|$plugin")
    $core = Join-Path $plugin 'bin/csm.exe'
    $version = & $core version | ConvertFrom-Json
    Assert-Success 'Version'
    $meta = Get-Content -LiteralPath (Join-Path $plugin 'csm-package.json') -Raw | ConvertFrom-Json
    foreach ($key in 'version','skill_protocol_version','storage_schema_version','plugin_protocol_version','graph_version') {
        if ($meta.$key -ne $version.$key) { throw "Installed Core disagrees on $key" }
    }
    foreach ($file in 'package.json','index.js','skills.json','cordis.patch.yml','sdk/go/go.sum','THIRD_PARTY_NOTICES.txt') {
        if (-not (Test-Path -LiteralPath (Join-Path $plugin $file))) { throw "Missing $file" }
    }
    $checkProvider = @'
import {strict as assert} from 'node:assert';
import {realpathSync} from 'node:fs';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';
const root = realpathSync.native(process.argv[2]);
const {apply} = await import(pathToFileURL(join(root, 'index.js')));
let provider;
apply({skills: {registerProvider(create) { provider = create(); }}});
const skills = await provider.list();
assert.deepEqual(skills.map(skill => skill.name).sort(), ['csm', 'csm-expand', 'csm-maintain']);
for (const skill of skills) {
    const loaded = await provider.get(skill);
    assert.equal(realpathSync.native(loaded.path), join(root, 'skills', skill.name, 'SKILL.md'));
    assert.ok(loaded.content.length > 0 && !loaded.content.startsWith('---'));
}
'@
    $check = Join-Path $root 'check-provider.mjs'
    [IO.File]::WriteAllText($check, $checkProvider)
    & $node $check $plugin
    Assert-Success 'Load bundled DSH skills'
    $driver = Join-Path $plugin 'skills/csm-expand/scripts/onboard.py'
    $work = Join-Path $root 'private work'
    [void][IO.Directory]::CreateDirectory($work)
    $discovery = & $python -B $driver discover example $node --work $work | ConvertFrom-Json
    Assert-Success 'Discovery using the bundled Windows executable'
    if ($discovery.state -ne 'research') { throw "Unexpected discovery result: $discovery" }
    $run = & $core run --run-id smoke --task 'Offline check' --executor fake --brief | ConvertFrom-Json
    Assert-Success 'Fake'
    if ($run.status -ne 'completed' -or $run.simulated_executors -notcontains 'fake') { throw 'Incomplete fake run' }
    $result = & $core status --run-id smoke --result task | ConvertFrom-Json
    Assert-Success 'Read result'
    if (-not $result.text) { throw 'Empty result' }

    $env:CSM_INSTALL_DIR = Join-Path $root 'Codex package'
    & $installer codex -Monitor
    Assert-Calls @("codex|plugin|marketplace|add|$env:CSM_INSTALL_DIR", 'codex|plugin|add|csm@csm-local')
    $plugin = Join-Path $env:CSM_INSTALL_DIR 'plugins/csm'
    $mcp = Get-Content -LiteralPath (Join-Path $plugin '.mcp.json') -Raw | ConvertFrom-Json
    $panel = $mcp.mcpServers.'csm-monitor'
    if ($panel.command -ne $node -or $panel.args[0] -ne (Join-Path $plugin 'monitor/start.mjs')) { throw 'Monitor path mismatch' }
    $html = & $node $panel.args[0] --snapshot smoke
    Assert-Success 'Offline monitor'
    if (($html -join '') -notmatch 'id="snapshot"') { throw 'Missing snapshot' }

    $env:CSM_INSTALL_DIR = ''
    & $installer antigravity -Monitor
    $default = Get-ChildItem -LiteralPath (Join-Path $env:LOCALAPPDATA 'CSM/packages') -Directory -Filter "antigravity-$($meta.version).*"
    if (@($default).Count -ne 1) { throw 'Expected one package under LOCALAPPDATA' }
    # Get-ChildItem can expand an 8.3 alias in TEMP. Use the installer's
    # spelling for the argv comparison and open the same directory below.
    $package = Join-Path (Join-Path $env:LOCALAPPDATA 'CSM/packages') $default.Name
    $plugin = Join-Path $package 'plugins/csm'
    Assert-Calls @("agy|plugin|validate|$plugin|--strict", "agy|plugin|install|$plugin")
    $mcp = Get-Content -LiteralPath (Join-Path $plugin 'mcp_config.json') -Raw | ConvertFrom-Json
    if ($mcp.mcpServers.'csm-monitor'.args[0] -cne '${PLUGIN_ROOT}/monitor/start.mjs') { throw 'Invalid placeholder' }
    $env:CSM_INSTALL_DIR = Join-Path $root 'Failed validation'
    $env:CSM_TEST_FAIL = '1'
    Assert-Rejected { & $installer antigravity }
    $plugin = Join-Path $env:CSM_INSTALL_DIR 'plugins/csm'
    Assert-Calls @("agy|plugin|validate|$plugin|--strict")
    $env:CSM_TEST_FAIL = ''
    $env:CSM_INSTALL_DIR = Join-Path $root 'Wrong hash'
    [IO.File]::AppendAllText((Join-Path $release.FullName 'payload/bin/csm.exe'), 'tamper')
    Assert-Rejected { & $installer codex }
    if (Test-Path -LiteralPath $env:CSM_INSTALL_DIR) { throw 'Tampered payload was staged' }
    Assert-Calls @()
    & $core version | Out-Null
    Assert-Success 'Previously installed copy after archive tampering'
    Write-Output 'Windows package checks passed.'
} finally {
    foreach ($entry in $original.GetEnumerator()) { [Environment]::SetEnvironmentVariable($entry.Key, $entry.Value) }
    Remove-Item -LiteralPath $root -Recurse -Force
}
