package daphnis

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const maxConfigFileBytes = 1 << 20

var (
	daphnisSkillNamePattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	daphnisMCPNamePattern   = regexp.MustCompile(`^[A-Za-z0-9-]{1,20}$`)
)

type runFiles struct {
	tmp, configTOML, output string
}

func (cfg Config) authSource() string {
	if cfg.AuthSource != "" {
		return cfg.AuthSource
	}
	if cfg.AuthEnvVar != "" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".daphnis", ".env")
	}
	return ""
}

func (cfg Config) prepare(req executor.ExecuteRequest, env *runtimeEnv) (runFiles, executor.Redactor, error) {
	var files runFiles
	var redactor executor.Redactor
	dirs := req.Dirs
	if dirs.InstanceConfigDir == "" || dirs.SessionDataDir == "" {
		return files, redactor, errors.New("Daphnis requires separate instance configuration and session directories")
	}
	if err := executor.ValidateExecutionDirs(req.Workspace, dirs); err != nil {
		return files, redactor, err
	}
	for _, dir := range []string{dirs.InstanceConfigDir, dirs.SessionDataDir, dirs.StepArtifactDir} {
		if directoryWithin(req.Workspace, dir) || directoryWithin(dir, req.Workspace) {
			return files, redactor, errors.New("Daphnis execution directories must not overlap with the workspace")
		}
	}

	home, homeErr := os.UserHomeDir()
	if homeErr == nil {
		personal := filepath.Join(home, ".daphnis")
		agents := filepath.Join(home, ".agents")
		if directoryWithin(dirs.SessionDataDir, agents) || directoryWithin(agents, dirs.SessionDataDir) {
			return files, redactor, errors.New("Daphnis session directory must be isolated from the host home and agent skills")
		}
		for _, dir := range []string{dirs.InstanceConfigDir, dirs.SessionDataDir, dirs.StepArtifactDir} {
			if directoryWithin(personal, dir) || directoryWithin(dir, personal) {
				return files, redactor, errors.New("Daphnis execution directories must be separate from the host .daphnis directory")
			}
		}
	}
	for _, dir := range []string{dirs.InstanceConfigDir, dirs.SessionDataDir, dirs.StepArtifactDir, filepath.Join(dirs.SessionDataDir, "sessions")} {
		if err := privateDirectory(dir); err != nil {
			return files, redactor, err
		}
	}
	if err := prepareSkills(dirs.SessionDataDir, req.Resources); err != nil {
		return files, redactor, fmt.Errorf("prepare isolated Daphnis skills: %w", err)
	}

	secrets := maps.Clone(env.base)
	if err := cfg.prepareMCP(dirs, req.Resources, req.Policy, env, secrets); err != nil {
		var typed *executor.ExecutionError
		if errors.As(err, &typed) {
			return files, redactor, err
		}
		return files, redactor, fmt.Errorf("prepare isolated Daphnis MCP: %w", err)
	}

	envDest := filepath.Join(dirs.SessionDataDir, ".env")
	envExists, err := privateFileExists(envDest, true)
	if err != nil {
		return files, redactor, err
	}
	if !envExists && !env.hasAPIKey && cfg.authSource() == "" {
		return files, redactor, errors.New("Daphnis authentication requires an API key or an .env source file")
	}
	authSource := cfg.AuthSource
	if authSource == "" && env.authKey == "" {
		authSource = cfg.authSource()
	}
	if authSource != "" && (!envExists || cfg.RefreshAuth) {
		if err := copyFilteredDotEnv(authSource, envDest, env, req.Policy, secrets); err != nil {
			return files, redactor, fmt.Errorf("prepare isolated Daphnis .env: %w", err)
		}
		envExists = true
	}
	secrets["CSM_AUTH_VALUE"] = env.authKey
	if envExists {
		parsed, err := readDotEnv(envDest)
		if err != nil {
			return files, redactor, fmt.Errorf("read isolated Daphnis .env: %w", err)
		}
		activeProvider := resolveDotEnvProvider(env, parsed)
		for k, v := range parsed {
			if !allowedDotEnvKey(k, activeProvider, req.Policy.NetworkAccess) {
				return files, redactor, fmt.Errorf("isolated Daphnis .env contains disallowed key %q for provider %q", k, activeProvider)
			}
			env.dotEnv[k] = v
			if v != "" {
				secrets["CSM_DOTENV_"+k] = v
			}
		}
	}
	redactor = executor.NewRedactor(secrets)

	files = runFiles{
		tmp:        filepath.Join(dirs.StepArtifactDir, "tmp"),
		configTOML: filepath.Join(dirs.InstanceConfigDir, "config.toml"),
		output:     filepath.Join(dirs.StepArtifactDir, "last-message.txt"),
	}
	if err := privateDirectory(files.tmp); err != nil {
		return files, redactor, err
	}
	if _, err := privateFileExists(files.configTOML, true); err != nil {
		return files, redactor, err
	}
	if err := atomicPrivateFile(files.configTOML, nil); err != nil {
		return files, redactor, err
	}
	env.base["DAPHNIS_HOME"] = dirs.SessionDataDir
	env.base["HOME"] = dirs.SessionDataDir
	env.base["TMPDIR"] = files.tmp
	env.base["DAPHNIS_CONFIG"] = files.configTOML
	env.base["PYTHONNOUSERSITE"] = "1"
	return files, redactor, nil
}

func resolveDotEnvProvider(env *runtimeEnv, parsed map[string]string) string {
	if env.provider != "" {
		return env.provider
	}
	if p := strings.TrimSpace(parsed["LLM_PROVIDER"]); p != "" && validProvider(p) {
		return p
	}
	if parsed["DEEPSEEK_API_KEY"] != "" {
		return "deepseek"
	}
	if parsed["MIMO_API_KEY"] != "" {
		return "mimo"
	}
	return "deepseek"
}

func allowedDotEnvKey(key, provider string, networkAccess bool) bool {
	switch key {
	case "LLM_PROVIDER", "LLM_MODEL":
		return true
	case "DEEPSEEK_API_KEY", "DEEPSEEK_BASE_URL":
		return provider == "deepseek"
	case "MIMO_API_KEY", "MIMO_BASE_URL":
		return provider == "mimo"
	case "TAVILY_API_KEY":
		return networkAccess
	default:
		return false
	}
}

func copyFilteredDotEnv(source, dest string, env *runtimeEnv, policy executor.Policy, secrets map[string]string) error {
	parsed, err := readDotEnv(source)
	if err != nil {
		return err
	}
	for k, v := range parsed {
		if v != "" {
			secrets["CSM_DOTENV_SRC_"+k] = v
		}
	}
	provider := resolveDotEnvProvider(env, parsed)
	filtered := make(map[string]string)
	for _, key := range slices.Sorted(maps.Keys(parsed)) {
		if !allowedDotEnvKey(key, provider, policy.NetworkAccess) {
			continue
		}
		val := parsed[key]
		if val == "" {
			continue
		}
		if strings.ContainsAny(val, "\x00\r\n") {
			return fmt.Errorf("disallowed control character in .env key %q", key)
		}
		switch key {
		case "LLM_PROVIDER":
			if val != provider {
				continue
			}
		case "DEEPSEEK_BASE_URL", "MIMO_BASE_URL":
			if !validBaseURL(val) {
				return fmt.Errorf("invalid base URL in .env key %q", key)
			}
		}
		filtered[key] = val
	}
	if !env.hasAPIKey && filtered[providerAPIKeyVar(provider)] == "" {
		return fmt.Errorf("authentication source does not contain %s for provider %s", providerAPIKeyVar(provider), provider)
	}
	if env.provider == "" {
		env.provider = provider
	}
	return atomicPrivateFile(dest, formatDotEnv(filtered))
}

func formatDotEnv(values map[string]string) []byte {
	var buf bytes.Buffer
	for _, key := range slices.Sorted(maps.Keys(values)) {
		val := values[key]
		if strings.ContainsAny(val, " \t#\"'\\$") {
			escaped := strings.ReplaceAll(val, `\`, `\\`)
			escaped = strings.ReplaceAll(escaped, `"`, `\"`)
			fmt.Fprintf(&buf, "%s=\"%s\"\n", key, escaped)
		} else {
			fmt.Fprintf(&buf, "%s=%s\n", key, val)
		}
	}
	return buf.Bytes()
}

func readDotEnv(path string) (map[string]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxConfigFileBytes {
		return nil, errors.New("Daphnis .env file must be a regular bounded file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	values := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "" {
			continue
		}
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(val[1 : len(val)-1])
		} else if len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'' {
			val = val[1 : len(val)-1]
		} else if idx := strings.Index(val, " #"); idx >= 0 {
			val = strings.TrimSpace(val[:idx])
		}
		values[key] = val
	}
	return values, scanner.Err()
}

type csmMCPConfig struct {
	SchemaVersion int                     `json:"schema_version"`
	Servers       map[string]csmMCPServer `json:"servers"`
}

type csmMCPServer struct {
	Transport string   `json:"transport"`
	Command   string   `json:"command,omitempty"`
	Args      []string `json:"args,omitempty"`
	URL       string   `json:"url,omitempty"`
	EnvVars   []string `json:"env_vars,omitempty"`
}

type daphnisMCPFile struct {
	Version int                        `json:"version"`
	Servers map[string]daphnisMCPEntry `json:"servers"`
}

type daphnisMCPEntry struct {
	Name        string         `json:"name"`
	State       string         `json:"state"`
	Options     map[string]any `json:"options"`
	Workspace   *string        `json:"workspace"`
	Description string         `json:"description"`
}

func (cfg Config) prepareMCP(dirs executor.ExecutionDirs, resources executor.ManagedResources, policy executor.Policy, env *runtimeEnv, secrets map[string]string) error {
	dest := filepath.Join(dirs.SessionDataDir, "mcp.json")
	if !resources.MCPEnabled || !enabledDefaultFalse(cfg.AllowManagedMCP) {
		for _, stale := range []string{dest, dest + ".lock", filepath.Join(dirs.SessionDataDir, "mcp-attempts.json"), filepath.Join(dirs.SessionDataDir, "mcp-attempts.lock")} {
			if err := os.Remove(stale); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}

	srcPath := filepath.Join(dirs.InstanceConfigDir, "mcp.json")
	data, err := readRegularBounded(srcPath, maxConfigFileBytes)
	if err != nil {
		return fmt.Errorf("read instance mcp.json: %w", err)
	}
	var mcpCfg csmMCPConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&mcpCfg); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("invalid instance mcp.json format")
	}
	if mcpCfg.SchemaVersion != 1 || mcpCfg.Servers == nil {
		return errors.New("instance mcp.json requires schema_version 1 and servers object")
	}
	declaredNames := slices.Sorted(maps.Keys(mcpCfg.Servers))
	expectedNames := slices.Clone(resources.MCPServerNames)
	slices.Sort(expectedNames)
	if !(len(declaredNames) == 0 && len(expectedNames) == 0) && !slices.Equal(declaredNames, expectedNames) {
		return errors.New("instance mcp.json servers do not match pinned MCPServerNames")
	}

	out := daphnisMCPFile{Version: 2, Servers: make(map[string]daphnisMCPEntry, len(mcpCfg.Servers))}
	for _, name := range declaredNames {
		if !daphnisMCPNamePattern.MatchString(name) {
			return fmt.Errorf("MCP server name %q is incompatible with Daphnis (must match [A-Za-z0-9-]{1,20})", name)
		}
		srv := mcpCfg.Servers[name]
		seenEnv := make(map[string]bool, len(srv.EnvVars))
		for _, varName := range srv.EnvVars {
			if !allowedMCPEnvVar(varName) || seenEnv[varName] {
				return fmt.Errorf("MCP server %q declares disallowed or duplicate env var %q", name, varName)
			}
			seenEnv[varName] = true
		}
		opts := make(map[string]any)
		switch srv.Transport {
		case "stdio":
			if strings.TrimSpace(srv.Command) == "" || strings.ContainsAny(srv.Command, "\x00\r\n") || srv.URL != "" {
				return fmt.Errorf("MCP server %q has invalid stdio configuration", name)
			}
			if mcpCredentialArgument(srv.Command) {
				return fmt.Errorf("MCP server %q stdio command must exclude credentials and environment assignments", name)
			}
			for _, arg := range srv.Args {
				if strings.ContainsRune(arg, 0) || mcpCredentialArgument(arg) {
					return fmt.Errorf("MCP server %q stdio arguments must exclude credentials and environment assignments", name)
				}
			}
			opts["transport"] = "stdio"
			opts["command"] = srv.Command
			if len(srv.Args) > 0 {
				opts["args"] = srv.Args
			}
			if len(srv.EnvVars) > 0 {
				envMap := make(map[string]string, len(srv.EnvVars))
				for _, varName := range srv.EnvVars {
					envMap[varName] = varName
					forwardMCPEnv(varName, policy.Env, env, secrets)
				}
				opts["env"] = envMap
			}
		case "http":
			if !policy.NetworkAccess {
				return &executor.ExecutionError{
					Outcome: executor.OutcomePolicyUnsupported,
					Kind:    executor.FailurePolicyUnsupported,
					Message: fmt.Sprintf("MCP server %q uses http transport, which requires policy network_access=true", name),
				}
			}
			if srv.Command != "" || len(srv.Args) != 0 {
				return fmt.Errorf("MCP server %q http transport rejects command and args", name)
			}
			u, err := url.Parse(srv.URL)
			if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || mcpURLCredentials(u) || u.Fragment != "" {
				return fmt.Errorf("MCP server %q requires a valid HTTP(S) URL without credentials or fragments", name)
			}
			opts["transport"] = "streamable_http"
			opts["url"] = srv.URL
			if len(srv.EnvVars) > 1 {
				return fmt.Errorf("MCP server %q streamable_http supports at most one bearer env var in Daphnis", name)
			}
			if len(srv.EnvVars) == 1 {
				varName := srv.EnvVars[0]
				opts["auth"] = map[string]string{"type": "bearer", "env": varName}
				forwardMCPEnv(varName, policy.Env, env, secrets)
			}
		default:
			return fmt.Errorf("MCP server %q has unsupported transport %q", name, srv.Transport)
		}
		out.Servers[name] = daphnisMCPEntry{
			Name:    name,
			State:   "on_demand",
			Options: opts,
		}
	}

	encoded, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return atomicPrivateFile(dest, append(encoded, '\n'))
}

func envVarSafe(name string) bool {
	return name != "" && (registry.AuthSelector{EnvVar: name}).Validate() == nil
}

func allowedMCPEnvVar(name string) bool {
	if !envVarSafe(name) {
		return false
	}
	upper := strings.ToUpper(name)
	switch upper {
	case "PATH", "HOME", "TMPDIR", "TEMP", "TMP", "SHELL", "USER", "LOGNAME",
		"LANG", "TERM", "TZ", "IFS", "ENV", "BASH_ENV", "CDPATH", "NODE_OPTIONS",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE",
		"LLM_PROVIDER", "LLM_MODEL", "TAVILY_API_KEY":
		return false
	}
	for _, prefix := range []string{
		"LC_", "LD_", "DYLD_", "PYTHON", "DAPHNIS_", "CSM_",
		"DEEPSEEK_", "MIMO_", "OPENAI_", "ANTHROPIC_", "CODEX_",
		"AWS_", "GITHUB_", "GH_", "GOOGLE_", "GEMINI_", "XDG_",
	} {
		if strings.HasPrefix(upper, prefix) {
			return false
		}
	}
	return true
}

func mcpCredentialKey(key string) bool {
	key = strings.ToLower(strings.TrimLeft(strings.TrimSpace(key), "-"))
	key = strings.ReplaceAll(strings.ReplaceAll(key, "-", ""), "_", "")
	switch key {
	case "apikey", "token", "accesstoken", "refreshtoken", "authtoken", "bearertoken", "password", "passwd",
		"secret", "clientsecret", "credential", "credentials", "authorization", "proxyauthorization", "header", "headers":
		return true
	default:
		return false
	}
}

func mcpURLCredentials(u *url.URL) bool {
	if u.User != nil {
		return true
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return true
	}
	for key := range query {
		if mcpCredentialKey(key) {
			return true
		}
	}
	return false
}

func mcpCredentialArgument(arg string) bool {
	key, value, assignment := strings.Cut(arg, "=")
	if strings.HasPrefix(key, "-") {
		if mcpCredentialKey(key) || key == "-H" || key == "-u" || key == "--env" {
			return true
		}
	} else if assignment && key != "" && envVarSafe(key) {
		return true
	}
	if !assignment || !strings.HasPrefix(key, "-") {
		value = arg
	}
	if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		return err != nil || mcpURLCredentials(u) || u.Fragment != ""
	}
	return false
}

func forwardMCPEnv(name string, policyEnv map[string]string, env *runtimeEnv, secrets map[string]string) {
	if value, ok := policyEnv[name]; ok {
		env.base[name] = value
		secrets[name] = value
		return
	}
	if value, ok := os.LookupEnv(name); ok {
		env.base[name] = value
		secrets[name] = value
	}
}

func prepareSkills(sessionDir string, resources executor.ManagedResources) error {
	skillsStatePath := filepath.Join(sessionDir, "skills.json")
	var staged string
	skillStates := make(map[string]string)
	if resources.SkillsDir != "" {
		if directoryWithin(sessionDir, resources.SkillsDir) || directoryWithin(resources.SkillsDir, sessionDir) {
			return errors.New("managed skills snapshot must be separate from the Daphnis session")
		}
		var err error
		staged, err = os.MkdirTemp(sessionDir, ".csm-skills-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(staged)
		if err := stageVerifiedSkills(staged, resources, skillStates); err != nil {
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
		if err := os.Remove(skillsStatePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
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
	stateDoc := struct {
		Global   map[string]string `json:"global"`
		Projects map[string]any    `json:"projects"`
	}{Global: skillStates, Projects: map[string]any{}}
	encoded, err := json.MarshalIndent(stateDoc, "", "  ")
	if err != nil {
		return err
	}
	return atomicPrivateFile(skillsStatePath, append(encoded, '\n'))
}

func stageVerifiedSkills(staged string, resources executor.ManagedResources, skillStates map[string]string) error {
	for name := range resources.SkillDigests {
		if !safeSkillPath(name) || !strings.Contains(name, "/") {
			return fmt.Errorf("invalid managed skill snapshot file path %q", name)
		}
		skillName, _, _ := strings.Cut(name, "/")
		if len(skillName) > 64 || !daphnisSkillNamePattern.MatchString(skillName) {
			return fmt.Errorf("managed skill name %q is incompatible with Daphnis", skillName)
		}
		skillStates[skillName] = "always"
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

func readRegularBounded(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !singleLinkRegular(info) || info.Size() > maxBytes {
		return nil, errors.New("must be a bounded regular file without symlinks or hard links")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, errors.New("file exceeds size limit")
	}
	return data, err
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
