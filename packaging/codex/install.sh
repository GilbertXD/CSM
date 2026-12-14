#!/bin/sh
# Stage only the manifest and shared skill files. Keep the marketplace for reloads.
set -eu
umask 077
if [ "$#" -ne 1 ] && { [ "$#" -ne 2 ] || [ "$2" != "--monitor" ]; }; then
    echo "usage: $0 NEW_MARKETPLACE_DIRECTORY [--monitor]" >&2
    exit 2
fi
here=$(CDPATH='' cd "$(dirname "$0")" && pwd)
command -v csm >/dev/null
command -v codex >/dev/null
if [ "$#" -eq 2 ]; then
    command -v node >/dev/null
    monitor="$here/../../monitor"
    (cd "$monitor" && node build.mjs)
fi
mkdir "$1"
market=$(CDPATH='' cd "$1" && pwd)
plugin="$market/plugins/csm"
mkdir -p "$market/.agents/plugins" "$plugin/.codex-plugin"
cp "$here/marketplace.json" "$market/.agents/plugins/"
cp "$here/plugin.json" "$plugin/.codex-plugin/"
for name in csm csm-expand csm-maintain; do
    mkdir -p "$plugin/skills/$name"
    cp "$here/../../skills/$name/SKILL.md" "$plugin/skills/$name/"
    if [ -d "$here/../../skills/$name/references" ]; then
        mkdir "$plugin/skills/$name/references"
        cp "$here/../../skills/$name/references/"*.md "$plugin/skills/$name/references/"
    fi
done
mkdir "$plugin/skills/csm/scripts"
cp "$here/../../skills/csm/scripts/estimate.py" "$plugin/skills/csm/scripts/"
mkdir "$plugin/skills/csm-expand/scripts"
cp "$here/../../skills/csm-expand/scripts/onboard.py" "$plugin/skills/csm-expand/scripts/"
if [ "$#" -eq 2 ]; then
    mkdir -p "$plugin/monitor/dist"
    cp "$monitor"/dist/server.mjs "$monitor"/dist/monitor.html "$plugin/monitor/dist/"
    cp "$monitor/mcp_config.json" "$plugin/.mcp.json"
    node - "$plugin/.codex-plugin/plugin.json" "$plugin" "$(command -v csm)" <<'JS'
const fs = require("node:fs");
const file = process.argv[2];
const manifest = JSON.parse(fs.readFileSync(file, "utf8"));
manifest.mcpServers = "./.mcp.json";
fs.writeFileSync(file, JSON.stringify(manifest, null, 2));
// Codex passes stdio arguments literally. Antigravity expands PLUGIN_ROOT.
const root = process.argv[3];
const config = JSON.parse(fs.readFileSync(root + "/.mcp.json", "utf8"));
const server = config.mcpServers["csm-monitor"];
server.command = process.execPath;
server.args = [root + "/monitor/dist/server.mjs"];
// Desktop PATH may differ from the shell. Follow upgrades at this CLI path.
server.env = {CSM_MONITOR_CLI: require("node:path").resolve(process.argv[4])};
fs.writeFileSync(root + "/.mcp.json", JSON.stringify(config, null, 2));
JS
fi
codex plugin marketplace add "$market"
codex plugin add csm@csm-local
codex plugin list --marketplace csm-local
