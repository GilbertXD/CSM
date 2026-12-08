package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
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
		agents := filepath.Join(home, ".agents")
		if directoryWithin(dirs.SessionDataDir, agents) || directoryWithin(agents, dirs.SessionDataDir) {
			return files, redactor, errors.New("Codex session directory must be isolated from the host home and agent skills")
		}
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
	if err := prepareSkills(dirs.SessionDataDir, req.Resources); err != nil {
		return files, redactor, fmt.Errorf("prepare isolated Codex skills: %w", err)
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

func prepareSkills(sessionDir string, resources executor.ManagedResources) error {
	var staged string
	if resources.SkillsDir != "" {
		if directoryWithin(sessionDir, resources.SkillsDir) || directoryWithin(resources.SkillsDir, sessionDir) {
			return errors.New("managed skills snapshot must be separate from the Codex session")
		}
		var err error
		staged, err = os.MkdirTemp(sessionDir, ".csm-skills-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(staged)
		if err := stageVerifiedSkills(staged, resources); err != nil {
			return err
		}
	} else if len(resources.SkillDigests) != 0 {
		return errors.New("managed skills snapshot directory is required")
	}

	dir := filepath.Join(sessionDir, "skills")
	if err := privateDirectory(dir); err != nil {
		return err
	}
	skills, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer skills.Close()
	system, err := skills.Lstat(".system")
	if err == nil && !system.IsDir() {
		return errors.New("Codex .system skills must be a directory")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := fs.ReadDir(skills.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".") {
			if err := skills.RemoveAll(entry.Name()); err != nil {
				return err
			}
		}
	}
	if staged == "" {
		return nil
	}
	entries, err = os.ReadDir(staged)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.Rename(filepath.Join(staged, entry.Name()), filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func stageVerifiedSkills(staged string, resources executor.ManagedResources) error {
	for name := range resources.SkillDigests {
		if !safeSkillPath(name) || !strings.Contains(name, "/") {
			return fmt.Errorf("invalid managed skill snapshot file path %q", name)
		}
	}
	info, err := os.Lstat(resources.SkillsDir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("managed skills snapshot must be a directory without symlinks")
	}
	source, err := os.OpenRoot(resources.SkillsDir)
	if err != nil {
		return err
	}
	defer source.Close()
	opened, err := source.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("managed skills snapshot directory changed during verification")
	}

	remaining := maps.Clone(resources.SkillDigests)
	err = fs.WalkDir(source.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if !safeSkillPath(name) {
			return fmt.Errorf("invalid managed skill snapshot path %q", name)
		}
		if entry.IsDir() {
			return nil
		}
		digest, ok := remaining[name]
		if !ok {
			return fmt.Errorf("unexpected managed skill snapshot file %q", name)
		}
		if err := copyVerifiedSkillFile(source, staged, name, digest, entry); err != nil {
			return fmt.Errorf("managed skill snapshot file %q: %w", name, err)
		}
		delete(remaining, name)
		return nil
	})
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return errors.New("managed skills snapshot is missing one or more declared files")
	}
	return nil
}

func safeSkillPath(name string) bool {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\\x00\r\n") {
		return false
	}
	skill, _, _ := strings.Cut(name, "/")
	if !registry.ValidName(skill) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

func copyVerifiedSkillFile(source *os.Root, staged, name, digest string, entry fs.DirEntry) error {
	info, err := entry.Info()
	if err != nil {
		return err
	}
	if !singleLinkRegular(info) {
		return errors.New("must be a regular file without symlinks or hard links")
	}
	input, err := source.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer input.Close()
	opened, err := input.Stat()
	if err != nil || !singleLinkRegular(opened) || !os.SameFile(info, opened) {
		return errors.New("file changed during verification")
	}

	if err := os.MkdirAll(filepath.Join(staged, path.Dir(name)), 0o700); err != nil {
		return err
	}
	output, err := os.OpenFile(filepath.Join(staged, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(output, hash), input)
	if err := errors.Join(copyErr, output.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return errors.New("SHA-256 digest mismatch")
	}
	return nil
}

func singleLinkRegular(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return info.Mode().IsRegular() && ok && stat.Nlink == 1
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
	if !singleLinkRegular(info) {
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
