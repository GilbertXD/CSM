package pluginhost

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

// SessionAuthFiles includes the staging location of the original Codex
// adapter, whose manifest predates explicit session_auth_files.
func SessionAuthFiles(m Manifest) []string {
	if len(m.EnvironmentContract.SessionAuthFiles) == 0 && m.Name == "codex" && slices.Contains(m.EnvironmentContract.AuthStatePaths, "~/.codex/auth.json") {
		return []string{"codex/auth.json"}
	}
	return m.EnvironmentContract.SessionAuthFiles
}

// Use directory descriptors and never recurse, follow links, or remove
// unknown session state. Missing files are normal after adapter cleanup.
func clearSessionAuth(root *os.Root, files []string) error {
	if err := cepp.ValidateSessionAuthFiles(files); err != nil {
		return err
	}
	for _, path := range files {
		if err := removeAuthFile(root, path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func removeAuthFile(root *os.Root, path string) error {
	dir := root
	for _, name := range strings.Split(filepath.Dir(path), "/") {
		if name == "." {
			continue
		}
		child, err := openDir(dir, name, true)
		if err != nil {
			return err
		}
		defer child.Close()
		dir = child
	}
	name := filepath.Base(path)
	info, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("unexpected session authentication file type")
	}
	return dir.Remove(name)
}

// ClearAbandonedAuth must run under the run lock, after checking inherited
// process locks. Only files declared by the pinned plugin are eligible.
func ClearAbandonedAuth(runDir, scope string, files []string) error {
	if len(files) == 0 {
		return nil
	}
	if !fs.ValidPath(scope) || scope == "." || strings.Contains(scope, "/") {
		return errors.New("invalid session scope")
	}
	dir, err := openDir(nil, runDir, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	for _, component := range []string{"executors", scope, "sessions"} {
		dir, err = openDir(dir, component, true)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer dir.Close()
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "env-") {
			continue
		}
		session, err := openDir(dir, entry.Name(), true)
		if err != nil {
			return err
		}
		if err := errors.Join(clearSessionAuth(session, files), session.Close()); err != nil {
			return err
		}
	}
	return nil
}
