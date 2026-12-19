package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func (f *planFixture) nextGraph(code int, v planView, tasks string) planView {
	return f.call(code, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--graph", fmt.Sprint(v.Revision), "--decision", "next", "--plan-file", writeResponseFile(f.t, `{"version":3,"tasks":`+tasks+`}`))
}

func (f *planFixture) finish(code int, v planView) planView {
	return f.call(code, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--graph", fmt.Sprint(v.Revision), "--decision", "finish")
}

func TestSerialGraphInputsAndSessions(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = nil
	a := f.call(10, "run", "--hold", "--workspace", f.repo, "--plan", writeResponseFile(t, `{"version":3,"tasks":[{"id":"api","executor":"fake","task":"one"},{"id":"b","executor":"fake","task":"private"}]}`))
	if a.Interrupt.Kind != "graph_complete" || len(f.probe.calls) != 2 {
		t.Fatal(a)
	}
	const next = `[{"id":"api","executor":"fake","task":"read","imports":[{"graph_id":1,"node_id":"api","version":1,"kind":"result","session":"require"}]},{"id":"code","role":"builder","executor":"fake","task":"create"}]`
	f.nextGraph(1, a, strings.Replace(next, `"version":1`, `"version":2`, 1))
	f.nextGraph(1, a, strings.Replace(next, `"task":"read"`, `"task":"read","model":"other"`, 1))
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if n == 4 {
			return writeModule(name, n, req)
		}
		return nil
	}
	b := f.nextGraph(10, a, next)
	if b.Revision != 2 || len(f.probe.calls) != 4 || b.Results["api"].Version != 1 {
		t.Fatal(b)
	}
	req := f.probe.calls[2]
	if strings.Count(req.Prompt, "Fake Executor") != 1 || strings.Contains(req.Prompt, "private") || req.Session.Action != "continue" || req.Dirs.SessionDataDir != f.probe.calls[0].Dirs.SessionDataDir {
		t.Fatal(req)
	}
	f.nextGraph(1, a, next)
	c := f.nextGraph(10, b, `[{"id":"api","role":"builder","task":"continue code","executor":"fake","imports":[{"graph_id":2,"node_id":"code","version":1,"kind":"git"}]}]`)
	if c.Attempts[4].Base != b.Results["code"].Commit || len(f.probe.calls) != 5 || c.Attempts[4].Session != "new" || f.probe.calls[4].Workspace == f.probe.calls[3].Workspace {
		t.Fatal(c.Attempts)
	}
	for _, n := range []string{"1", "2", "3"} {
		f.call(0, "status", "--run-id", a.ID, "--graph", n, "--result", "api", "--result-version", "1")
	}
	if f.finish(0, c).Delivery != nil || worktreeFixtureGit(t, f.repo, "rev-parse", "HEAD") != a.Base {
		t.Fatal("delivery or source drift")
	}
	f.finish(1, c)
}

func TestNoEngineeringDowngrade(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = nil
	a := f.call(10, "run", "--delivery", "engineering", "--workspace", f.repo, "--plan", "testdata/ordinary.json")
	f.finish(1, a)
	b := f.nextGraph(10, a, `[{"id":"task","executor":"fake","task":"analysis"}]`)
	f.finish(1, b)
	if len(f.probe.calls) != 2 || f.probe.calls[1].Session.Action != "new" || b.Delivery != nil {
		t.Fatal(b)
	}
}

func TestCrossProcessGraphBudget(t *testing.T) {
	binary := buildCSM(t)
	orchestrationRepo(t)
	ledger := filepath.Join(t.TempDir(), "guard.json")
	var a, b planView
	runProcessDiscovery(t, binary, 10, &a, "run", "--hold", "--max-live-turns", "1", "--budget-ledger", ledger, "--plan", "testdata/ordinary.json")
	args := []string{"resume", "--run-id", a.ID, "--interrupt-id", a.Interrupt.ID, "--graph", "1", "--decision", "next", "--plan-file", "testdata/ordinary.json"}
	runProcessDiscovery(t, binary, 1, new(map[string]any), append(args, "--budget-ledger", ledger+".new")...)
	original, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	var state dispatchbudget.LedgerState
	if err = json.Unmarshal(original, &state); err != nil {
		t.Fatal(err)
	}
	// Another charge can hide a refunded published result from the numeric floor.
	paid := state.Entries[0]
	unrelated := paid
	unrelated.ID, unrelated.Scope = "other-turn", "plan:other"
	state.Entries = append(state.Entries, unrelated)
	for _, change := range []string{"refund", "executor"} {
		state.Entries[0] = paid
		if change == "refund" {
			state.Entries[0].Status, state.Entries[0].Consumed = "start_failed", false
		} else {
			state.Entries[0].Executor = "other-executor"
		}
		altered, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(ledger, altered, 0600); err != nil {
			t.Fatal(err)
		}
		runProcessDiscovery(t, binary, 1, new(map[string]any), args...)
	}
	state.Entries = nil
	reset, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(ledger, reset, 0600); err != nil {
		t.Fatal(err)
	}
	runProcessDiscovery(t, binary, 1, new(map[string]any), args...)
	if err = os.WriteFile(ledger, original, 0600); err != nil {
		t.Fatal(err)
	}
	runProcessDiscovery(t, binary, 2, &b, args...)
	guard, err := dispatchbudget.New(dispatchbudget.Config{LedgerPath: ledger})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := guard.Snapshot()
	if err != nil || snap.TotalConsumed != 1 || len(b.Attempts) != 2 || !b.Attempts[1].Blocked || b.Usage.TotalSteps != 1 || b.Error == nil || b.Error.Code != "request_budget_exhausted" || b.Revision != 2 {
		t.Fatalf("%v %+v %+v", err, snap, b.Error)
	}
}

func TestStopAndNext(t *testing.T) {
	f := newPlanFixture(t)
	a := f.start(10, "stopped", "--hold")
	f.resume(1, a, "next", "--graph", "1", "--plan-file", "testdata/ordinary.json")
	b := f.resume(10, a, "stop", "--graph", "1")
	if b.Interrupt.Kind != "graph_stopped" || b.Interrupt.ID == a.Interrupt.ID {
		t.Fatal(b.Interrupt)
	}
	f.resume(1, a, "approve")
	f.finish(1, b)
	p := workflow.DefaultTaskPlan()
	p.Version = 3
	p.Budgets.Run = f.p.Budgets.Run
	p.Tasks = []workflow.PlanTask{{ID: "api", Executor: "fake", Task: "analysis"}}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	c := f.resume(10, b, "next", "--graph", "1", "--plan-file", writeResponseFile(t, string(data)))
	if c.Revision != 2 || c.Replans != 0 || len(f.probe.calls) != 3 || c.Delivery != nil {
		t.Fatalf("unexpected next %v", c.Interrupt)
	}
	f.finish(1, c)
	for graph, count := range map[string]int{"1": 2, "2": 1} {
		v := f.call(0, "status", "--graph", graph, "--run-id", a.ID)
		if len(v.Attempts) != count || graph == "1" && (v.GraphStatus != "canceled" || len(v.Checks) != 3) || graph == "2" && len(v.Checks) != 0 {
			t.Fatal(v.GraphStatus, len(v.Attempts), len(v.Checks))
		}
	}
}

func TestEngineeringAfterAnalysis(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = nil
	a := f.call(10, "run", "--task", "analyze then build", "--plan", "external", "--delivery", "engineering", "--workspace", f.repo)
	b := f.call(10, "resume", "--run-id", a.ID, "--interrupt-id", a.Interrupt.ID, "--plan-file", "testdata/ordinary.json")
	f.finish(1, b)
	f.p.Budgets.Run = workflow.DefaultTaskPlan().Budgets.Run
	data, err := json.Marshal(f.p)
	if err != nil {
		t.Fatal(err)
	}
	f.probe.write = writeModule
	c := f.resume(10, b, "next", "--graph", "1", "--plan-file", writeResponseFile(t, string(data)), "--verify-spec", "testdata/orchestration/checks.json", "--instances-dir", f.instances)
	d := f.resume(0, c, "approve")
	if d.Delivery == nil || d.Delivery.FinalCommit != c.Interrupt.Commit || len(d.Checks) != 3 || len(f.probe.calls) != 3 || worktreeFixtureGit(t, f.repo, "rev-parse", "HEAD") != b.Base {
		t.Fatal(d.Delivery)
	}
}

func TestGraphCorruptionAndMissingSession(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = nil
	a := f.call(10, "run", "--hold", "--plan", "testdata/ordinary.json")
	const imports = `[{"id":"task","executor":"fake","task":"read","imports":[{"graph_id":1,"node_id":"task","version":1,"kind":"result","session":"require"}]}]`
	if err := os.Rename(f.probe.calls[0].Dirs.SessionDataDir, f.probe.calls[0].Dirs.SessionDataDir+".moved"); err != nil {
		t.Fatal(err)
	}
	f.nextGraph(1, a, imports)
	p := filepath.Join(os.Getenv("CSM_STATE_DIR"), a.ID, "results", a.Results["task"].Body.SHA)
	if err := os.WriteFile(p, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	f.call(1, "status", "--run-id", a.ID, "--result", "task")
	f.nextGraph(1, a, strings.Replace(imports, "require", "prefer", 1))
	f.finish(1, a)
	if len(f.probe.calls) != 1 {
		t.Fatal("replayed untrusted source")
	}
}

func TestGraphBoundaryLockAndSource(t *testing.T) {
	f := newPlanFixture(t)
	a := f.call(10, "run", "--hold", "--workspace", f.repo, "--task", "write", "--executor", "fake", "--workspace-mode", "worktree")
	const next = `[{"id":"code","role":"builder","task":"continue","executor":"fake","imports":[{"graph_id":1,"node_id":"task","version":1,"kind":"git","session":"require"}]}]`
	store, err := storage.New(os.Getenv("CSM_STATE_DIR"), storage.StaticGraph)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.LockRun(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.nextGraph(1, a, next)
	h, err := store.ReadPlan(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	state := readPlanState(t, a.ID)
	state.Repo = t.TempDir()
	if err = store.SavePlan(h, state); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	f.nextGraph(1, a, next)
	lock, err = store.LockRun(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SavePlan(h, h.State); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	dirty := filepath.Join(f.probe.calls[0].Workspace, "unknown")
	if err = os.WriteFile(dirty, []byte("unconfirmed"), 0600); err != nil {
		t.Fatal(err)
	}
	f.nextGraph(1, a, next)
	if err = os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	f.probe.write = func(_ string, _ int, req executor.ExecuteRequest) error {
		return os.WriteFile(filepath.Join(req.Workspace, "second"), []byte("updated"), 0600)
	}
	b := f.nextGraph(10, a, next)
	if len(f.probe.calls) != 2 || f.probe.calls[1].Session.Action != "continue" || f.probe.calls[0].Workspace != f.probe.calls[1].Workspace || b.Attempts[1].Base != a.Results["task"].Commit || b.Results["code"].Commit == a.Results["task"].Commit {
		t.Fatal(b.Attempts)
	}
	old := f.call(0, "status", "--run-id", a.ID, "--graph", "1")
	if old.Trees[0].Head != a.Results["task"].Commit || len(old.Attempts) != 1 {
		t.Fatal("mutable history")
	}
	f.finish(0, b)
}

func TestGraphRecoveryIntents(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = nil
	store, err := storage.New(os.Getenv("CSM_STATE_DIR"), storage.StaticGraph)
	if err != nil {
		t.Fatal(err)
	}
	for _, intent := range []string{"verify tests", "join merge", "replay task", "pin commit"} {
		a := f.call(10, "run", "--hold", "--plan", "testdata/ordinary.json")
		lock, err := store.LockRun(a.ID)
		if err != nil {
			t.Fatal(err)
		}
		h, err := store.ReadPlan(a.ID)
		if err != nil {
			t.Fatal(err)
		}
		state := readPlanState(t, a.ID)
		state.Status, h.Status, state.Interrupt, state.InFlight = workflow.StatusRunning, workflow.StatusRunning, nil, intent
		if err = store.SavePlan(h, state); err != nil {
			t.Fatal(err)
		}
		lock.Close()
		b := f.call(1, "runs", "recover", "--run-id", a.ID, "--to-pause")
		if b.Interrupt.Kind != "recovery_blocked" {
			t.Fatal(intent, b.Interrupt)
		}
		f.call(1, "resume", "--run-id", a.ID, "--interrupt-id", b.Interrupt.ID, "--resume-build")
		f.finish(1, a)
		f.finish(1, b)
	}
	if len(f.probe.calls) != 4 {
		t.Fatal("uncertain work was retried")
	}
}
