#!/bin/sh
# Stage only the manifest and shared skill files. Keep the marketplace for reloads.
set -eu
umask 077
if [ "$#" -ne 1 ]; then
    echo "usage: $0 NEW_MARKETPLACE_DIRECTORY" >&2
    exit 2
fi
here=$(CDPATH='' cd "$(dirname "$0")" && pwd)
command -v csm >/dev/null
command -v codex >/dev/null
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
codex plugin marketplace add "$market"
codex plugin add csm@csm-local
codex plugin list --marketplace csm-local
