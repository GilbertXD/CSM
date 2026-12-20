package isolation

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

// PowerShellLiteral quotes one path for use in PowerShell source. Its
// parser recognizes typographic apostrophes as well as ASCII quotes.
func PowerShellLiteral(path string) string {
	escape := strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛")
	return "'" + escape.Replace(path) + "'"
}

// BuildMinimalEnv returns a sorted environment using a small host allowlist.
// Extra entries with invalid names or NUL values are ignored. HOME, TMPDIR,
// and PYTHONNOUSERSITE always use the explicitly supplied isolation settings.
func BuildMinimalEnv(homeDir, tmpDir string, extra map[string]string) []string {
	values := make(map[string]string, len(extra)+9)
	for _, name := range [...]string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "TZ"} {
		if value, ok := os.LookupEnv(name); ok {
			values[name] = value
		}
	}
	// Windows treats names case-insensitively. Process names in reverse
	// lexical order so an exact uppercase spelling deterministically wins.
	for _, key := range slices.Backward(slices.Sorted(maps.Keys(extra))) {
		name, value := key, extra[key]
		if !envVarName.MatchString(name) || strings.ContainsRune(value, 0) {
			continue
		}
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
			if windowsReserved(name) || name == "PATH" {
				continue
			}
		}
		values[name] = value
	}
	if runtime.GOOS == "windows" {
		for _, name := range []string{"SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT", "SYSTEMDRIVE"} {
			if value, ok := os.LookupEnv(name); ok {
				values[name] = value
			}
		}
		values["USERPROFILE"] = homeDir
		values["APPDATA"] = filepath.Join(homeDir, "AppData", "Roaming")
		values["LOCALAPPDATA"] = filepath.Join(homeDir, "AppData", "Local")
		values["TEMP"], values["TMP"] = tmpDir, tmpDir
	}
	values["HOME"] = homeDir
	values["TMPDIR"] = tmpDir
	values["PYTHONNOUSERSITE"] = "1"
	env := make([]string, 0, len(values))
	for name, value := range values {
		env = append(env, name+"="+value)
	}
	slices.Sort(env)
	return env
}

func windowsReserved(upper string) bool {
	if runtime.GOOS == "windows" {
		switch upper {
		case "USERPROFILE", "APPDATA", "LOCALAPPDATA", "HOMEDRIVE", "HOMEPATH", "TEMP", "TMP", "SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT", "SYSTEMDRIVE":
			return true
		}
	}
	return false
}

// StepTempDir creates a private 0700 temporary directory beneath an existing
// private step artifact directory. The caller owns cleanup.
func StepTempDir(stepArtifactDir string) (string, error) {
	if stepArtifactDir == "" {
		return "", errors.New("step artifact directory is required")
	}
	path, err := filepath.Abs(stepArtifactDir)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !hostfs.PrivateDir(path, info) {
		return "", errors.New("step artifact directory must be a private 0700 directory")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return "", err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, opened) || !hostfs.PrivateDir(path, opened) {
		return "", errors.New("step artifact directory changed while opening")
	}
	name := "tmp-" + rand.Text()
	if err := root.Mkdir(name, 0o700); err != nil {
		return "", err
	}
	child, err := root.Lstat(name)
	if err != nil || !hostfs.PrivateDir(filepath.Join(path, name), child) {
		if err == nil {
			err = errors.New("step temporary directory must be a private 0700 directory")
		}
		return "", errors.Join(err, root.Remove(name))
	}
	return filepath.Join(path, name), nil
}

// WritePrivateFile creates a new 0600 file. An existing destination is rejected.
func WritePrivateFile(path string, content []byte) error {
	file, err := hostfs.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err = file.Chmod(0o600); err == nil {
		_, err = file.Write(content)
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

// PathOverlaps reports whether either path contains or identifies the other,
// considering both their lexical paths and their resolved filesystem paths.
// A missing tail is allowed, but an unresolved symlink is an error.
func PathOverlaps(a, b string) (bool, error) {
	left, err := resolveOverlapPath(a)
	if err != nil {
		return false, err
	}
	right, err := resolveOverlapPath(b)
	if err != nil {
		return false, err
	}
	return left.overlaps(right), nil
}

// ValidateNonOverlappingDirs requires pairwise disjoint directory paths.
// Directories may be absent when planning an isolated layout.
func ValidateNonOverlappingDirs(dirs ...string) error {
	paths := make([]overlapPath, 0, len(dirs))
	for _, dir := range dirs {
		current, err := resolveOverlapPath(dir)
		if err != nil {
			return err
		}
		info, err := os.Stat(current.resolved)
		if err == nil && !info.IsDir() {
			return fmt.Errorf("%q must be a directory", dir)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		for _, path := range paths {
			if current.overlaps(path) {
				return fmt.Errorf("directory %q overlaps %q", dir, path.absolute)
			}
		}
		paths = append(paths, current)
	}
	return nil
}

type overlapPath struct {
	absolute string
	resolved string
}

func resolveOverlapPath(path string) (overlapPath, error) {
	if path == "" {
		return overlapPath{}, errors.New("path is required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return overlapPath{}, err
	}
	resolved, err := ResolvePath(absolute)
	if err != nil {
		return overlapPath{}, err
	}
	return overlapPath{absolute: absolute, resolved: resolved}, nil
}

func (p overlapPath) overlaps(other overlapPath) bool {
	return pathsOverlap(p.absolute, other.absolute) || pathsOverlap(p.resolved, other.resolved)
}
