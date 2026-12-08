//go:build codexsmoke

package codex

import (
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
)

func TestRealCodexCLI(t *testing.T) {
	host, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	desktop := filepath.Join(host, ".codex")
	before := hostCodexSnapshot(t, desktop)
	t.Cleanup(func() {
		if after := hostCodexSnapshot(t, desktop); !reflect.DeepEqual(after, before) {
			t.Error("host Codex directory changed during isolated CLI execution")
		}
	})

	req := testRequest(t)
	req.Policy = executor.Policy{
		Model: os.Getenv("CSM_CODEX_SMOKE_MODEL"), Effort: os.Getenv("CSM_CODEX_SMOKE_EFFORT"),
		Timeout: 2 * time.Minute, IdleTimeout: time.Minute,
	}
	if output, err := exec.CommandContext(t.Context(), "git", "init", "-q", req.Workspace).CombinedOutput(); err != nil {
		t.Fatalf("initialize smoke workspace: %v (%s)", err, output)
	}
	cfg := Config{
		BinaryPath: os.Getenv("CSM_CODEX_SMOKE_BIN"),
		Proxy: ProxyConfig{
			HTTPProxy: os.Getenv("CSM_CODEX_SMOKE_HTTP_PROXY"), HTTPSProxy: os.Getenv("CSM_CODEX_SMOKE_HTTPS_PROXY"),
			ALLProxy: os.Getenv("CSM_CODEX_SMOKE_ALL_PROXY"), NOProxy: os.Getenv("CSM_CODEX_SMOKE_NO_PROXY"),
		},
		SkipGitRepoCheck: new(false), AllowProjectDocs: new(false),
	}
	ex := New(cfg)

	req.Prompt = "Use the file editing tool to create csm-smoke.txt with the single line csm smoke first. Then report completion using the supplied output schema."
	first, err := ex.Execute(t.Context(), req)
	if err != nil || !first.OK || first.Simulated || first.Observed.Session.SessionID == "" || first.Observed.Usage.TotalTokens <= 0 {
		t.Fatalf("real Codex turn did not complete: %v (%+v)", err, first.Observed)
	}
	if first.Observed.ExitCode != 0 {
		t.Fatalf("real Codex first turn exit code = %d, want 0", first.Observed.ExitCode)
	}
	checkSmokeMutation(t, req.Workspace, "csm smoke first")
	for _, path := range []string{req.Dirs.InstanceConfigDir, req.Dirs.SessionDataDir, req.Dirs.StepArtifactDir,
		filepath.Join(req.Dirs.StepArtifactDir, "tmp")} {
		checkMode(t, path, os.ModeDir|0o700)
	}
	for _, path := range []string{first.Observed.Artifacts.OutputFile, first.Observed.Artifacts.StdoutLog, first.Observed.Artifacts.StderrLog,
		filepath.Join(req.Dirs.InstanceConfigDir, "output.schema.json"), filepath.Join(req.Dirs.StepArtifactDir, "schema.json")} {
		checkMode(t, path, 0o600)
	}
	if os.Getenv("OPENAI_API_KEY") == "" {
		checkMode(t, filepath.Join(req.Dirs.SessionDataDir, "auth.json"), 0o600)
	}

	req.StepID = "step-2"
	req.Dirs.StepArtifactDir = filepath.Join(filepath.Dir(req.Dirs.StepArtifactDir), "step-2")
	req.Session = first.Observed.Session
	req.Session.Action = executor.SessionActionContinue
	req.Prompt = "Use the file editing tool to replace the line in csm-smoke.txt with csm smoke resumed. Report completion using the supplied output schema."
	resumed, err := ex.Execute(t.Context(), req)
	if err != nil || !resumed.OK || resumed.Observed.Session != req.Session || resumed.Observed.Usage.TotalTokens <= 0 {
		t.Fatalf("real Codex resume did not complete: %v (%+v)", err, resumed.Observed)
	}
	if resumed.Observed.ExitCode != 0 {
		t.Fatalf("real Codex resumed turn exit code = %d, want 0", resumed.Observed.ExitCode)
	}
	checkSmokeMutation(t, req.Workspace, "csm smoke resumed")
	checkMode(t, req.Dirs.StepArtifactDir, os.ModeDir|0o700)
	checkMode(t, resumed.Observed.Artifacts.OutputFile, 0o600)
}

func checkSmokeMutation(t *testing.T, dir, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "csm-smoke.txt"))
	if err != nil || strings.TrimSpace(string(data)) != want {
		t.Fatalf("Codex workspace mutation = %q (%v), want %q", data, err, want)
	}
}

type hostFileSnapshot struct {
	mode     fs.FileMode
	size     int64
	modified time.Time
	digest   [32]byte
}

func hostCodexSnapshot(t *testing.T, dir string) map[string]hostFileSnapshot {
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
	for _, name := range []string{"auth.json", "config.toml", "models_cache.json"} {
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
