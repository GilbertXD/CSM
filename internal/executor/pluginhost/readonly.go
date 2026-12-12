package pluginhost

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// This restriction applies to the CEPP entry and descendants, including
// control calls made before verification. It is not a workspace sandbox.
func pluginCommand(path string, protected []string) (*exec.Cmd, error) {
	if runtime.GOOS != "darwin" {
		for _, decl := range protected {
			if decl == "~/.codex" || strings.HasPrefix(decl, "~/.codex/") {
				return nil, errors.New("this platform lacks the required read-only Codex home enforcement")
			}
		}
		return exec.Command(path), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	account, err := user.Current()
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, dir := range []string{home, account.HomeDir} {
		if !filepath.IsAbs(dir) {
			return nil, errors.New("cannot secure a relative home directory")
		}
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, err
		}
		base := filepath.Join(real, ".codex")
		if slices.Contains(paths, base) {
			continue
		}
		paths = append(paths, base)
		if target, err := filepath.EvalSymlinks(base); err == nil {
			if target != base {
				paths = append(paths, target)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		} else if _, err := os.Lstat(base); !errors.Is(err, fs.ErrNotExist) {
			return nil, errors.New("cannot resolve Codex home")
		}
	}
	var args []string
	profile := "(version 1)(allow default)"
	for i, path := range paths {
		key := fmt.Sprintf("CSM_PROTECTED_%d", i)
		args = append(args, "-D", key+"="+path)
		profile += `(deny file-write* (subpath (param "` + key + `")))`
	}
	return exec.Command("/usr/bin/sandbox-exec", append(args, "-p", profile, path)...), nil
}

// CheckSandboxComposition checks whether the required OS restrictions can coexist.
// Codex's workspace-write and read-only command sandboxes also use
// Seatbelt. Probe composition with a harmless command before spending
// quota. Neither silently drop the outer guard nor disable the native one.
func (record PluginRecord) CheckSandboxComposition() error {
	m := record.Manifest
	if runtime.GOOS != "darwin" || m.Simulated || !m.SecurityDefaults.NativeSandboxEnforced || !slices.Contains(m.EnvironmentContract.ConfigRedirectEnvVars, "CODEX_HOME") {
		return nil
	}
	cmd, err := pluginCommand("/usr/bin/sandbox-exec", m.EnvironmentContract.ProtectedHostPaths)
	if err != nil {
		return err
	}
	cmd.Args = append(cmd.Args, "-p", "(version 1)(allow default)", "/usr/bin/true")
	cmd.Env = minimalEnv("")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("macOS cannot start the native Codex command sandbox inside the read-only home guard (%w). No model request was sent", err)
	}
	return nil
}
