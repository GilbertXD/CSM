#!/bin/sh
# Developer shortcut. The portable installer remains the single host registration path.
set -eu
umask 077
if [ -z "${1:-}" ] || [ "$#" -gt 2 ] || { [ "$#" -eq 2 ] && [ "$2" != "--monitor" ]; }; then
    echo "usage: $0 NEW_MARKETPLACE_DIRECTORY [--monitor]" >&2
    exit 2
fi
here=$(CDPATH='' cd "$(dirname "$0")"/.. && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export CSM_INSTALL_DIR="$1"
shift
if [ "$#" -eq 0 ]; then
    python3 "$here/build.py" --out "$tmp" --no-monitor
else
    python3 "$here/build.py" --out "$tmp"
fi
tar -xzf "$tmp"/csm-*.tar.gz -C "$tmp"
"$tmp"/csm-*/install.sh codex "$@"
