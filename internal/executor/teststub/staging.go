package teststub

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func requirePrivateDir(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return fmt.Errorf("fixture directory must be private (0700): %s", path)
	}
	return nil
}

func writePrivateFile(path string, content []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(content)
	return errors.Join(err, file.Close())
}

func readPrivateInput(path string, limit int64, private bool) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || private && info.Mode().Perm() != 0o600 {
		return nil, errors.New("expected a regular fixture file with the required permissions")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("fixture file exceeds its size limit")
	}
	return data, nil
}

func (s *stub) isolatedEnv(policy executor.Policy, root string) ([]string, executor.Redactor, error) {
	home, tmp := filepath.Join(root, "home"), filepath.Join(root, "tmp")
	for _, dir := range []string{home, tmp} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return nil, executor.Redactor{}, err
		}
	}
	env := make(map[string]string)
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "TZ"} {
		if value, ok := os.LookupEnv(key); ok {
			env[key] = value
		}
	}
	maps.Copy(env, policy.Env)
	selected, ok := policy.Env[s.auth.EnvVar]
	if !ok {
		selected = os.Getenv(s.auth.EnvVar)
	}
	delete(env, s.auth.EnvVar)
	delete(env, "STUB_CONFIG_DIR")
	delete(env, "STUB_SESSION_DIR")
	env[authEnv] = selected
	env["HOME"], env["STUB_HOME"], env["TMPDIR"] = home, home, tmp
	proxy := s.config.Proxy.effective()
	for key, value := range map[string]string{
		"HTTP_PROXY": proxy.HTTPProxy, "HTTPS_PROXY": proxy.HTTPSProxy,
		"ALL_PROXY": proxy.ALLProxy, "NO_PROXY": proxy.NOProxy,
	} {
		env[key], env[strings.ToLower(key)] = value, value
	}

	secrets := maps.Clone(env)
	if s.auth.AuthSource != "" {
		data, err := readPrivateInput(s.auth.AuthSource, 1<<20, false)
		var credentials map[string]any
		if err != nil || registry.DecodeConfig(data, &credentials) != nil {
			return nil, executor.Redactor{}, errors.New("fixture auth source must be a readable regular JSON object")
		}
		if err := writePrivateFile(filepath.Join(home, "auth.json"), data); err != nil {
			return nil, executor.Redactor{}, err
		}
		addAuthSecrets(secrets, credentials)
	} else if selected == "" {
		return nil, executor.Redactor{}, errors.New("fixture authentication requires a selected environment variable or auth source")
	}
	entries := make([]string, 0, len(env))
	for key, value := range env {
		entries = append(entries, key+"="+value)
	}
	return entries, executor.NewRedactor(secrets), nil
}

func addAuthSecrets(secrets map[string]string, value any) {
	switch value := value.(type) {
	case string:
		secrets[fmt.Sprintf("STUB_AUTH_FILE_%d", len(secrets))] = value
	case map[string]any:
		for _, entry := range value {
			addAuthSecrets(secrets, entry)
		}
	case []any:
		for _, entry := range value {
			addAuthSecrets(secrets, entry)
		}
	}
}

func stageSkills(resources executor.ManagedResources, target string) error {
	if resources.SkillsDir == "" && len(resources.SkillDigests) == 0 {
		return nil
	}
	info, err := os.Lstat(resources.SkillsDir)
	if err != nil || !info.IsDir() {
		return errors.New("managed skills snapshot must be a directory")
	}
	source, err := os.OpenRoot(resources.SkillsDir)
	if err != nil {
		return err
	}
	defer source.Close()
	copied := 0
	err = fs.WalkDir(source.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		destination := filepath.Join(target, filepath.FromSlash(path))
		if entry.IsDir() {
			return os.Mkdir(destination, 0o700)
		}
		expected, ok := resources.SkillDigests[path]
		if !ok || !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected file in managed skills snapshot: %s", path)
		}
		if err := copySkill(source, filepath.FromSlash(path), destination, expected); err != nil {
			return err
		}
		copied++
		return nil
	})
	if err == nil && copied != len(resources.SkillDigests) {
		err = errors.New("managed skills snapshot is missing a verified file")
	}
	return err
}

func copySkill(root *os.Root, source, target, expected string) error {
	input, err := root.OpenFile(source, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer input.Close()
	if info, err := input.Stat(); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("managed skill is not a regular file: %s", source)
	}
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(output, hash), input)
	if err := errors.Join(err, output.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != expected {
		return fmt.Errorf("managed skill SHA-256 digest mismatch: %s", source)
	}
	return nil
}
