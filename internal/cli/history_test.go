package cli

import (
	"fmt"
	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/executor"
	"path/filepath"
	"strings"
	"testing"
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
	runProcessDiscovery(t, binary, 2, &b, args...)
	guard, err := dispatchbudget.New(dispatchbudget.Config{LedgerPath: ledger})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := guard.Snapshot()
	if err != nil || snap.TotalConsumed != 1 || b.Error == nil || b.Error.Code != "request_budget_exhausted" || b.Revision != 2 {
		t.Fatalf("%v %+v %+v", err, snap, b.Error)
	}
}
