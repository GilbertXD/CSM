package plugintest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// FakeCLI builds a deterministic POSIX shell fixture. Its subcommands are
// --version, auth (none, native_ambient, auth_file, env_var, isolated_login),
// canary, env, stream, slow and session (new, continue, recover_turn).
// Auth expects a file path for file/home modes and a variable name for env_var.
// Session expects a state path. Stream writes lines to both output streams.
type FakeCLI struct {
	Version string
	Lines   []string
}

func (f FakeCLI) Build(dir string) (string, error) {
	if f.Version == "" {
		f.Version = "1.0.0"
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	if strings.ContainsRune(f.Version, 0) {
		return "", errors.New("invalid fixture version")
	}
	var stream strings.Builder
	for _, line := range f.Lines {
		if strings.ContainsRune(line, 0) {
			return "", errors.New("invalid fixture output")
		}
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
