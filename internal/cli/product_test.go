package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func privateFileRun(t *testing.T) string {
	t.Helper()
	binary := buildCSM(t)
	useEmptyCLIConfig(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_PLUGINS_DIR", t.TempDir())
	root := t.TempDir()
	t.Setenv("CSM_STATE_DIR", root)
	runProcessDiscovery(t, binary, 0, new(map[string]any), "run", "--run-id", "files", "--task", "deliver", "--executor", "fake")
	dir := filepath.Join(root, "files", "scratch", "task")
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	writeWorktreeFixtureFile(t, filepath.Join(dir, "sub", "report.txt"), "data")
	return dir
}

func productCommand(t *testing.T, code int, args ...string) map[string]any {
	t.Helper()
	got, exit := runCLIForBudgetTest(t, args...)
	if exit != code {
		t.Fatalf("%v: got %d, want %d: %v", args, exit, code, got)
	}
	return got
}

func TestPrivateFileDelivery(t *testing.T) {
	dir := privateFileRun(t)
	dest := filepath.Join(t.TempDir(), "output space")
	name := "sub/report.txt"
	path := filepath.Join(dir, name)
	args := []string{"runs", "export", "--run-id", "files", "--task-id", "task", "--to", dest, "--file", name}
	p := productCommand(t, 0, args...)
	assertWorktreeFixtureAbsent(t, dest)
	stale := append(args, "--apply", "--preview-digest", p["preview_digest"].(string))
	writeWorktreeFixtureFile(t, path, "edit")
	productCommand(t, 1, stale...)
	assertWorktreeFixtureAbsent(t, dest)
	if err := os.Symlink("sub", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(dir, "hard")); err != nil {
		t.Fatal(err)
	}
	productCommand(t, 1, args...)
	if err := os.Remove(filepath.Join(dir, "hard")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"sub", "link/report.txt", "../run.json", "sub/.secret", "/etc/hosts", "sub/../sub/report.txt"} {
		invalid := append([]string{}, args...)
		invalid[len(invalid)-1] = bad
		productCommand(t, 1, invalid...)
	}
	productCommand(t, 1, append(args, "--graph", "99")...)
	productCommand(t, 1, append(args, "--file", name)...)
	productCommand(t, 1, append(args, "--to", filepath.Join(dir, "leak"))...)
	writeWorktreeFixtureFile(t, filepath.Join(dir, "文档.md"), "xyz")
	args = append(args, "--file", "文档.md")
	preview := productCommand(t, 0, args...)
	apply := append(args, "--apply", "--preview-digest", preview["preview_digest"].(string))
	if got := productCommand(t, 0, apply...); got["applied"] != true {
		t.Fatal(got)
	}
	productCommand(t, 1, apply...)
	for _, d := range []string{dest, dir} {
		for file, want := range map[string]string{name: "edit", "文档.md": "xyz"} {
			if data, err := os.ReadFile(filepath.Join(d, file)); err != nil || string(data) != want {
				t.Fatalf("%s: %s %v", d, data, err)
			}
		}
	}
	if files, err := os.ReadDir(filepath.Dir(dest)); err != nil || len(files) != 1 {
		t.Fatalf("stale staging: %v", files)
	}
}

func TestStoragePreviewRechecksDataLocksAndPreservesResults(t *testing.T) {
	dir := privateFileRun(t)
	root := os.Getenv("CSM_STATE_DIR")
	path := filepath.Join(root, "files", "tasks", "task", "artifacts", "step-001-fake")
	log := filepath.Join(path, "stdout.log")
	if err := os.Symlink(filepath.Join(dir, "sub", "report.txt"), filepath.Join(path, "link")); err != nil {
		t.Fatal(err)
	}
	info := productCommand(t, 0, "storage", "usage")
	if info["bytes"].(float64) <= 0 {
		t.Fatal(info)
	}
	if len(productCommand(t, 0, "storage", "gc")["runs"].([]any)) != 0 {
		t.Fatal("no retention")
	}
	args := []string{"storage", "gc", "--older-than", "0s", "--run-id", "files"}
	p := productCommand(t, 0, args...)
	apply := append(args, "--apply", "--preview-digest", p["preview_digest"].(string))
	store, _ := storage.New(root, storage.StaticGraph)
	lock, err := store.LockRun("files")
	if err != nil {
		t.Fatal(err)
	}
	productCommand(t, 1, apply...)
	lock.Close()
	if _, err := os.Stat(log); err != nil {
		t.Fatal(err)
	}
	writeWorktreeFixtureFile(t, log, "changed")
	productCommand(t, 1, apply...)
	if got, err := os.ReadFile(log); err != nil || string(got) != "changed" {
		t.Fatal("stale preview removed log")
	}
	fresh := productCommand(t, 0, args...)
	if got := productCommand(t, 0, append(args, "--apply", "--preview-digest", fresh["preview_digest"].(string))...); got["applied"] != true {
		t.Fatal(got)
	}
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("log: %v", err)
	}
	for _, name := range []string{"link", "usage.json", "intent.json", "result.json", "exec.lock"} {
		if _, err := os.Stat(filepath.Join(path, name)); err != nil {
			t.Fatal(err)
		}
	}
	if got := productCommand(t, 0, args...); len(got["runs"].([]any)) != 0 {
		t.Fatal(got)
	}
	productCommand(t, 0, "status", "--run-id", "files", "--result", "task")
	productCommand(t, 0, "runs", "export", "--run-id", "files", "--task-id", "task", "--to", filepath.Join(t.TempDir(), "out"), "--file", "sub/report.txt")
}

func TestStorageOnlyRetiresMergedRefs(t *testing.T) {
	f := newPlanFixture(t)
	v := f.resume(0, f.start(10, "retire"), "approve")
	args := []string{"storage", "gc", "--run-id", v.ID, "--merged-into", "main", "--older-than", "0s"}
	productCommand(t, 1, args...)
	landCall(t, 0, v.ID, "--apply", "--expected-head", v.Base, "--commit", v.Delivery.FinalCommit, "--cleanup")
	worktreeFixtureGit(t, f.repo, "branch", "csm/manual")
	p := productCommand(t, 0, args...)
	if len(p["runs"].([]any)) != 1 {
		t.Fatal(p)
	}
	refs := p["runs"].([]any)[0].(map[string]any)["git"].(map[string]any)["refs"].(map[string]any)
	if refs["refs/heads/"+v.Delivery.Branch] != v.Delivery.FinalCommit {
		t.Fatal(refs)
	}
	apply := append(args, "--apply", "--preview-digest", p["preview_digest"].(string))
	worktreeFixtureGit(t, f.repo, "commit", "--allow-empty", "-m", "external")
	productCommand(t, 1, apply...)
	p = productCommand(t, 0, args...)
	productCommand(t, 0, append(args, "--apply", "--preview-digest", p["preview_digest"].(string))...)
	names := worktreeFixtureGit(t, f.repo, "for-each-ref", "--format=%(refname)", "refs/heads/", "refs/csm/")
	if !strings.Contains(names, "refs/heads/csm/manual") || strings.Contains(names, "refs/heads/"+v.Delivery.Branch) {
		t.Fatal(names)
	}
	productCommand(t, 0, "runs", "verification", "--run-id", v.ID)
	productCommand(t, 0, "runs", "diff", "--run-id", v.ID)
	productCommand(t, 0, "status", "--run-id", v.ID)
}

func TestNestedExecutorCannotRunOrChangeState(t *testing.T) {
	t.Setenv(cepp.ExecLockEnv, "3")
	root := filepath.Join(t.TempDir(), "runs")
	t.Setenv("CSM_STATE_DIR", root)
	t.Setenv("CSM_PLUGINS_DIR", t.TempDir())
	for _, args := range [][]string{{"run", "--task", "child", "--executor", "fake"}, {"storage", "gc"}, {"runs", "cleanup", "--run-id", "files"}, {"instances", "create", "--name", "x", "--executor", "fake"}} {
		got := productCommand(t, 1, args...)
		if got["error"].(map[string]any)["code"] != "nested_execution" {
			t.Fatal(got)
		}
	}
	productCommand(t, 0, "version")
	productCommand(t, 0, "storage", "usage")
	assertWorktreeFixtureAbsent(t, root)
}

func TestExportLastPrivateWorkspaceOwner(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = nil
	first := f.call(10, "run", "--hold", "--plan", writeResponseFile(t, `{"version":3,"tasks":[{"id":"author","executor":"fake","task":"draft"},{"id":"index","executor":"fake","task":"index"}]}`))
	for _, call := range f.probe.calls {
		writeWorktreeFixtureFile(t, filepath.Join(call.Workspace, "notes.txt"), "draft")
	}
	args := []string{"runs", "export", "--run-id", first.ID, "--file", "notes.txt", "--to", filepath.Join(t.TempDir(), "notes"), "--graph", "1", "--task-id"}
	productCommand(t, 1, append(args, "index")...)
	second := f.nextGraph(10, first, `[{"id":"author","task":"revise","executor":"fake","imports":[{"graph_id":1,"node_id":"author","kind":"result","version":1,"session":"require"}]}]`)
	writeWorktreeFixtureFile(t, filepath.Join(f.probe.calls[2].Workspace, "notes.txt"), "revision")
	f.finish(0, second)
	productCommand(t, 1, append(args, "author")...)
	productCommand(t, 0, append(args, "index")...)
	args[len(args)-2] = "2"
	productCommand(t, 0, append(args, "author")...)
}
