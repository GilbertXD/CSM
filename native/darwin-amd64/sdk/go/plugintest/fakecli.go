package plugintest

import (
	"errors"
	"strings"
)

// FakeCLI builds a deterministic test fixture. On Windows it builds a native
// program with the local Go compiler. On Unix it writes a POSIX shell script.
// Its subcommands are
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
	if strings.ContainsRune(f.Version, 0) {
		return "", errors.New("invalid fixture version")
	}
	for _, line := range f.Lines {
		if strings.ContainsRune(line, 0) {
			return "", errors.New("invalid fixture output")
		}
	}
	return f.build(dir)
}
