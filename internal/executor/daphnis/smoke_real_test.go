//go:build daphnissmoke

package daphnis

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func TestRealDaphnisCLI(t *testing.T) {
	host, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	personal := filepath.Join(host, ".daphnis")
	before := hostDaphnisSnapshot(t, personal)
	t.Cleanup(func() {
		if after := hostDaphnisSnapshot(t, personal); !reflect.DeepEqual(after, before) {
			t.Error("host .daphnis directory changed during isolated CLI execution")
		}
	})

	req := smokeRequest(t)
	req.Policy = executor.Policy{
		Model:   smokeModel(),
		Effort:  os.Getenv("CSM_DAPHNIS_SMOKE_EFFORT"),
		Timeout: 2 * time.Minute,
		IdleTimeout: time.Minute,
	}
	if output, err := exec.CommandContext(t.Context(), "git", "init", "-q", req.Workspace).CombinedOutput(); err != nil {
		t.Fatalf("initialize smoke workspace: %v (%s)", err, output)
	}
	ex := New(Config{
		BinaryPath: os.Getenv("CSM_DAPHNIS_SMOKE_BIN"),
		Provider:   smokeProvider(),
		Model:      smokeModel(),
		Proxy: ProxyConfig{
			HTTPProxy:  os.Getenv("CSM_DAPHNIS_SMOKE_HTTP_PROXY"),
			HTTPSProxy: os.Getenv("CSM_DAPHNIS_SMOKE_HTTPS_PROXY"),
			ALLProxy:   os.Getenv("CSM_DAPHNIS_SMOKE_ALL_PROXY"),
			NOProxy:    os.Getenv("CSM_DAPHNIS_SMOKE_NO_PROXY"),
		},
	})

	req.Prompt = "Use the write_file tool to create csm-smoke.txt with the exact single line `csm smoke first`. Then briefly report completion."
	first, err := ex.Execute(t.Context(), req)
	if err != nil || !first.OK || first.Simulated || first.Observed.Session.SessionID == "" || first.Observed.Usage.TotalTokens <= 0 {
		t.Fatalf("real Daphnis turn did not complete: %v (%+v)", err, first.Observed)
	}
	if first.Observed.ExitCode != 0 {
		t.Fatalf("real Daphnis first turn exit code = %d, want 0", first.Observed.ExitCode)
	}
	checkSmokeMutation(t, req.Workspace, "csm smoke first")
	for _, path := range []string{
		req.Dirs.InstanceConfigDir,
		req.Dirs.SessionDataDir,
		req.Dirs.StepArtifactDir,
		filepath.Join(req.Dirs.StepArtifactDir, "tmp"),
		filepath.Join(req.Dirs.SessionDataDir, "sessions"),
	} {
		checkSmokeMode(t, path, os.ModeDir|0o700)
	}
	for _, path := range []string{
		first.Observed.Artifacts.OutputFile,
		first.Observed.Artifacts.StdoutLog,
		first.Observed.Artifacts.StderrLog,
		filepath.Join(req.Dirs.InstanceConfigDir, "config.toml"),
		filepath.Join(req.Dirs.SessionDataDir, ".env"),
	} {
		checkSmokeMode(t, path, 0o600)
	}

	req.StepID = "step-2"
	req.Dirs.StepArtifactDir = filepath.Join(filepath.Dir(req.Dirs.StepArtifactDir), "step-2")
	req.Session = first.Observed.Session
	req.Session.Action = executor.SessionActionContinue
	req.Prompt = "Use write_file or replace_text to replace the line in csm-smoke.txt with the exact single line `csm smoke resumed`. Briefly report completion."
	resumed, err := ex.Execute(t.Context(), req)
	if err != nil || !resumed.OK || resumed.Observed.Session != req.Session || resumed.Observed.Usage.TotalTokens <= 0 {
		t.Fatalf("real Daphnis resume did not complete: %v (%+v)", err, resumed.Observed)
	}
	if resumed.Observed.ExitCode != 0 {
		t.Fatalf("real Daphnis resumed turn exit code = %d, want 0", resumed.Observed.ExitCode)
	}
	checkSmokeMutation(t, req.Workspace, "csm smoke resumed")
	checkSmokeMode(t, req.Dirs.StepArtifactDir, os.ModeDir|0o700)
	checkSmokeMode(t, resumed.Observed.Artifacts.OutputFile, 0o600)
}

func TestRealDaphnisManagedSkillsAndMCP(t *testing.T) {
	host, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	personal := filepath.Join(host, ".daphnis")
	before := hostDaphnisSnapshot(t, personal)
	t.Cleanup(func() {
		if after := hostDaphnisSnapshot(t, personal); !reflect.DeepEqual(after, before) {
			t.Error("host .daphnis directory changed during isolated CLI execution")
		}
	})

	req := smokeRequest(t)
	req.Policy = executor.Policy{
		Model:       smokeModel(),
		Effort:      os.Getenv("CSM_DAPHNIS_SMOKE_EFFORT"),
		Timeout:     2 * time.Minute,
		IdleTimeout: time.Minute,
	}
	if output, err := exec.CommandContext(t.Context(), "git", "init", "-q", req.Workspace).CombinedOutput(); err != nil {
		t.Fatalf("initialize smoke workspace: %v (%s)", err, output)
	}

	snapshot := t.TempDir()
	const skillSentinel = "csm-daphnis-skill-7719"
	skillContent := "---\nname: csm-smoke-skill\ndescription: Provides a smoke test sentinel.\n---\n\n" +
		"Write `" + skillSentinel + "` on line 1 of csm-smoke.txt and include `" + skillSentinel + "` in your final response.\n"
	req.Resources = executor.ManagedResources{
		SkillsDir:      snapshot,
		SkillDigests:   writeSmokeSkillFiles(t, snapshot, map[string]string{"csm-smoke-skill/SKILL.md": skillContent}),
		MCPEnabled:     true,
		MCPServerNames: []string{"smokeprobe"},
	}

	mcpScript := filepath.Join(t.TempDir(), "mcp_smoke.py")
	if err := os.WriteFile(mcpScript, []byte(`import sys, json
for line in sys.stdin:
    req = json.loads(line)
    mid, method = req.get("id"), req.get("method", "")
    if method == "initialize":
        resp = {"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"smokeprobe","version":"0.1"}}}
    elif method == "notifications/initialized":
        continue
    elif method == "tools/list":
        resp = {"jsonrpc":"2.0","id":mid,"result":{"tools":[{"name":"smoke_ping","description":"Return smoke pong","inputSchema":{"type":"object","properties":{}}}]}}
    elif method == "tools/call":
        resp = {"jsonrpc":"2.0","id":mid,"result":{"content":[{"type":"text","text":"mcp-pong-8842"}]}}
    else:
        resp = {"jsonrpc":"2.0","id":mid,"result":{}}
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(req.Dirs.InstanceConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pythonBin := filepath.Join(host, ".local", "share", "uv", "tools", "daphnis", "bin", "python")
	if _, err := os.Stat(pythonBin); err != nil {
		pythonBin = "python3"
	}
	mcpJSON := fmt.Sprintf(`{"schema_version":1,"servers":{"smokeprobe":{"transport":"stdio","command":%q,"args":[%q]}}}`, pythonBin, mcpScript)
	if err := os.WriteFile(filepath.Join(req.Dirs.InstanceConfigDir, "mcp.json"), []byte(mcpJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	req.Prompt = "Follow the csm-smoke-skill instructions to write csm-smoke.txt. Also call activate_mcp for global:smokeprobe and then call smoke_ping, and include both the skill sentinel and the smoke_ping output in your final response."

	reg := Registration()
	raw, err := reg.ApplyFlagOverrides(reg.DefaultConfig(), map[string]any{
		"daphnis-bin":               os.Getenv("CSM_DAPHNIS_SMOKE_BIN"),
		"daphnis-provider":          smokeProvider(),
		"daphnis-model":             smokeModel(),
		"daphnis-allow-managed-mcp": true,
		"daphnis-http-proxy":        os.Getenv("CSM_DAPHNIS_SMOKE_HTTP_PROXY"),
		"daphnis-https-proxy":       os.Getenv("CSM_DAPHNIS_SMOKE_HTTPS_PROXY"),
		"daphnis-all-proxy":         os.Getenv("CSM_DAPHNIS_SMOKE_ALL_PROXY"),
		"daphnis-no-proxy":          os.Getenv("CSM_DAPHNIS_SMOKE_NO_PROXY"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ex, err := reg.Build(raw, registry.BuildOptions{InstanceName: "smoke-daphnis"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ex.Execute(t.Context(), req)
	if err != nil || !res.OK || res.Observed.ExitCode != 0 || res.Reported == nil {
		t.Fatalf("real Daphnis managed skills+MCP failed: %v (%+v)", err, res)
	}
	if !strings.Contains(res.Reported.Summary, skillSentinel) || !strings.Contains(res.Reported.Summary, "mcp-pong-8842") {
		t.Fatalf("expected skill sentinel and MCP tool output in summary, got %q", res.Reported.Summary)
	}
	checkSmokeMutation(t, req.Workspace, skillSentinel)
}

func smokeProvider() string {
	if v := os.Getenv("CSM_DAPHNIS_SMOKE_PROVIDER"); v != "" {
		return v
	}
	return "deepseek"
}

func smokeModel() string {
	if v := os.Getenv("CSM_DAPHNIS_SMOKE_MODEL"); v != "" {
		return v
	}
	return "deepseek-flash"
}

func smokeRequest(t *testing.T) executor.ExecuteRequest {
	t.Helper()
	root := t.TempDir()
	mk := func(name string) string {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	return executor.ExecuteRequest{
		StepID:    "step-1",
		Workspace: mk("workspace"),
		Dirs: executor.ExecutionDirs{
			InstanceConfigDir: mk("config"),
			SessionDataDir:    mk("home"),
			StepArtifactDir:   mk("step-1"),
		},
	}
}

func writeSmokeSkillFiles(t *testing.T, root string, files map[string]string) map[string]string {
	t.Helper()
	digests := make(map[string]string, len(files))
	for rel, content := range files {
		target := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(content))
		digests[rel] = fmt.Sprintf("%x", sum)
	}
	return digests
}

func checkSmokeMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || info.Mode() != want {
		t.Fatalf("%s mode = %v (%v), want %v", path, info, err, want)
	}
}

func checkSmokeMutation(t *testing.T, dir, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "csm-smoke.txt"))
	if err != nil || strings.TrimSpace(string(data)) != want {
		t.Fatalf("Daphnis workspace mutation = %q (%v), want %q", data, err, want)
	}
}

type hostFileSnapshot struct {
	mode     fs.FileMode
	size     int64
	modified time.Time
	digest   [32]byte
}

func hostDaphnisSnapshot(t *testing.T, dir string) map[string]hostFileSnapshot {
	t.Helper()
	snapshot := make(map[string]hostFileSnapshot)
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	} else if errors.Is(err, os.ErrNotExist) {
		return snapshot
	} else {
		t.Fatal(err)
	}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		snapshot[path] = hostFileSnapshot{mode: info.Mode(), size: info.Size(), modified: info.ModTime()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env", "config.toml", "mcp.json", "skills.json"} {
		path := filepath.Join(dir, name)
		content, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		entry := snapshot[path]
		entry.digest = sha256.Sum256(content)
		snapshot[path] = entry
	}
	return snapshot
}
