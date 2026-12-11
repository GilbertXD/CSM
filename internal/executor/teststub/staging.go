package teststub

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/isolation"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func requirePrivateDir(path string) error { return isolation.EnsurePrivateDir(path) }

func writePrivateFile(path string, content []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(content)
	return errors.Join(err, file.Close())
}

func readPrivateInput(path string, limit int64, private bool) ([]byte, error) {
	file, err := isolation.OpenNoFollowRegular(path)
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

func (s *stub) credentialPath() string {
	switch s.auth.Mode {
	case registry.AuthNativeAmbient:
		return filepath.Join(s.nativeHome, ".csm-stub", "auth.json")
	case registry.AuthIsolatedLogin:
		return filepath.Join(s.auth.AuthHome, "auth.json")
	case registry.AuthFile:
		return s.auth.AuthSource
	}
	return ""
}

func (s *stub) isolatedEnv(req executor.ExecuteRequest, home, tmp string) ([]string, executor.Redactor, error) {
	if !valueOr(s.config.IsolationCompatible, true) {
		return nil, executor.Redactor{}, errors.New("fixture configuration is incompatible with isolation")
	}
	env := make(map[string]string)
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "TZ"} {
		if value, ok := os.LookupEnv(key); ok {
			env[key] = value
		}
	}
	reserved := append(stubEnvironmentContract().ConfigRedirectEnvVars, authEnv, s.auth.EnvVar)
	for key, value := range req.Policy.Env {
		if isolation.ValidateEnvVar(key, reserved...) != nil || strings.ContainsRune(value, 0) {
			return nil, executor.Redactor{}, errors.New("invalid fixture launch environment")
		}
	}
	var credential []string
	var auth []byte
	if path := s.credentialPath(); path != "" {
		var err error
		credential, err = isolation.ExtractSecretValues(path)
		if err != nil {
			return nil, executor.Redactor{}, errors.New("fixture auth source must be a readable single-link credential file")
		}
		auth, err = readPrivateInput(path, 256<<10, false)
		if err != nil {
			return nil, executor.Redactor{}, errors.New("could not read fixture credential file")
		}
	} else if s.auth.Mode == registry.AuthEnvVar {
		value := os.Getenv(s.auth.EnvVar)
		if value == "" {
			return nil, executor.Redactor{}, errors.New("selected fixture authentication environment variable is unset")
		}
		credential = append(credential, value)
		env[authEnv] = value
	}
	credential = append(credential, slices.Collect(maps.Values(req.Policy.Env))...)
	maps.Copy(env, req.Policy.Env)
	for _, dir := range []string{home, tmp} {
		if err := requirePrivateDir(dir); err != nil {
			return nil, executor.Redactor{}, err
		}
	}
	if auth != nil {
		// The native fixture keeps its auth state for the life of the session.
		destination := filepath.Join(home, "auth.json")
		if current, err := isolation.OpenNoFollowRegular(destination); errors.Is(err, fs.ErrNotExist) {
			if err := writePrivateFile(destination, auth); err != nil {
				return nil, executor.Redactor{}, err
			}
		} else if err != nil {
			return nil, executor.Redactor{}, err
		} else {
			current.Close()
			persisted, err := isolation.ExtractSecretValues(destination)
			if err != nil {
				return nil, executor.Redactor{}, err
			}
			credential = append(credential, persisted...)
		}
		if s.auth.AllowNativeAuthRefresh {
			env["STUB_AUTH_REFRESH_FILE"] = s.credentialPath()
		}
	}
	env["HOME"], env["STUB_HOME"], env["TMPDIR"] = home, home, tmp
	proxy := s.config.Proxy.effective()
	for key, value := range map[string]string{
		"HTTP_PROXY": proxy.HTTPProxy, "HTTPS_PROXY": proxy.HTTPSProxy,
		"ALL_PROXY": proxy.ALLProxy, "NO_PROXY": proxy.NOProxy,
	} {
		env[key], env[strings.ToLower(key)] = value, value
	}
	if err := stageResources(req, home, env, reserved, &credential); err != nil {
		return nil, executor.Redactor{}, err
	}
	if req.Dirs.SessionDataDir != "" {
		credential = append(credential, req.Dirs.SessionDataDir)
	}
	entries := make([]string, 0, len(env))
	for key, value := range env {
		entries = append(entries, key+"="+value)
	}
	slices.Sort(entries)
	return entries, executor.NewRedactorForValues(credential), nil
}

func stageResources(req executor.ExecuteRequest, home string, env map[string]string, reserved []string, secrets *[]string) error {
	r := req.Resources
	instruction := []byte(req.SystemInstruction)
	if r.InstructionsFile != "" || r.InstructionsDigest != "" {
		data, err := verifiedInput(r.InstructionsFile, r.InstructionsDigest)
		if err != nil {
			return err
		}
		if !slices.Equal(data, instruction) {
			return errors.New("fixture system instruction differs from the snapshot")
		}
	}
	if len(instruction) != 0 {
		path := filepath.Join(home, "instructions.md")
		if err := writeStable(path, instruction); err != nil {
			return err
		}
		env["STUB_INSTRUCTIONS_FILE"] = path
	}
	for _, tree := range []struct {
		source   string
		name     string
		variable string
		digests  map[string]string
	}{
		{r.SkillsDir, "skills", "STUB_SKILLS_DIR", r.SkillDigests},
		{r.RulesDir, "rules", "STUB_RULES_DIR", r.RuleDigests},
	} {
		if tree.source != "" || len(tree.digests) > 0 {
			target := filepath.Join(home, tree.name)
			if err := stageTree(tree.source, tree.digests, target); err != nil {
				return err
			}
			env[tree.variable] = target
		}
	}
	if r.MCPFile == "" && !r.MCPEnabled {
		return nil
	}
	data, err := verifiedInput(r.MCPFile, r.MCPDigest)
	if err != nil {
		return err
	}
	var cfg struct {
		SchemaVersion int                        `json:"schema_version"`
		Servers       map[string]json.RawMessage `json:"servers"`
	}
	if registry.DecodeConfig(data, &cfg) != nil || cfg.SchemaVersion != 1 || cfg.Servers == nil {
		return errors.New("invalid fixture MCP snapshot")
	}
	for _, raw := range cfg.Servers {
		var server struct {
			Transport string   `json:"transport"`
			Command   string   `json:"command"`
			Args      []string `json:"args"`
			URL       string   `json:"url"`
			Env       []string `json:"env_vars"`
		}
		if registry.DecodeConfig(raw, &server) != nil {
			return errors.New("invalid fixture MCP server")
		}
		for _, name := range server.Env {
			if err := isolation.ValidateEnvVar(name, reserved...); err != nil {
				return err
			}
			if value, ok := os.LookupEnv(name); ok && r.MCPEnabled {
				env[name] = value
				*secrets = append(*secrets, value)
			}
		}
	}
	if r.MCPEnabled {
		path := filepath.Join(home, "mcp.json")
		if err := writeStable(path, data); err != nil {
			return err
		}
		env["STUB_MCP_FILE"] = path
	}
	return nil
}

func verifiedInput(path, expected string) ([]byte, error) {
	data, err := readPrivateInput(path, 8<<20, true)
	if err != nil {
		return nil, err
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != expected {
		return nil, errors.New("managed resource SHA-256 digest mismatch")
	}
	return data, nil
}

func writeStable(path string, data []byte) error {
	err := writePrivateFile(path, data)
	if errors.Is(err, fs.ErrExist) {
		existing, readErr := readPrivateInput(path, 8<<20, true)
		if readErr != nil || !slices.Equal(existing, data) {
			return errors.New("staged session resource differs from the immutable snapshot")
		}
		return nil
	}
	return err
}

func stageTree(source string, digests map[string]string, target string) error {
	info, err := os.Lstat(source)
	if err != nil || !info.IsDir() {
		return errors.New("managed snapshot must be a directory")
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	copied := 0
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		destination := filepath.Join(target, filepath.FromSlash(path))
		if entry.IsDir() {
			return requirePrivateDir(destination)
		}
		expected, ok := digests[path]
		if !ok || !entry.Type().IsRegular() {
			return errors.New("unexpected file in a managed snapshot")
		}
		data, err := verifiedInput(filepath.Join(source, filepath.FromSlash(path)), expected)
		if err != nil {
			return err
		}
		copied++
		return writeStable(destination, data)
	})
	if err == nil && copied != len(digests) {
		return errors.New("managed snapshot is missing a verified file")
	}
	return err
}
