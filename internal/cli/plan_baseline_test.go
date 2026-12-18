package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/GilbertXD/CSM/internal/workflow"
)

func orchestrationRepo(t *testing.T) string {
	t.Helper()
	repo, _ := initWorktreeFixtureRepo(t)
	for _, name := range []string{"contract.md", "expected.txt"} {
		data, err := os.ReadFile(filepath.Join("testdata", "orchestration", name))
		if err != nil {
			t.Fatal(err)
		}
		writeWorktreeFixtureFile(t, filepath.Join(repo, name), string(data))
	}
	worktreeFixtureGit(t, repo, "add", "-A")
	worktreeFixtureGit(t, repo, "commit", "-qm", "Shared contract")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_STATE_DIR", filepath.Join(t.TempDir(), "runs"))
	t.Setenv("CSM_PLUGINS_DIR", filepath.Join(t.TempDir(), "plugins"))
	useEmptyCLIConfig(t)
	return repo
}

func TestPlanSingleBuilderBaseline(t *testing.T) {
	binary := buildCSM(t)
	repo := orchestrationRepo(t)
	instances := filepath.Join(t.TempDir(), "instances")
	runProcessDiscovery(t, binary, 0, new(map[string]any), "instances", "create", "--instances-dir", instances, "--executor", "fake", "--name", "baseline")
	var start, end workflow.RunResult
	runProcessDiscovery(t, binary, 10, &start, "run", "--start-paused", "--task", "Check the contract", "--builder-instance", "baseline", "--instances-dir", instances, "--workspace", repo)
	assertPinned(t, start, 10)
	runProcessDiscovery(t, binary, 0, &end, "resume", "--run-id", start.RunID, "--interrupt-id", start.Interrupt.InterruptID, "--resume-build")
	s := readPlanState(t, start.RunID)
	if !s.Bindings["task"].Simulated || s.Bindings["task"].Instance != "baseline" || len(s.Attempts) != 1 || s.Delivery != nil || taskText(t, start.RunID) == "" || end.Status != workflow.StatusCompleted {
		t.Fatalf("result: %+v", end)
	}
	assertWorktreeFixtureAbsent(t, filepath.Join(repo, ".csm"))
}
