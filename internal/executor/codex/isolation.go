package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/GilbertXD/CSM/internal/executor"
)

type runFiles struct {
	tmp, schema, output string
}

func (cfg Config) authSource() string {
	if cfg.AuthSource != "" {
		return cfg.AuthSource
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".codex", "auth.json")
	}
	return ""
}

func (cfg Config) prepare(req executor.ExecuteRequest, env *runtimeEnv) (runFiles, executor.Redactor, error) {
	var files runFiles
	var redactor executor.Redactor
	dirs := req.Dirs
	if dirs.InstanceConfigDir == "" || dirs.SessionDataDir == "" {
		return files, redactor, errors.New("Codex requires separate instance configuration and session directories")
	}
	if err := executor.ValidateExecutionDirs(req.Workspace, dirs); err != nil {
		return files, redactor, err
	}

	home, homeErr := os.UserHomeDir()
	desktop := ""
	if homeErr == nil {
		desktop = filepath.Join(home, ".codex")
		for _, dir := range []string{dirs.InstanceConfigDir, dirs.SessionDataDir, dirs.StepArtifactDir} {
			if directoryWithin(desktop, dir) {
				return files, redactor, errors.New("Codex execution directories must be outside the host .codex directory")
			}
		}
	}
	for _, dir := range []string{dirs.InstanceConfigDir, dirs.SessionDataDir, dirs.StepArtifactDir} {
		if err := privateDirectory(dir); err != nil {
			return files, redactor, err
		}
	}

	authDest := filepath.Join(dirs.SessionDataDir, "auth.json")
	authExists, err := privateFileExists(authDest, true)
	if err != nil {
		return files, redactor, err
	}
	if !authExists && env.authKey == "" && cfg.authSource() == "" {
		return files, redactor, errors.New("Codex authentication requires an API key or an auth source file")
	}
	authSource := cfg.AuthSource
	if authSource == "" && env.authKey == "" {
		authSource = cfg.authSource()
	}
	if authSource != "" && (!authExists || cfg.RefreshAuth) {
		if err := copyPrivate(authSource, authDest, false); err != nil {
			return files, redactor, fmt.Errorf("prepare isolated Codex auth.json: %w", err)
		}
	}
	secrets := maps.Clone(env.base)
	secrets["CSM_AUTH_VALUE"] = env.authKey
	if data, err := readAuth(authDest); err == nil {
		var auth struct {
			APIKey string            `json:"OPENAI_API_KEY"`
			Tokens map[string]string `json:"tokens"`
		}
		_ = json.Unmarshal(data, &auth)
		secrets["CSM_AUTH_API_KEY"] = auth.APIKey
		for name, value := range auth.Tokens {
			secrets["CSM_AUTH_FILE_"+name] = value
		}
	}
	redactor = executor.NewRedactor(secrets)

	// Codex may create this non-secret cache with 0644 permissions.
	cacheDest := filepath.Join(dirs.SessionDataDir, "models_cache.json")
	cacheExists, err := privateFileExists(cacheDest, false)
	if err != nil {
		return files, redactor, fmt.Errorf("prepare isolated Codex models cache: %w", err)
	}
	if !cacheExists && enabled(cfg.CopyModelsCache) && desktop != "" {
		if err := copyPrivate(filepath.Join(desktop, "models_cache.json"), cacheDest, true); err != nil {
			return files, redactor, fmt.Errorf("prepare isolated Codex models cache: %w", err)
		}
	}

	files = runFiles{
		tmp: filepath.Join(dirs.StepArtifactDir, "tmp"), schema: filepath.Join(dirs.StepArtifactDir, "schema.json"),
		output: filepath.Join(dirs.StepArtifactDir, "output.json"),
	}
	if err := privateDirectory(files.tmp); err != nil {
		return files, redactor, err
	}
	if err := atomicPrivateFile(filepath.Join(dirs.InstanceConfigDir, "output.schema.json"), []byte(outputSchema)); err != nil {
		return files, redactor, err
	}
	if err := newPrivateFile(files.schema, []byte(outputSchema)); err != nil {
		return files, redactor, err
	}
	if err := newPrivateFile(files.output, nil); err != nil {
		return files, redactor, err
	}
	env.base["CODEX_HOME"], env.base["HOME"], env.base["TMPDIR"] = dirs.SessionDataDir, dirs.SessionDataDir, files.tmp
	return files, redactor, nil
}

func newPrivateFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Close())
}

func privateDirectory(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%s must be a private 0700 directory", path)
	}
	return nil
}

func readAuth(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxOutputBytes {
		return nil, errors.New("authentication source must be a regular JSON file")
	}
	return os.ReadFile(path)
}

func resolvedDirectoryPath(path string) string {
	for current := path; ; current = filepath.Dir(current) {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			suffix, err := filepath.Rel(current, path)
			if err == nil {
				return filepath.Join(resolved, suffix)
			}
			return path
		}
		if current == filepath.Dir(current) {
			return path
		}
	}
}

func directoryWithin(parent, path string) bool {
	parent, path = resolvedDirectoryPath(parent), resolvedDirectoryPath(path)
	rel, err := filepath.Rel(parent, path)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	parentInfo, err := os.Stat(parent)
	if err != nil {
		return false
	}
	for current := path; ; current = filepath.Dir(current) {
		if info, err := os.Stat(current); err == nil && os.SameFile(info, parentInfo) {
			return true
		}
		if current == filepath.Dir(current) {
			return false
		}
	}
}

func privateFileExists(path string, requirePrivateMode bool) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || stat.Nlink != 1 {
		return false, fmt.Errorf("%s must be a regular file without symlinks or hard links", path)
	}
	if requirePrivateMode && info.Mode() != 0o600 {
		return false, fmt.Errorf("%s must have 0600 permissions", path)
	}
	return true, nil
}

func copyPrivate(source, dest string, optional bool) error {
	info, err := os.Stat(source)
	if optional && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("copy source must be a regular file")
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return atomicPrivateFile(dest, data)
}

func atomicPrivateFile(dest string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(dest), "."+filepath.Base(dest)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), dest)
}
