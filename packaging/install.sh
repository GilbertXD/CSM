#!/bin/sh
# Targets a single host. No executor discovery, account access or model calls.
set -eu
umask 077
usage() {
    printf '%s\n' 'usage: ./install.sh codex|antigravity [--monitor] | dsh PROFILE' >&2
    exit 2
}
host=${1:-}
case "$host" in
    codex|antigravity)
        if [ "$#" -ne 1 ] && { [ "$#" -ne 2 ] || [ "$2" != --monitor ]; }; then usage; fi
        ;;
    dsh)
        [ "$#" -eq 2 ] || usage
        case "$2" in ""|[.-]*|*[!a-zA-Z0-9._-]*) usage ;; esac
        ;;
    *) usage ;;
esac
case "$(uname -s)/$(uname -m)" in
    Darwin/arm64) platform=darwin/arm64 ;;
    Darwin/x86_64) platform=darwin/amd64 ;;
    Linux/arm64|Linux/aarch64) platform=linux/arm64 ;;
    Linux/x86_64) platform=linux/amd64 ;;
    *) echo 'Unsupported system or CPU.' >&2; exit 1 ;;
esac
[ "$platform" = '@TARGET@' ] || { echo "Use the $platform CSM package." >&2; exit 1; }
src=$(CDPATH='' cd "$(dirname "$0")" && pwd -P)
test -x "$src/payload/bin/csm" || { echo 'Missing CSM executable. Re-extract the package.' >&2; exit 1; }
if [ "${2:-}" = --monitor ]; then
    test -r "$src/payload/monitor/start.mjs" || { echo 'This archive omits Monitor.' >&2; exit 1; }
    node -e 'if (+process.versions.node.split(".")[0] < 20) process.exit(1)' || {
        echo 'Monitor requires Node.js 20+. Omit --monitor for Skills only.' >&2; exit 1; }
fi
if [ -n "${CSM_INSTALL_DIR:-}" ]; then
    case "$CSM_INSTALL_DIR" in /*) ;; *) CSM_INSTALL_DIR="./$CSM_INSTALL_DIR" ;; esac
    mkdir "$CSM_INSTALL_DIR"
    stage=$(CDPATH='' cd "$CSM_INSTALL_DIR" && pwd -P)
else
    base="${HOME:?HOME is required}/.local/share/csm/packages"
    mkdir -p "$base"
    stage=$(mktemp -d "$base/$host-@VERSION@.XXXXXXXX")
fi
printf 'CSM package directory: %s\n' "$stage"
plugin="$stage/plugins/csm"
mkdir -p "$plugin"
cp -R "$src/payload/." "$plugin/"
case "$host" in
    codex)
        mkdir "$plugin/.codex-plugin" "$stage/.agents" "$stage/.agents/plugins"
        cp "$src/hosts/codex/marketplace.json" "$stage/.agents/plugins/"
        cp "$src/hosts/codex/plugin.json" "$plugin/.codex-plugin/"
        if [ "${2:-}" = --monitor ]; then
            node - "$plugin" <<'JS'
const fs = require("node:fs");
const root = process.argv[2];
const file = root + "/.codex-plugin/plugin.json";
const meta = JSON.parse(fs.readFileSync(file, "utf8"));
meta.mcpServers = "./.mcp.json";
fs.writeFileSync(file, JSON.stringify(meta, null, 2));
const server = {command: process.execPath, args: [root + "/monitor/start.mjs"]};
fs.writeFileSync(root + "/.mcp.json", JSON.stringify({mcpServers: {"csm-monitor": server}}, null, 2));
JS
        fi
        codex plugin marketplace add "$stage"
        codex plugin add csm@csm-local
        ;;
    antigravity)
        cp "$src/hosts/antigravity/plugin.json" "$plugin/"
        if [ "${2:-}" = --monitor ]; then
            node - "$plugin" <<'JS'
const fs = require("node:fs");
const server = {command: process.execPath, args: ["${PLUGIN_ROOT}/monitor/start.mjs"]};
fs.writeFileSync(process.argv[2] + "/mcp_config.json", JSON.stringify({mcpServers: {"csm-monitor": server}}, null, 2));
JS
        fi
        agy plugin validate "$plugin" --strict
        agy plugin install "$plugin"
        ;;
    dsh)
        cp "$src"/hosts/dsh/* "$plugin/"
        dsh plugin --profile "$2" add "$plugin"
        ;;
esac
