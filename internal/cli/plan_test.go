package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// Observe real Execute calls independently of the scheduler's task history.
type planProbe struct {
	executor.Executor
	mu           sync.Mutex
	calls        []executor.ExecuteRequest
	active, peak int
	overlap      chan struct{}
	write        func(string, int, executor.ExecuteRequest) error
}

func (p *planProbe) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	p.mu.Lock()
	p.calls = append(p.calls, req)
	n := len(p.calls)
	p.active++
	if p.active > p.peak {
		p.peak = p.active
		if p.peak == 2 && p.overlap != nil {
			close(p.overlap)
		}
	}
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.active--; p.mu.Unlock() }()
	if p.overlap != nil {
		select {
		case <-p.overlap:
		case <-time.After(5 * time.Second):
			return executor.ExecuteResult{}, fmt.Errorf("sibling did not start")
		}
	}
	module := "client"
	if strings.Contains(req.Prompt, "Task ID: api\n") {
		module = "server"
	}
	if p.write != nil {
		if err := p.write(module, n, req); err != nil {
			return executor.ExecuteResult{}, err
		}
	}
	return p.Executor.Execute(ctx, req)
}

func writeModule(name string, _ int, req executor.ExecuteRequest) error {
	dir := filepath.Join(req.Workspace, name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if strings.Contains(req.Prompt, "review_rework") {
		if err := os.WriteFile(filepath.Join(dir, "revision"), []byte("reviewed"), 0600); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "value.txt"), []byte("ready\n"), 0600)
}

type planFixture struct {
	t               *testing.T
	repo, instances string
	p               workflow.TaskPlan
	probe           *planProbe
}

func newPlanFixture(t *testing.T) *planFixture {
	repo := orchestrationRepo(t)
	p, err := readTaskPlan("testdata/orchestration/plan.json")
	if err != nil {
		t.Fatal(err)
	}
	for i := range p.Tasks[:2] {
		p.Tasks[i].Instance = ""
		p.Tasks[i].Executor = "fake"
	}
	return &planFixture{t: t, repo: repo, instances: filepath.Join(t.TempDir(), "instances"), p: p, probe: &planProbe{Executor: fake.New(fake.Config{}), write: writeModule}}
}

func (f *planFixture) call(code int, args ...string) planView {
	f.t.Helper()
	reg := registry.New()
	registration := fake.Registration()
	registration.Build = func(json.RawMessage, registry.BuildOptions) (executor.Executor, error) { return f.probe, nil }
	if err := reg.Register(registration); err != nil {
		f.t.Fatal(err)
	}
	var out, diag bytes.Buffer
	got := RunWithRegistry(f.t.Context(), reg, args, &out, &diag)
	if got != code {
		f.t.Fatalf("%v: code %d, want %d: %.5000s, %.1000s", args, got, code, out.String(), diag.String())
	}
	var v planView
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (f *planFixture) start(code int, id string, extra ...string) planView {
	f.t.Helper()
	data, err := json.Marshal(f.p)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.call(code, append([]string{"run", "--plan", writeResponseFile(f.t, string(data)), "--verify-spec", "testdata/orchestration/checks.json", "--run-id", id, "--workspace", f.repo, "--instances-dir", f.instances}, extra...)...)
}

func (f *planFixture) resume(code int, old planView, decision string, options ...string) planView {
	f.t.Helper()
	return f.call(code, append([]string{"resume", "--run-id", old.ID, "--interrupt-id", old.Interrupt.ID, "--decision", decision, "--summary", "review evidence"}, options...)...)
}

func TestTaskPlanPreflight(t *testing.T) {
	f := newPlanFixture(t)
	v := f.start(0, "preview", "--dry-run")
	if len(v.Groups) != 4 || len(v.Groups[0]) != 2 {
		t.Fatalf("groups %v", v.Groups)
	}
	f.p.Verification.Checks[0].Depends = []string{"integration-tests"}
	f.start(1, "cycle")
	f.p.Verification.Checks[0].Depends = nil
	f.p.Verification.Checks[0].Targets = []string{"unknown"}
	f.start(1, "target")
	f.p.Verification.Checks[0].Targets = []string{"api"}
	f.p.Tasks[0].RequireNetworkIsolation = true
	f.start(1, "unsupported")
	f.p.Tasks[0].RequireNetworkIsolation = false
	f.p.Tasks[0].Instance = "dev"
	f.start(1, "conflict")
	if len(f.probe.calls) != 0 || strings.Count(worktreeFixtureGit(t, f.repo, "worktree", "list", "--porcelain"), "worktree ") != 1 {
		t.Fatal("preflight side effects")
	}
	assertWorktreeFixtureAbsent(t, os.Getenv("CSM_STATE_DIR"))
}

func TestTaskPlanParallelReviewRollback(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.overlap = make(chan struct{})
	first := f.start(10, "parallel")
	if first.Interrupt.Kind != "review_required" || f.probe.peak != 2 || len(first.Checks) != 3 {
		t.Fatal("missing barrier or independent verification")
	}
	f.resume(1, first, "revise", "--target", "api", "--feedback", "test", "--rollback-to", "cp-999")
	second := f.resume(10, first, "revise", "--target", "api", "--feedback", "include revision", "--rollback-to", "base")
	if len(f.probe.calls) != 3 || f.probe.calls[2].Session.Action != "new" || !strings.Contains(f.probe.calls[2].Prompt, "include revision") {
		t.Fatalf("bad directed repair: %d", len(f.probe.calls))
	}
	if second.Results["client"].Commit != first.Results["client"].Commit || second.Interrupt.Commit == first.Interrupt.Commit {
		t.Fatal("incorrect invalidation")
	}
	tree := second.Trees[second.Results["api"].Source]
	if worktreeFixtureGit(t, tree.Spec.WorktreePath, "rev-parse", "HEAD^") != first.Base {
		t.Fatal("wrong rollback parent")
	}
	var ids []string
	for _, check := range second.Checks[3:] {
		ids = append(ids, check.ID)
	}
	if !slices.Equal(ids, []string{"api-tests", "integration-tests", "client-tests"}) {
		t.Fatal(ids)
	}
	f.resume(1, first, "approve")
	f.call(1, "runs", "cleanup", "--run-id", first.ID)
	end := f.resume(0, second, "approve")
	if end.Delivery == nil || end.Delivery.FinalCommit != second.Interrupt.Commit || len(f.probe.calls) != 3 {
		t.Fatal("unbound delivery")
	}
	if worktreeFixtureGit(t, f.repo, "rev-parse", "HEAD") != first.Base {
		t.Fatal("changed original checkout")
	}
	f.call(0, "runs", "cleanup", "--run-id", first.ID)
	f.call(0, "runs", "verification", "--run-id", first.ID)
}

func TestTaskPlanLastSlot(t *testing.T) {
	f := newPlanFixture(t)
	f.p.Budgets.Run.MaxAttempts = 1
	v := f.start(2, "last")
	if len(f.probe.calls) != 1 || len(v.Attempts) != 1 || v.Delivery != nil {
		t.Fatal("oversubscribed")
	}
}

func TestTaskPlanInstanceAndEvidence(t *testing.T) {
	f := newPlanFixture(t)
	f.call(0, "instances", "create", "--instances-dir", f.instances, "--name", "dev", "--executor", "fake", "--model", "original")
	for i := range f.p.Tasks[:2] {
		f.p.Tasks[i].Executor = ""
		f.p.Tasks[i].Instance = "dev"
	}
	v := f.start(10, "instance")
	f.call(0, "instances", "update", "dev", "--instances-dir", f.instances, "--model", "updated", "--description", "changed")
	if got := f.start(0, "fresh", "--dry-run").Bindings["api"].Resolution.Policy.Model; got != "updated" {
		t.Fatal(got)
	}
	next := f.resume(10, v, "revise", "--target", "api", "--feedback", "issue")
	if f.probe.calls[2].Policy.Model != "original" {
		t.Fatal("preset leaked into paused run")
	}
	ref := next.Results["verify"].Reports[0]
	writeWorktreeFixtureFile(t, filepath.Join(os.Getenv("CSM_STATE_DIR"), v.ID, "artifacts", ref.VerifyID, "report.json"), "{}")
	f.resume(1, next, "approve")
	f.call(1, "runs", "verification", "--run-id", v.ID)
}

func TestTaskPlanVerifyRepairs(t *testing.T) {
	f := newPlanFixture(t)
	f.p.MaxParallel = 1
	f.p.Budgets.Run.MaxAttempts = 5
	f.p.Budgets.PerTask.Verify = 3
	f.p.Verification.Checks[2].Targets = []string{"api"}
	n := 0
	f.probe.write = func(name string, i int, req executor.ExecuteRequest) error {
		if err := writeModule(name, i, req); err != nil {
			return err
		}
		if name == "server" {
			n++
			if n < 4 {
				// Move the first difference forward on every repair. Identical failures pause.
				return os.WriteFile(filepath.Join(req.Workspace, name, "value.txt"), []byte("ready"[:n]+"!\n"), 0600)
			}
		}
		return nil
	}
	v := f.start(10, "repairs")
	var actions []executor.SessionAction
	for _, req := range f.probe.calls {
		if strings.Contains(req.Prompt, "Task ID: api\n") {
			actions = append(actions, req.Session.Action)
		}
	}
	if !slices.Equal(actions, []executor.SessionAction{"new", "continue", "continue", "new"}) || v.Used["api"].Verify != 3 {
		t.Fatalf("sessions %v quotas %v", actions, v.Used)
	}
	if len(v.Checks) != 12 || v.Checks[5].Reason != "omitted_by_scope" || v.Checks[5].Passed != nil || v.Checks[11].ID != "client-tests" {
		t.Fatalf("unexpected check order: %+v", v.Checks)
	}
}

func TestTaskPlanChallengeAndCommandRevision(t *testing.T) {
	f := newPlanFixture(t)
	first := f.start(10, "challenge")
	challenge := func(code int, old planView, data string) planView {
		return f.call(code, "resume", "--run-id", old.ID, "--interrupt-id", old.Interrupt.ID, "--target", "api", "--challenge-file", writeResponseFile(t, data))
	}
	challenge(1, first, `{"task_id":"api","plan_revision":1,"claim":"missing evidence"}`)
	body := `{"task_id":"api","plan_revision":1,"claim":"contract unclear","proposal":"clarify","evidence":["contract.md line 1"],"impact":["api"]}`
	c := challenge(10, first, body)
	if c.Interrupt.Kind != "plan_challenge" {
		t.Fatal(c.Interrupt)
	}
	rejected := f.resume(10, c, "reject")
	if rejected.Revision != 1 || len(f.probe.calls) != 2 {
		t.Fatal("reject spent budget or reran a Builder")
	}
	dup := challenge(10, rejected, body)
	if dup.Interrupt.Kind != "challenge_evidence_required" {
		t.Fatal(dup.Interrupt)
	}
	f.resume(1, dup, "replan")
	v := f.resume(10, dup, "reject")
	checks, err := os.ReadFile("testdata/orchestration/checks.json")
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(checks), `"cmp","server/value.txt"`, `"cmp","-s","server/value.txt"`, 1)
	plan, _ := json.Marshal(f.p)
	revised := f.resume(10, v, "replan", "--plan-file", writeResponseFile(t, string(plan)), "--verify-spec", writeResponseFile(t, changed))
	if revised.Revision != 2 || len(f.probe.calls) != 2 || len(revised.Checks) != 4 || revised.Checks[3].ID != "integration-tests" {
		t.Fatalf("revision %d calls %d checks %v", revised.Revision, len(f.probe.calls), revised.Checks)
	}
	f.resume(1, v, "replan", "--plan-file", writeResponseFile(t, string(plan)))
	f.resume(0, revised, "approve")
}

func TestTaskPlanConflict(t *testing.T) {
	f := newPlanFixture(t)
	for i := range f.p.Tasks[:2] {
		f.p.Tasks[i].Outputs = []string{"same.txt"}
	}
	f.probe.write = func(name string, i int, req executor.ExecuteRequest) error {
		return os.WriteFile(filepath.Join(req.Workspace, "same.txt"), []byte(name), 0600)
	}
	v := f.start(10, "conflict")
	if v.Interrupt.Kind != "merge_conflict" || len(v.Checks) > 0 || v.Delivery != nil {
		t.Fatal(v.Interrupt)
	}
	for _, id := range []string{"api", "client"} {
		res := v.Results[id]
		if worktreeFixtureGit(t, v.Trees[res.Source].Spec.WorktreePath, "rev-parse", "HEAD") != res.Commit {
			t.Fatal("branch lost")
		}
	}
	f.resume(1, v, "approve")
}

func TestTaskPlanCrashBoundaries(t *testing.T) {
	f := newPlanFixture(t)
	v := f.start(10, "crash")
	store, err := storage.New(os.Getenv("CSM_STATE_DIR"), storage.PlanGraph)
	if err != nil {
		t.Fatal(err)
	}
	crash := func(unknown bool) {
		lock, err := store.LockRun(v.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		h, err := store.ReadPlan(v.ID)
		if err != nil {
			t.Fatal(err)
		}
		var state planState
		if err = json.Unmarshal(h.State, &state); err != nil {
			t.Fatal(err)
		}
		h.Status = workflow.StatusRunning
		state.Status = h.Status
		state.Interrupt = nil
		delete(state.Results, "review")
		if unknown {
			state.Attempts[1].Finished = time.Time{}
		}
		if err = store.SavePlan(h, state); err != nil {
			t.Fatal(err)
		}
	}
	crash(false)
	recovered := f.call(0, "runs", "recover", "--run-id", v.ID, "--to-pause")
	resumed := f.call(10, "resume", "--run-id", v.ID, "--interrupt-id", recovered.Interrupt.ID, "--resume-build")
	if resumed.Interrupt.Kind != "review_required" || len(f.probe.calls) != 2 {
		t.Fatal("replayed confirmed work")
	}
	crash(true)
	unknown := f.call(1, "runs", "recover", "--run-id", v.ID, "--to-pause")
	if unknown.Status != workflow.StatusFailed || unknown.Error == nil || unknown.Error.Code != "publication_integrity" {
		t.Fatal(unknown.Interrupt)
	}
	f.call(1, "resume", "--run-id", v.ID, "--interrupt-id", recovered.Interrupt.ID, "--resume-build")
	if len(f.probe.calls) != 2 {
		t.Fatal("replayed unconfirmed work")
	}
}

func TestTaskPlanExternalPlanner(t *testing.T) {
	f := newPlanFixture(t)
	pending := f.call(10, "run", "--plan", "external", "--task", "implement the contract", "--run-id", "external", "--workspace", f.repo, "--verify-spec", "testdata/orchestration/checks.json")
	if len(f.probe.calls) != 0 || pending.Interrupt.Kind != "plan_required" {
		t.Fatal(pending.Interrupt)
	}
	data, _ := json.Marshal(f.p)
	args := []string{"resume", "--run-id", pending.ID, "--interrupt-id", pending.Interrupt.ID, "--plan-file", writeResponseFile(t, string(data))}
	v := f.call(10, args...)
	f.call(1, args...)
	if v.Interrupt.Kind != "review_required" || len(f.probe.calls) != 2 {
		t.Fatal("external plan was not applied exactly once")
	}
}

func TestTaskPlanSerialHandoff(t *testing.T) {
	f := newPlanFixture(t)
	f.p.MaxParallel = 1
	f.p.Tasks[1].Depends = []string{"api"}
	f.p.Tasks[1].Inputs = []string{"server/value.txt"}
	f.p.Tasks = slices.Delete(f.p.Tasks, 2, 3)
	f.p.Tasks[2].Depends = []string{"client"}
	f.p.Tasks[3].Depends = []string{"client", "verify"}
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if name == "client" {
			b, err := os.ReadFile(filepath.Join(req.Workspace, "server", "value.txt"))
			if err != nil || string(b) != "ready\n" {
				return fmt.Errorf("missing handoff")
			}
		}
		return writeModule(name, n, req)
	}
	v := f.start(10, "handoff")
	next := f.resume(10, v, "revise", "--target", "api", "--feedback", "include revision")
	if len(f.probe.calls) != 3 || next.Interrupt.Commit == v.Interrupt.Commit {
		t.Fatalf("expected retained client outputs on new baseline: %d", len(f.probe.calls))
	}
	dir := next.Trees[next.Results["client"].Source].Spec.WorktreePath
	if _, err := os.Stat(filepath.Join(dir, "server", "revision")); err != nil {
		t.Fatal(err)
	}
	if f.probe.calls[0].Dirs.SessionDataDir == f.probe.calls[1].Dirs.SessionDataDir {
		t.Fatal("session crossed task boundary")
	}
	f.resume(0, next, "approve")
}

// A plan may specify ownership only in the task text. An upstream revision
// then invalidates the consumer because it depends on the entire commit.
func TestTaskPlanImplicitScopeAfterRepair(t *testing.T) {
	f := newPlanFixture(t)
	f.p.Tasks[1].Depends = []string{"api"}
	f.p.Tasks[1].Inputs, f.p.Tasks[1].Outputs = nil, nil
	f.p.Tasks = slices.Delete(f.p.Tasks, 2, 3)
	f.p.Tasks[2].Depends = []string{"client"}
	f.p.Tasks[3].Depends = []string{"client", "verify"}
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if name == "server" && n == 3 {
			cache := filepath.Join(req.Workspace, "__pycache__")
			if err := os.Mkdir(cache, 0700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(cache, "db.cpython-314.pyc"), []byte("bytecode"), 0600); err != nil {
				return err
			}
		}
		return writeModule(name, n, req)
	}
	v := f.start(10, "implicit-scope")
	next := f.resume(10, v, "revise", "--target", "api", "--feedback", "include revision")
	if len(f.probe.calls) != 4 || next.Interrupt.Kind != "review_required" || next.Interrupt.Commit == v.Interrupt.Commit {
		t.Fatal("expected a new verified downstream commit")
	}
	for _, i := range []int{1, 3} {
		prompt := f.probe.calls[i].Prompt
		if strings.Contains(prompt, "Output scope []") || strings.Contains(prompt, "only in the declared output scope") ||
			!strings.Contains(prompt, "task description") || !strings.Contains(prompt, "client/value.txt") ||
			!strings.Contains(prompt, next.Attempts[i-1].Commit) {
			t.Fatalf("misleading handoff on dispatch %d: %.950s", i+1, prompt)
		}
	}
	if !strings.Contains(f.probe.calls[2].Prompt, "server/") {
		t.Fatal("lost explicit output restriction")
	}
	if files := worktreeFixtureGit(t, f.repo, "ls-tree", "-r", "--name-only", next.Interrupt.Commit); strings.Contains(files, ".pyc") {
		t.Fatal(files)
	}
	f.resume(0, next, "approve")
}

func TestTaskPlanVerifiedHandoff(t *testing.T) {
	f := newPlanFixture(t)
	f.p.Tasks[1].Depends = []string{"gate"}
	f.p.Tasks[1].Inputs = []string{"server/value.txt"}
	f.p.Tasks[2] = workflow.PlanTask{ID: "gate", Role: "verifier", Depends: []string{"api"}, Checks: []string{"draft"}}
	f.p.Verification.Checks = append(f.p.Verification.Checks, workflow.PlanCheck{ID: "draft", Targets: []string{"api"}})
	f.p.Tasks[3].Depends = []string{"client"}
	f.p.Tasks[4].Depends = []string{"client", "verify"}
	spec, err := os.ReadFile("testdata/orchestration/checks.json")
	if err != nil {
		t.Fatal(err)
	}
	commands := strings.Replace(string(spec), "[", `[{"id":"draft","kind":"custom","argv":["cmp","expected.txt","server/value.txt"]},`, 1)
	plan, _ := json.Marshal(f.p)
	v := f.call(10, "run", "--plan", writeResponseFile(t, string(plan)), "--verify-spec", writeResponseFile(t, commands), "--workspace", f.repo)
	if !strings.Contains(strings.Join(v.Limits, "\n"), "csm runs verification --run-id "+v.ID) {
		t.Fatal("missing verification report hint")
	}
	ref := v.Results["gate"].Reports[0]
	prompt := f.probe.calls[1].Prompt
	for _, expected := range []string{ref.VerifyID, ref.VerifiedCommit, ref.ReportSHA256} {
		if !strings.Contains(prompt, expected) {
			t.Fatalf("missing verified handoff evidence %s", expected)
		}
	}
	if strings.Contains(prompt, f.p.Tasks[0].Task) || strings.Contains(prompt, f.probe.calls[0].Dirs.SessionDataDir) {
		t.Fatal("upstream context leaked")
	}
}

func TestTaskPlanRetryBudgets(t *testing.T) {
	f := newPlanFixture(t)
	f.p.MaxParallel = 1
	f.p.Budgets.PerTask.Env = 1
	f.p.Budgets.PerTask.Protocol = 1
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		switch n {
		case 1:
			return &executor.ExecutionError{Kind: executor.FailureEnvError, Retryable: true, ReplaySafe: true, Message: "transient before worker launch"}
		case 2:
			return &executor.ExecutionError{Kind: executor.FailureProtocolError, ReplaySafe: true, Message: "rejected before worker launch"}
		}
		return writeModule(name, n, req)
	}
	v := f.start(10, "retry")
	if len(v.Attempts) != 4 || !v.Attempts[0].ReplaySafe || !v.Attempts[1].ReplaySafe ||
		v.Attempts[0].Disposition != "retry" || v.Attempts[1].Disposition != "retry" {
		t.Fatal("lost pre-launch retry evidence", v.Attempts)
	}
	if len(f.probe.calls) != 4 || v.Used["api"].Protocol != 1 || v.Used["api"].Env != 1 || v.Used["api"].Verify != 0 {
		t.Fatalf("attempts %d, used %v", len(f.probe.calls), v.Used)
	}
}

func TestTaskPlanThreeModulePriority(t *testing.T) {
	r := orchestration.Run{DAG: &workflow.TaskGraph{
		CheckOrder: []string{"core", "billing", "api"},
		Checks: map[string]workflow.PlanCheck{
			"core":    {ID: "core", Paths: []string{"core/"}},
			"api":     {ID: "api", Paths: []string{"api/"}, Depends: []string{"core"}},
			"billing": {ID: "billing", Paths: []string{"billing/"}},
		},
	}}
	r.Record.Plan.Verification.GlobalPaths = []string{"go.mod"}
	task := workflow.PlanTask{Checks: r.DAG.CheckOrder}
	prior := map[string]checkRecord{"core": {Passed: new(true)}, "billing": {Passed: new(true)}, "api": {Passed: new(false)}}
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"api/code.go", []string{"api"}}, {"core/code.go", []string{"core", "api"}},
		{"go.mod", task.Checks}, {"unknown.go", task.Checks},
	} {
		reasons := r.Priority(task, prior, []string{tc.path}, "")
		if len(reasons) != len(tc.want) {
			t.Fatalf("%s: %v", tc.path, reasons)
		}
		for _, id := range tc.want {
			if reasons[id] == "" {
				t.Fatalf("missing %s for %s", id, tc.path)
			}
		}
	}
}

func TestTaskPlanDirtyFailureDoesNotReplay(t *testing.T) {
	f := newPlanFixture(t)
	f.p.MaxParallel = 1
	f.p.Budgets.PerTask.Protocol = 1
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if err := writeModule(name, n, req); err != nil {
			return err
		}
		return &executor.ExecutionError{Kind: executor.FailureProtocolError, Message: "missing receipt"}
	}
	v := f.start(1, "unknown")
	if v.Status != workflow.StatusFailed || len(v.Recoveries) != 1 || !v.Recoveries[0].Applied || v.Recoveries[0].Pin == nil || len(f.probe.calls) != 1 || v.Delivery != nil {
		t.Fatal("dirty attempt replayed")
	}
	f.call(1, "resume", "--run-id", v.ID, "--interrupt-id", "stale", "--resume-build")
	f.call(1, "runs", "recover", "--run-id", v.ID, "--to-pause")
	if worktreeFixtureGit(t, f.repo, "show", v.Recoveries[0].Pin.Ref+":server/value.txt") != "ready" {
		t.Fatal("missing preserved edits")
	}
	f.call(0, "runs", "cleanup", "--run-id", v.ID, "--discard-dirty")
}

func TestTaskPlanPauseAndRetry(t *testing.T) {
	f := newPlanFixture(t)
	f.p.MaxParallel = 1
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if n == 1 {
			return &executor.ExecutionError{Kind: executor.FailurePausedLimit, Message: "quota"}
		}
		return writeModule(name, n, req)
	}
	v := f.start(10, "limited")
	if v.Status != workflow.StatusPausedLimit || len(f.probe.calls) != 1 {
		t.Fatalf("unexpected pause %s", v.Status)
	}
	resumed := f.call(10, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--resume-build")
	if resumed.Interrupt.Kind != "review_required" || len(resumed.Attempts) != 3 || resumed.Attempts[1].Session != "new" {
		t.Fatal("incorrect quota resumption")
	}
}

// Run inside each real verifier process to observe the order and Git revision
// independently of the host's persisted check records.
func TestPlanCheckProcess(t *testing.T) {
	trace := os.Getenv("CSM_FIXTURE_TRACE")
	if trace == "" {
		return
	}
	module := os.Getenv("CSM_FIXTURE_MODULE")
	head := worktreeFixtureGit(t, ".", "rev-parse", "HEAD")
	fmt.Println("TRACE", module, head)
	if data, err := os.ReadFile(module + ".txt"); err != nil || string(data) != "ready" {
		t.Fatalf("%s is not ready", module)
	}
}

func TestTaskPlanThreeModuleTrace(t *testing.T) {
	f := newPlanFixture(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(exe)+string(os.PathListSeparator)+os.Getenv("PATH"))
	trace := filepath.Join(t.TempDir(), "checks")
	f.p.Budgets.PerTask.Verify = 2
	f.p.Tasks = slices.Delete(f.p.Tasks, 1, 3)
	f.p.Tasks[0].Outputs = []string{"api.txt", "core.txt", "billing.txt"}
	f.p.Tasks[1].Depends = []string{"api"}
	f.p.Tasks[1].Checks = []string{"core", "billing", "api"}
	f.p.Tasks[2].Depends = []string{"api", "verify"}
	f.p.Verification.Checks = nil
	var commands []workflow.VerifyCommandSpec
	for _, id := range f.p.Tasks[1].Checks {
		check := workflow.PlanCheck{ID: id, Paths: []string{id + ".txt"}, Targets: []string{"api"}}
		if id == "api" {
			check.Depends = []string{"core"}
		}
		f.p.Verification.Checks = append(f.p.Verification.Checks, check)
		commands = append(commands, workflow.VerifyCommandSpec{ID: id, Kind: "custom",
			Argv: []string{exe, "-test.run=^TestPlanCheckProcess$"},
			Env:  map[string]string{"CSM_FIXTURE_TRACE": trace, "CSM_FIXTURE_MODULE": id}})
	}
	f.probe.write = func(_ string, n int, req executor.ExecuteRequest) error {
		for _, file := range f.p.Tasks[0].Outputs {
			value := "ready"
			if file == "api.txt" && n < 3 {
				value = fmt.Sprintf("broken %d", n)
			}
			if err := os.WriteFile(filepath.Join(req.Workspace, file), []byte(value), 0600); err != nil {
				return err
			}
		}
		return nil
	}
	plan, _ := json.Marshal(f.p)
	spec, _ := json.Marshal(commands)
	v := f.call(10, "run", "--plan", writeResponseFile(t, string(plan)), "--verify-spec", writeResponseFile(t, string(spec)), "--workspace", f.repo, "--run-id", "three")
	var data []byte
	for _, c := range v.Checks {
		if c.Report != nil {
			log, err := os.ReadFile(filepath.Join(os.Getenv("CSM_STATE_DIR"), v.ID, "artifacts", c.Report.VerifyID, "check-001-stdout.log"))
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(string(log), "\n") {
				if strings.HasPrefix(line, "TRACE ") {
					data = append(data, strings.TrimPrefix(line, "TRACE ")+"\n"...)
				}
			}
		}
	}
	var want []string
	for _, c := range v.Checks {
		if c.Passed != nil {
			want = append(want, c.ID+" "+c.Commit)
		}
	}
	var order []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		id, _, _ := strings.Cut(line, " ")
		order = append(order, id)
	}
	if strings.Join(want, "\n")+"\n" != string(data) || strings.Join(order, " ") != "core billing api api api core billing" || v.Interrupt.Kind != "review_required" {
		t.Fatalf("unexpected verification trace %s, host %v", data, want)
	}
}

func TestTaskPlanManagedPreview(t *testing.T) {
	cli := buildTestCLI(t)
	f := newPlanFixture(t)
	prepareManagedStubHome(t)
	createManagedStubInstance(t, cli, "shared", "alpha")
	for i := range f.p.Tasks[:2] {
		f.p.Tasks[i].Instance = "shared"
		f.p.Tasks[i].Executor = ""
	}
	root := t.TempDir()
	for _, name := range []string{"selected", "unused"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		writeWorktreeFixtureFile(t, filepath.Join(dir, "SKILL.md"), "---\nname: "+name+"\ndescription: sample\n---\nPrivate skill contents")
	}
	f.p.Tasks[0].Skills = []string{"selected"}
	f.p.Tasks[0].MCPFile = writeResponseFile(t, `{"schema_version":1,"servers":{"probe":{"transport":"stdio","command":"/private/not-displayed"}}}`)
	plan, _ := json.Marshal(f.p)
	var preview struct {
		Resources map[string]taskResources `json:"task_resources"`
	}
	runProcessDiscovery(t, cli, 0, &preview, "run", "--plan", writeResponseFile(t, string(plan)), "--verify-spec", "testdata/orchestration/checks.json", "--workspace", f.repo, "--run-skills-dir", root, "--dry-run")
	a, b := preview.Resources["api"], preview.Resources["client"]
	if !slices.Equal(a.Skills, []string{"selected", "skill-alpha"}) || !slices.Equal(a.MCPServers, []string{"probe"}) || !slices.Equal(b.Skills, []string{"skill-alpha"}) || len(b.MCPServers) > 0 {
		t.Fatalf("wrong task scopes: %+v", preview.Resources)
	}
}

func TestTaskPlanUsageGroups(t *testing.T) {
	attempts := []taskAttempt{
		{Task: "api", Executor: "one", Usage: &workflow.TokenUsage{Known: true, InputTokens: 15, CachedInputTokens: 5, OutputTokens: 3, TotalTokens: 18}},
		{Task: "api", Executor: "one", Mode: "review_repair", Usage: nil},
		{Task: "client", Executor: "two", Usage: &workflow.TokenUsage{Known: true, InputTokens: 5, OutputTokens: 1, TotalTokens: 6}},
	}
	byTask := groupUsage(attempts, func(a taskAttempt) string { return a.Task })
	if got := byTask["api"]; got.Completeness != "partial" || got.UnknownSteps != 1 || got.TotalTokens != 18 || got.UncachedInputTokens != 10 {
		t.Fatal(got)
	}
	byExecutor := groupUsage(attempts, func(a taskAttempt) string { return a.Executor })
	if got := byExecutor["two"]; got.Completeness != "complete" || got.TotalTokens != 6 {
		t.Fatal(got)
	}
}

// The UI branch cannot finish until the DB's sole consumer starts. A layer
// barrier deadlocks this graph even though the second slot is available.
func TestPlanReadyHandoff(t *testing.T) {
	f := newPlanFixture(t)
	db := workflow.PlanTask{ID: "db", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "prepare schema", Outputs: []string{"schema"}}
	f.p.Tasks = append(f.p.Tasks, db)
	f.p.Tasks[0].Depends = []string{"db"}
	f.p.Tasks[0].Inputs = []string{"schema"}
	api := make(chan struct{})
	f.probe.write = func(module string, n int, req executor.ExecuteRequest) error {
		switch {
		case strings.Contains(req.Prompt, "Task ID: db\n"):
			return os.WriteFile(filepath.Join(req.Workspace, "schema"), []byte("ready"), 0600)
		case module == "server":
			if _, err := os.Stat(filepath.Join(req.Workspace, "schema")); err != nil {
				return err
			}
			close(api)
		default:
			select {
			case <-api:
			case <-time.After(5 * time.Second):
				return fmt.Errorf("UI timed out waiting for API dispatch")
			}
		}
		return writeModule(module, n, req)
	}
	v := f.start(10, "ready")
	if len(v.Attempts) != 3 || f.probe.peak != 2 || v.Interrupt.Kind != "review_required" {
		t.Fatalf("bad handoff: %+v", v.Attempts)
	}
}

func TestTaskPermissionsAndContext(t *testing.T) {
	f := newPlanFixture(t)
	cfg := writeResponseFile(t, `{"permissions":{"managed_mcp":{"allow":false}}}`)
	f.call(0, "instances", "create", "--instances-dir", f.instances, "--name", "dev", "--executor", "fake", "--permissions", `{"shell":{"allow":true}}`)
	task := &f.p.Tasks[0]
	task.Instance, task.Executor = "dev", ""
	if err := json.Unmarshal([]byte(`{"permissions":{"managed_mcp":{"allow":true}}}`), task); err != nil {
		t.Fatal(err)
	}
	f.start(1, "escalate", "--config", cfg)
	task.Permissions = nil
	if err := json.Unmarshal([]byte(`{"permissions":{"desktop":{"allow":false}}}`), task); err != nil {
		t.Fatal(err)
	}
	f.start(1, "unsupported", "--config", cfg)
	if len(f.probe.calls) != 0 {
		t.Fatal("preflight dispatched")
	}
	task.Permissions = nil
	f.p.ExecutorLimits = map[string]int{"fake": 1}
	v := f.start(10, "ctx", "--config", cfg)
	snapshot := *v.Bindings["api"].Resolution.Permissions
	if snapshot["shell"].Source != "instance" || !snapshot.Denied("managed_mcp") || f.probe.peak != 1 {
		t.Fatal(snapshot)
	}
	for _, call := range f.probe.calls {
		for _, want := range []string{call.Workspace, "Role Contract", "Task Contract", "Execution Context", "Verifier (command)", "Reviewer (external)", "Report blocked operation"} {
			if !strings.Contains(call.Prompt, want) {
				t.Fatalf("missing %q in %s", want, call.Prompt)
			}
		}
	}
	if v.Nodes["review"].Wait != "review_required" || v.Nodes["api"].Finished.After(v.Nodes["client"].Started) {
		t.Fatal("unexpected scheduling state")
	}
	f.call(0, "instances", "update", "dev", "--instances-dir", f.instances, "--permissions", `{"shell":{"allow":false}}`)
	v = f.resume(10, v, "revise", "--target", "api", "--feedback", "include revision")
	if !*(*v.Bindings["api"].Resolution.Permissions)["shell"].Allow || !v.Nodes["client"].Reused {
		t.Fatal("lost pinned policy or reuse")
	}
}

func TestPlanRepairDoesNotDrainIndependentBranch(t *testing.T) {
	f := newPlanFixture(t)
	f.p.Tasks[2].Depends = []string{"gate", "client"}
	f.p.Tasks = append(f.p.Tasks, workflow.PlanTask{ID: "gate", Role: "verifier", Depends: []string{"api"}, Checks: []string{"draft"}})
	f.p.Verification.Checks = append(f.p.Verification.Checks, workflow.PlanCheck{ID: "draft", Targets: []string{"api"}})
	spec, err := os.ReadFile("testdata/orchestration/checks.json")
	if err != nil {
		t.Fatal(err)
	}
	commands := strings.Replace(string(spec), "[", `[{"id":"draft","kind":"custom","argv":["cmp","expected.txt","server/value.txt"]},`, 1)
	repaired := make(chan struct{})
	f.probe.write = func(module string, n int, req executor.ExecuteRequest) error {
		if module == "client" {
			select {
			case <-repaired:
			case <-time.After(8 * time.Second):
				return fmt.Errorf("unrelated branch stalled repair")
			}
		} else if strings.Contains(req.Prompt, "verify_rework") {
			close(repaired)
		} else {
			if err := writeModule(module, n, req); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(req.Workspace, module, "value.txt"), []byte("broken"), 0600)
		}
		return writeModule(module, n, req)
	}
	plan, _ := json.Marshal(f.p)
	v := f.call(10, "run", "--plan", writeResponseFile(t, string(plan)), "--verify-spec", writeResponseFile(t, commands), "--workspace", f.repo)
	if v.ReworkCount != 1 || len(v.Attempts) != 3 || v.Interrupt.Kind != "review_required" || len(v.Checks) != 5 {
		t.Fatal("incorrect scoped revalidation")
	}
}

func TestRoundRetryThenVerification(t *testing.T) {
	f := newPlanFixture(t)
	f.p.MaxParallel = 1
	f.p.Budgets.PerTask.Env = 1
	f.p.Verification.Checks[2].Targets = []string{"api"}
	n := 0
	f.probe.write = func(name string, i int, req executor.ExecuteRequest) error {
		if name == "server" {
			n++
			if n == 1 {
				return &executor.ExecutionError{Kind: executor.FailureEnvError, Retryable: true, ReplaySafe: true, Message: "transient before worker launch"}
			}
		}
		if err := writeModule(name, i, req); err != nil {
			return err
		}
		if name == "server" && n == 2 {
			return os.WriteFile(filepath.Join(req.Workspace, name, "value.txt"), []byte("bad"), 0600)
		}
		return nil
	}
	v := f.start(10, "rounds")
	var rounds []int
	for _, a := range v.Attempts {
		if a.Task == "api" {
			rounds = append(rounds, a.Round)
		}
	}
	if !slices.Equal(rounds, []int{1, 1, 2}) || len(v.Versions["api"]) != 2 || v.Versions["verify"][0].Verdict != "failed" || v.ReworkCount != 1 || n != 3 || len(f.probe.calls) != 4 {
		t.Fatal(rounds, n, v.Versions)
	}
	f.call(0, "status", "--run-id", v.ID, "--result", "api", "--result-version", "1")
}
