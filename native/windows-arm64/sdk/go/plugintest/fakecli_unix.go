//go:build unix

package plugintest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

func (f FakeCLI) build(dir string) (string, error) {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	var stream strings.Builder
	for _, line := range f.Lines {
		fmt.Fprintf(&stream, "printf '%%s\\n' %s\nprintf '%%s\\n' %s >&2\n", quote(line), quote(line))
	}
	script := `#!/bin/sh
set -eu
case "${1-}" in
--version) printf '%s\n' ` + quote(f.Version) + ` ;;
auth)
	case "$2" in
	none) ;;
	native_ambient) test -r "$HOME/.fake-cli/session" ;;
	auth_file) test -r "$3" ;;
	isolated_login) test -r "$3/session" ;;
	env_var) test -n "$(printenv "$3")" ;;
	*) exit 2 ;;
	esac ;;
canary) cat "$2" ;;
env) printenv "$2" ;;
stream)
` + stream.String() + `
	: ;;
slow) printf 'ready\n'; exec sleep "${2-60}" ;;
session)
	case "$2" in
	new) (umask 077; set -C; printf 'session-1\n' >"$3") ;;
	continue|recover_turn) test -s "$3" ;;
	*) exit 2 ;;
	esac
	cat "$3" ;;
*) exit 2 ;;
esac
`
	path := filepath.Join(dir, "fake-cli")
	if err := isolation.WritePrivateFile(path, []byte(script)); err != nil {
		return "", err
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return "", err
	}
	return path, nil
}
