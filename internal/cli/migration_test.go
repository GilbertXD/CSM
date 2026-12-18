package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func graphProcess(t *testing.T, binary string, args ...string) (workflow.RunResult, int) {
	t.Helper()
	var out, diag bytes.Buffer
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Stdout = &out
	cmd.Stderr = &diag
	code := processExitCode(t, cmd.Run())
	checkDiagnosticPrefix(t, diag.String(), "[CSM] ", false, true)
	var v workflow.RunResult
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatal(err, out.String())
	}
	return v, code
}

func readPlanState(t *testing.T, id string) planState {
	t.Helper()
	var h storage.PlanHeader
	var s planState
	if err := json.Unmarshal(readExecutorFile(t, filepath.Join(os.Getenv("CSM_STATE_DIR"), id, "run.json")), &h); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(h.State, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func boundRequest(t *testing.T, path string, req *workflow.RunRequest) error {
	s := readPlanState(t, filepath.Base(filepath.Dir(path)))
	*req = s.Requests["task"]
	return nil
}

func assertPinned(t *testing.T, v workflow.RunResult, code int) {
	t.Helper()
	if code != 10 || v.Status != workflow.StatusInterrupted || v.Interrupt == nil || v.Interrupt.InterruptID == "" || string(v.Interrupt.Kind) != "task_ready" {
		t.Fatalf("pin: %d %s %+v", code, v.Status, v.Error)
	}
	s := readPlanState(t, v.RunID)
	if len(s.Attempts) != 0 || s.Revision != 1 || s.Interrupt.ID != v.Interrupt.InterruptID || s.Schema != storage.StaticSchema || len(s.Requests) != 1 {
		t.Fatal("invalid pinned state")
	}
}

func assertReview(t *testing.T, v workflow.RunResult, code, graph, resumes int) {
	t.Helper()
	if code != 10 || v.Status != workflow.StatusInterrupted || v.Interrupt == nil || v.Interrupt.Kind != workflow.InterruptReviewRequired || v.ResumeCount != resumes {
		t.Fatalf("review: %d %s %+v, resumes=%d error=%+v", code, v.Status, v.Interrupt, v.ResumeCount, v.Error)
	}
	s := readPlanState(t, v.RunID)
	if s.Revision != graph || s.Interrupt.Commit == "" || s.Interrupt.ID != v.Interrupt.InterruptID || s.Delivery != nil || len(s.Checks) == 0 || s.Checks[len(s.Checks)-1].Passed == nil || !*s.Checks[len(s.Checks)-1].Passed {
		t.Fatalf("invalid review: %+v", s.Interrupt)
	}
}

func taskText(t *testing.T, id string) string {
	t.Helper()
	var out bytes.Buffer
	var v struct{ Text string }
	if Run(t.Context(), []string{"status", "--run-id", id, "--result", "task"}, &out, &out) != 0 || json.Unmarshal(out.Bytes(), &v) != nil {
		t.Fatal(out.String())
	}
	return v.Text
}

func treeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[path] = fingerprint(data)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

func updatedPlan(t *testing.T, s planState) string {
	t.Helper()
	s.Plan.Tasks[0].Task += " with an additional test"
	b, err := json.Marshal(s.Plan)
	if err != nil {
		t.Fatal(err)
	}
	return writeResponseFile(t, string(b))
}

// A12. Exercise the actual CLI and compare every file in the legacy store.
func TestLegacyReadOnlyMatrix(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CSM_STATE_DIR", root)
	useEmptyCLIConfig(t)
	if err := os.CopyFS(root, os.DirFS("testdata/legacy")); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() {
			return os.Chmod(path, 0700)
		}
		return os.Chmod(path, 0600)
	}); err != nil {
		t.Fatal(err)
	}
	binary := buildCSM(t)
	before := treeSnapshot(t, root)
	var list storage.RunListResult
	runProcessDiscovery(t, binary, 0, &list, "runs", "list")
	if list.Total != 6 {
		t.Fatalf("legacy entries: %+v", list)
	}
	for i := 12; i <= 16; i++ {
		id := fmt.Sprintf("demo%d", i)
		for _, cmd := range [][]string{{"status"}, {"runs", "inspect"}} {
			var v map[string]any
			runProcessDiscovery(t, binary, 0, &v, append(cmd, "--run-id", id)...)
			if v["run_id"] != id || v["status"] == nil || v["storage_schema_version"] != float64(i) {
				t.Fatalf("wrong identity %s %v", id, v["storage_schema_version"])
			}
		}
		for _, cmd := range [][]string{{"resume", "--interrupt-id=previous", "--abort"}, {"runs", "recover", "--abort"}, {"runs", "recover", "--to-pause"}, {"runs", "cleanup"}, {"cancel", "--graph=1", "--target=api", "--attempt=1"}} {
			var failed struct{ Error *workflow.ErrorInfo }
			runProcessDiscovery(t, binary, 1, &failed, append(cmd, "--run-id", id)...)
			if failed.Error == nil || failed.Error.Code == "" {
				t.Fatalf("missing rejection: %v", cmd)
			}
		}
	}
	runProcessDiscovery(t, binary, 1, new(map[string]any), "status", "--run-id", "broken")
	if !reflect.DeepEqual(before, treeSnapshot(t, root)) {
		t.Fatal("legacy contents changed")
	}
}

func TestCrossProcessP2(t *testing.T) {
	binary := buildCSM(t)
	run := newProcessRun(t, binary)
	pending, code := run.run(t, "--plan", "external")
	if code != 10 || pending.Interrupt == nil || pending.Interrupt.Kind != "plan_required" {
		t.Fatal(pending.Error)
	}
	before := run.files(t)
	for _, opts := range [][]string{{"--plan-file", writeResponseFile(t, `{"version":3,"tasks":[]}`)}, {"--plan-json", "{}"}, {"--decision=approve", "--summary=x"}} {
		_, code = run.resume(t, pending.Interrupt.InterruptID, opts...)
		if code != 1 {
			t.Fatal(code)
		}
		run.checkFiles(t, before)
	}
	opts := []string{"--plan-file", "testdata/ordinary.json"}
	result, code := run.resume(t, pending.Interrupt.InterruptID, opts...)
	assertProcessTerminal(t, result, code, 0, workflow.StatusCompleted)
	if taskText(t, run.id) == "" || len(readPlanState(t, run.id).Attempts) != 1 {
		t.Fatal("missing task")
	}
	before = run.files(t)
	_, code = run.resume(t, pending.Interrupt.InterruptID, opts...)
	if code != 1 {
		t.Fatal("duplicate approval")
	}
	run.checkFiles(t, before)
}

func TestCrossProcessP3(t *testing.T) {
	binary := buildCSM(t)
	run := newProcessRun(t, binary)
	work := t.TempDir()
	v, code := run.run(t, "--workspace", work, "--workspace-mode=direct", "--executor=fake")
	assertProcessTerminal(t, v, code, 0, workflow.StatusCompleted)
	dir := filepath.Join(run.stateDir, run.id, "tasks", "task", "artifacts", "step-001-fake")
	assertIntent(t, processRun{id: "task"}, work, dir, "step-001-fake", 1, workflow.ExecutionModeBuild, workflow.SessionActionNew, "")
	files := readExecutorArtifacts(t, dir)
	if len(files["intent.json"]) == 0 || len(files["stdout.log"]) == 0 {
		t.Fatalf("missing execution files %v", maps.Keys(files))
	}
	for name := range files {
		assertExecutorFileMode(t, filepath.Join(dir, name), 0600)
	}
}

func TestCrossProcessP4(t *testing.T) {
	binary := buildCSM(t)
	run := newProcessRun(t, binary)
	first := run.pauseBeforeTask(t, "--executor=fake")
	store, e := storage.New(run.stateDir, storage.StaticGraph)
	if e != nil {
		t.Fatal(e)
	}
	lock, e := store.LockRun(run.id)
	if e != nil {
		t.Fatal(e)
	}
	before := run.files(t)
	_, code := run.resume(t, first.Interrupt.InterruptID, "--resume-build")
	if code != 1 {
		t.Fatal("lock ignored")
	}
	run.checkFiles(t, before)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(run.stateDir, run.id, "run.json")
	original := readExecutorFile(t, path)
	corrupt := bytes.Replace(original, []byte("Implement the requested change"), []byte("replaced after approval"), 1)
	if bytes.Equal(original, corrupt) {
		t.Fatal("fixture")
	}
	if e = os.WriteFile(path, corrupt, 0600); e != nil {
		t.Fatal(e)
	}
	_, code = run.resume(t, first.Interrupt.InterruptID, "--resume-build")
	if code != 1 || !bytes.Equal(corrupt, readExecutorFile(t, path)) {
		t.Fatal("corrupt state accepted or edited")
	}
}

func TestCLIRunsInspectMultiStep(t *testing.T) {
	binary := buildCSM(t)
	run := newProcessRun(t, binary)
	repo, base := initWorktreeFixtureRepo(t)
	v, c := run.run(t, "--workspace", repo, "--verify-cmd=true")
	assertReview(t, v, c, 1, 0)
	first := v.Interrupt.InterruptID
	v, c = run.resume(t, first, "--decision=revise", "--target=task", "--summary=revise", "--feedback=test again")
	assertReview(t, v, c, 1, 1)
	var x, y planView
	runProcessDiscovery(t, binary, 0, &x, "status", "--run-id", run.id)
	runProcessDiscovery(t, binary, 0, &y, "runs", "inspect", "--run-id", run.id)
	if !reflect.DeepEqual(x, y) || len(x.Attempts) != 2 || x.Attempts[1].Round != 2 || len(x.Versions["task"]) != 2 || x.Attempts[1].Session != "new" {
		t.Fatal("inconsistent task history")
	}
	if _, c := run.resume(t, first, "--decision=approve", "--summary=stale"); c != 1 {
		t.Fatal("replayed approval")
	}
	var hist struct{ Text string }
	runProcessDiscovery(t, binary, 0, &hist, "status", "--run-id", run.id, "--result=task", "--result-version=1")
	if hist.Text == "" {
		t.Fatal("lost first version")
	}
	done, c := run.resume(t, v.Interrupt.InterruptID, "--decision=approve", "--summary=checked")
	assertProcessTerminal(t, done, c, 0, workflow.StatusCompleted)
	s := readPlanState(t, run.id)
	if len(s.Attempts) != 2 || s.Delivery == nil || s.Delivery.FinalCommit != s.Delivery.VerifiedCommit || s.Delivery.FinalCommit != s.Results["task"].Commit || worktreeFixtureGit(t, repo, "rev-parse", "HEAD") != base {
		t.Fatal("unexpected delivery")
	}
}

func TestCrossProcessP7aWorktrees(t *testing.T) {
	binary := buildCSM(t)
	run := newProcessRun(t, binary)
	repo, base := initWorktreeFixtureRepo(t)
	v, c := run.run(t, "--workspace", repo, "--verify-cmd=true")
	assertReview(t, v, c, 1, 0)
	tree := readPlanState(t, run.id).Trees[0]
	if len(tree.Refs) != 1 || tree.Head != base || tree.Spec.WorktreePath == repo {
		t.Fatal(tree)
	}
	ref := tree.Refs[0].Ref
	args := []string{"runs", "cleanup", "--run-id", run.id}
	runProcessDiscovery(t, binary, 1, new(map[string]any), args...)
	reject := func() {
		t.Helper()
		before := run.files(t)
		if _, c := run.resume(t, v.Interrupt.InterruptID, "--decision=approve", "--summary=test"); c != 1 {
			t.Fatal("approval accepted")
		}
		run.checkFiles(t, before)
	}
	worktreeFixtureGit(t, repo, "update-ref", "-d", ref)
	reject()
	worktreeFixtureGit(t, repo, "update-ref", ref, tree.Head)
	path := filepath.Join(tree.Spec.WorktreePath, "foreign.txt")
	writeWorktreeFixtureFile(t, path, "unreviewed")
	reject()
	worktreeFixtureGit(t, tree.Spec.WorktreePath, "add", "foreign.txt")
	worktreeFixtureGit(t, tree.Spec.WorktreePath, "commit", "-qm", "drift")
	reject()
	worktreeFixtureGit(t, tree.Spec.WorktreePath, "reset", "--hard", tree.Head)
	done, c := run.resume(t, v.Interrupt.InterruptID, "--decision=approve", "--summary=ok")
	assertProcessTerminal(t, done, c, 0, workflow.StatusCompleted)
	if worktreeFixtureGit(t, repo, "rev-parse", "HEAD") != base {
		t.Fatal("source changed")
	}
	runProcessDiscovery(t, binary, 1, new(map[string]any), append(args, "--discard-dirty")...)
	for range 2 {
		runProcessDiscovery(t, binary, 0, new(map[string]any), args...)
	}
	assertWorktreeFixtureAbsent(t, tree.Spec.WorktreePath)
	worktreeFixtureGit(t, repo, "gc", "--prune=now")
	if worktreeFixtureGit(t, repo, "rev-parse", ref) != base || taskText(t, run.id) == "" {
		t.Fatal("history lost")
	}
}

func TestCrossProcessP7bCommandVerification(t *testing.T) {
	binary := buildCSM(t)
	run := newProcessRun(t, binary)
	repo, base := initWorktreeFixtureRepo(t)
	v, c := run.run(t, "--workspace", repo, "--verify-cmd=false", "--max-verify-reworks=0")
	assertProcessTerminal(t, v, c, 2, workflow.StatusMaxStepsExceeded)
	var reports struct{ Reports []workflow.VerificationReport }
	runProcessDiscovery(t, binary, 0, &reports, "runs", "verification", "--run-id", run.id)
	s := readPlanState(t, run.id)
	if len(reports.Reports) != 1 || reports.Reports[0].Passed || reports.Reports[0].VerifiedCommit != base || !reports.Reports[0].GitCommitBound || s.Delivery != nil || len(s.Attempts) != 1 {
		t.Fatal("failed check was not bound")
	}
	var reportPath string
	err := filepath.WalkDir(filepath.Join(run.stateDir, run.id), func(path string, d os.DirEntry, e error) error {
		if e == nil && d.Type().IsRegular() && bytes.Contains(readExecutorFile(t, path), []byte(`"verified_commit"`)) && filepath.Base(path) != "run.json" {
			reportPath = path
		}
		return e
	})
	if err != nil || reportPath == "" {
		t.Fatal("missing report", err)
	}
	if err := os.WriteFile(reportPath, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	var failure struct{ Error *workflow.ErrorInfo }
	runProcessDiscovery(t, binary, 1, &failure, "runs", "verification", "--run-id", run.id)
	if failure.Error == nil || failure.Error.Code != "verification_integrity_error" {
		t.Fatal(failure.Error)
	}
}

func TestCrossProcessP7cBuilderFaults(t *testing.T) {
	binary := buildCSM(t)
	for _, scenario := range []string{"protocol_error_always", "transient_tls_then_pass", "dirty_paused_limit_then_pass", "permanent_auth_error", "protocol_error"} {
		t.Run(scenario, func(t *testing.T) {
			run := newProcessRun(t, binary)
			repo, base := initWorktreeFixtureRepo(t)
			v, c := run.run(t, "--workspace", repo, "--workspace-mode=worktree", "--executor-config", fmt.Sprintf(`{"scenario":%q}`, scenario))
			s := readPlanState(t, run.id)
			if s.Delivery != nil || worktreeFixtureGit(t, repo, "rev-parse", "HEAD") != base {
				t.Fatal("bad delivery")
			}
			switch scenario {
			case "protocol_error":
				assertProcessTerminal(t, v, c, 2, workflow.StatusMaxStepsExceeded)
				if len(s.Attempts) != 2 || s.Attempts[1].Session != "new" || s.Attempts[1].Round != 1 || s.Used["task"].Protocol != 1 {
					t.Fatal(s.Attempts)
				}
			case "permanent_auth_error":
				assertProcessTerminal(t, v, c, 1, workflow.StatusFailed)
				if len(s.Attempts) != 1 {
					t.Fatal(s.Attempts)
				}
			default:
				if len(s.Attempts) != 1 || c != 10 || s.Interrupt == nil || s.Interrupt.Kind != "uncertain_effects" {
					t.Fatal(s.Attempts, s.Interrupt, c)
				}
				file := filepath.Join(s.Trees[0].Spec.WorktreePath, "failed-edit.txt")
				before := readExecutorFile(t, file)
				if _, c = run.resume(t, s.Interrupt.ID, "--resume-build"); c != 1 || !bytes.Equal(before, readExecutorFile(t, file)) {
					t.Fatal("unsafe replay")
				}
				done, c := run.resume(t, s.Interrupt.ID, "--abort")
				assertProcessTerminal(t, done, c, 2, workflow.StatusAborted)
				args := []string{"runs", "cleanup", "--run-id", run.id}
				runProcessDiscovery(t, binary, 1, new(map[string]any), args...)
				runProcessDiscovery(t, binary, 0, new(map[string]any), append(args, "--discard-dirty")...)
				assertWorktreeFixtureAbsent(t, file)
			}
		})
	}
}
