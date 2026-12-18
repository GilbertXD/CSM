package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// The enclosing planProbe barrier guarantees both independent workers are
// inside Execute. Delay the second receipt until the first is durable.
type parallelReceipts struct {
	executor.Executor
	mu       sync.Mutex
	calls    map[string]int
	outcomes map[string]string
	first    string
	file     string
}

func (p *parallelReceipts) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	id, module := "api", "server"
	if strings.Contains(req.Prompt, "Task ID: client\n") {
		id, module = "client", "client"
	}
	p.mu.Lock()
	p.calls[id]++
	n := p.calls[id]
	p.mu.Unlock()
	result, err := p.Executor.Execute(ctx, req)
	if err != nil {
		return result, err
	}
	if n == 1 && id != p.first {
		for deadline := time.Now().Add(15 * time.Second); ; {
			var h storage.PlanHeader
			var s planState
			data, e := os.ReadFile(p.file)
			if e != nil || json.Unmarshal(data, &h) != nil || json.Unmarshal(h.State, &s) != nil {
				return result, errors.New("cannot observe sibling")
			}
			ready := false
			for _, a := range s.Attempts {
				if a.Task == p.first && !a.Finished.IsZero() && a.Prepared == nil {
					ready = true
				}
			}
			if ready {
				break
			}
			if time.Now().After(deadline) {
				return result, errors.New("missing first receipt")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if n == 1 {
		switch p.outcomes[id] {
		case "lost", "safe":
			if err := writeModule(module, n, req); err != nil {
				return result, err
			}
			result.OK, result.Outcome, result.FailureKind, result.Output = false, executor.OutcomeFailed, executor.FailureProtocolError, nil
			return result, &executor.ExecutionError{Kind: executor.FailureProtocolError, ReplaySafe: p.outcomes[id] == "safe", Message: "receipt gap"}
		case "limit":
			return executor.ExecuteResult{}, &executor.ExecutionError{Kind: executor.FailurePausedLimit, Message: "quota"}
		case "challenge":
			var report map[string]any
			if err = json.Unmarshal(result.Output.Structured, &report); err != nil {
				return result, err
			}
			report["status"], report["error_type"] = "blocked", "plan_challenge"
			report["error_detail"] = fmt.Sprintf(`{"task_id":%q,"plan_revision":1,"claim":"inconsistent","proposal":"clarify","evidence":["contract.md"],"impact":[%q]}`, id, id)
			result.Output.Structured, err = json.Marshal(report)
			return result, err
		}
	}
	return result, writeModule(module, n, req)
}

func TestP9ParallelRecoveryAndPauses(t *testing.T) {
	for _, pair := range [][2]string{{"ok", "lost"}, {"lost", "lost"}, {"lost", "limit"}, {"lost", "challenge"}, {"safe", "limit"}, {"safe", "challenge"}, {"challenge", "challenge"}, {"ok", "limit"}, {"ok", "challenge"}} {
		for _, first := range []string{"api", "client"} {
			t.Run(strings.Join(pair[:], "-")+"/"+first, func(t *testing.T) {
				f := newPlanFixture(t)
				f.p.Budgets.PerTask.Protocol = 1
				f.probe.write = nil
				f.probe.overlap = make(chan struct{})
				p := &parallelReceipts{Executor: f.probe.Executor, calls: map[string]int{}, outcomes: map[string]string{"api": pair[0], "client": pair[1]}, first: first, file: filepath.Join(os.Getenv("CSM_STATE_DIR"), "mixed", "run.json")}
				f.probe.Executor = p
				ledger := filepath.Join(t.TempDir(), "ledger")
				code := 10
				if pair[0] == "lost" || pair[1] == "lost" {
					code = 1
				}
				v := f.start(code, "mixed", "--budget-ledger", ledger, "--max-live-turns", "4")
				if f.probe.peak != 2 || p.calls["api"] != 1 || p.calls["client"] != 1 || len(v.Checks) != 0 || v.Delivery != nil {
					t.Fatal(p.calls, v.Checks)
				}
				checkCharges(t, ledger, 2)
				for _, a := range v.Attempts {
					switch p.outcomes[a.Task] {
					case "lost", "safe":
						if a.Resolution != "restored" || len(v.Versions[a.Task]) > 0 || v.Trees[0].Head == "" {
							t.Fatal(a, v.Recoveries)
						}
					case "ok":
						if a.Version != 1 || v.Results[a.Task].Commit != a.Commit {
							t.Fatal("lost confirmed sibling")
						}
					}
				}
				if code == 1 {
					if v.Status != "failed" || v.Error == nil || v.Nodes[v.Error.Node].State != "failed" {
						t.Fatal(v.Error)
					}
					if pair[0] == "lost" && pair[1] == "lost" && len(v.Recoveries) != 2 {
						t.Fatal(v.Recoveries)
					}
					f.call(1, "runs", "recover", "--run-id", v.ID, "--to-pause")
					f.call(1, "resume", "--run-id", v.ID, "--interrupt-id", "stale", "--resume-build")
					if len(f.probe.calls) != 2 {
						t.Fatal("replayed failed operation")
					}
					checkCharges(t, ledger, 2)
					return
				}
				for i := 0; i < 2 && v.Interrupt.Kind != "review_required"; i++ {
					pause := v.Interrupt
					if pair[0] == "challenge" && i == 0 && pause.Task != first {
						t.Fatal("overwritten pause", pause)
					}
					args := []string{"resume", "--run-id", v.ID, "--interrupt-id", pause.ID}
					if p.outcomes[pause.Task] == "limit" && pause.Kind == "paused_limit" {
						args = append(args, "--resume-build")
					} else if p.outcomes[pause.Task] == "challenge" && pause.Kind == "plan_challenge" {
						args = append(args, "--decision", "reject", "--summary", "proceed")
					} else {
						t.Fatal("lost independent pause", pause)
					}
					f.call(1, "runs", "recover", "--run-id", v.ID, "--to-pause")
					if len(f.probe.calls) != 2 {
						t.Fatal("premature dispatch")
					}
					v = f.call(10, args...)
					f.call(1, args...)
					if pair[0] == "challenge" && i == 0 && (v.Interrupt.Kind != "plan_challenge" || v.Interrupt.Task == first || p.calls["api"] != 1 || p.calls["client"] != 1) {
						t.Fatal("dismissed sibling", p.calls, v.Interrupt)
					}
				}
				if v.Interrupt.Kind != "review_required" || len(v.Checks) != 3 {
					t.Fatal(v.Interrupt)
				}
				want := 4
				if pair[0] == "ok" {
					want = 3
				}
				if p.calls["api"] != want-2 || p.calls["client"] != 2 {
					t.Fatal(p.calls)
				}
				checkCharges(t, ledger, want)
			})
		}
	}
}

func TestP9RetryAndRepair(t *testing.T) {
	for _, limit := range []int{0, 1} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			f := newPlanFixture(t)
			f.p.MaxParallel = 1
			f.p.Budgets.PerTask.Protocol = limit
			ledger := filepath.Join(t.TempDir(), "charges")
			a := f.start(10, "repair", "--budget-ledger", ledger, "--max-live-turns", "4")
			old := a.Results["api"]
			f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
				if n == 3 {
					if err := os.WriteFile(filepath.Join(req.Workspace, "unowned"), []byte("unpublished"), 0600); err != nil {
						return err
					}
					return &executor.ExecutionError{Kind: executor.FailureProtocolError, Message: "controlled retry", ReplaySafe: true}
				}
				return writeModule(name, n, req)
			}
			code := 10
			if limit == 0 {
				code = 2
			}
			b := f.resume(code, a, "revise", "--target", "api", "--feedback", "revise")
			f.resume(1, a, "approve")
			if b.Delivery != nil || len(b.Recoveries) != 1 || b.Recoveries[0].Pin == nil || b.Attempts[2].Base != old.Commit || b.Attempts[2].Resolution != "restored" || len(f.probe.calls) != 3+limit || b.Used["api"].Protocol != limit || b.Used["api"].Review != 1 {
				t.Fatal(b.Attempts, b.Recoveries)
			}
			if worktreeFixtureGit(t, f.repo, "show", b.Recoveries[0].Pin.Ref+":unowned") != "unpublished" {
				t.Fatal("missing evidence")
			}
			assertWorktreeFixtureAbsent(t, filepath.Join(f.probe.calls[2].Workspace, "unowned"))
			checkCharges(t, ledger, 3+limit)
			for i, check := range b.Checks {
				if check.Revoked != (i < len(a.Checks)) {
					t.Fatal("incorrect verifier invalidation", b.Checks)
				}
			}
			if limit == 0 {
				if b.Status != "max_steps_exceeded" || len(b.Versions["api"]) != 1 {
					t.Fatal(b.Status)
				}
				return
			}
			last := b.Attempts[3]
			if last.Round != 2 || b.Attempts[2].Round != 2 || last.Mode != "retry" || last.Session != "new" || last.Base != old.Commit || last.Tree != b.Attempts[2].Tree || last.Version != 2 || b.Interrupt.Kind != "review_required" || len(b.Checks) != 6 || b.Results["client"].Commit != a.Results["client"].Commit || b.Interrupt.Commit == a.Interrupt.Commit {
				t.Fatal(b.Attempts, b.Interrupt)
			}
			if f.resume(0, b, "approve").Delivery == nil {
				t.Fatal("no verified delivery")
			}
		})
	}
}

func TestP9CrossGraphRollback(t *testing.T) {
	f, a := seedGraph(t)
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if err := writeModule(name, n, req); err != nil {
			return err
		}
		return &executor.ExecutionError{Kind: executor.FailureProtocolError, ReplaySafe: true, Message: "controlled fault"}
	}
	b := f.nextGraph(1, a, "["+continuedAPI+"]")
	seed := a.Results["seed"]
	if len(f.probe.calls) != 2 || b.Attempts[1].Resolution != "restored" || b.Error == nil || !strings.Contains(b.Error.Message, "required session") || b.Attempts[1].Base != seed.Commit || b.Trees[0].Head != seed.Commit || worktreeFixtureGit(t, b.Trees[0].Spec.WorktreePath, "rev-parse", "HEAD") != seed.Commit || len(b.Versions["api"]) != 0 || b.Delivery != nil {
		t.Fatal(b.Attempts, b.Error)
	}
	if _, ok := readPlanState(t, b.ID).Sessions["api"]; ok {
		t.Fatal("reused rolled-back session")
	}
	historic := f.call(0, "status", "--run-id", b.ID, "--graph", "1")
	if historic.Results["seed"].Commit != seed.Commit || worktreeFixtureGit(t, f.repo, "show", historic.Trees[0].Refs[0].Ref+":seed") != "A" {
		t.Fatal("modified sealed graph")
	}
}

func TestP9UnmanagedAndRemoteBudget(t *testing.T) {
	for _, mode := range []string{"direct", "private", "worktree"} {
		t.Run(mode, func(t *testing.T) {
			f := newPlanFixture(t)
			ledger := filepath.Join(t.TempDir(), "ledger")
			effects := 0
			f.probe.write = func(_ string, _ int, req executor.ExecuteRequest) error {
				effects++
				if err := os.WriteFile(filepath.Join(req.Workspace, "external"), []byte("preserve"), 0600); err != nil {
					return err
				}
				return &executor.ExecutionError{Kind: executor.FailureRequestBudget, Message: "remote quota"}
			}
			args := []string{"run", "--executor", "fake", "--task", "test", "--budget-ledger", ledger, "--max-live-turns", "2"}
			if mode != "private" {
				args = append(args, "--workspace", f.repo, "--workspace-mode", mode)
			}
			v := f.call(1, args...)
			if effects != 1 || len(f.probe.calls) != 1 || v.Attempts[0].Blocked || len(v.Recoveries) != 1 || v.Status != workflow.StatusFailed {
				t.Fatal(v.Attempts)
			}
			if mode == "worktree" {
				if !v.Recoveries[0].Applied || v.Recoveries[0].Pin == nil {
					t.Fatal(v.Recoveries)
				}
			} else if v.Recoveries[0].Applied || string(readExecutorFile(t, filepath.Join(f.probe.calls[0].Workspace, "external"))) != "preserve" {
				t.Fatal("unmanaged workspace changed")
			}
			f.call(1, "runs", "recover", "--run-id", v.ID, "--to-pause")
			checkCharges(t, ledger, 1)
		})
	}
}

// A26. Even a real, intact result with the same local ID, binding and
// version from an earlier graph cannot replace the current publication.
func TestP9WrongGraphPublication(t *testing.T) {
	for _, mode := range []string{"wrong-graph", "missing-version", "unrelated-version"} {
		t.Run(mode, func(t *testing.T) {
			f := newPlanFixture(t)
			f.probe.write = nil
			v := f.call(10, "run", "--hold", "--plan", "testdata/ordinary.json")
			next := f.nextGraph(10, v, `[{"id":"task","executor":"fake","task":"Read the provided text"}]`)
			s := readPlanState(t, next.ID)
			switch mode {
			case "wrong-graph":
				s.Results["task"] = v.Results["task"]
				s.Versions["task"] = v.Versions["task"]
			case "missing-version":
				result := s.Results["task"]
				result.Version = 0
				s.Results["task"] = result
			case "unrelated-version":
				result := v.Results["task"]
				result.Version = 2
				s.Results["task"] = result
				s.Versions["task"] = append(s.Versions["task"], result)
			}
			s.Status, s.Interrupt = workflow.StatusRunning, nil
			store, err := storage.New(os.Getenv("CSM_STATE_DIR"), storage.StaticGraph)
			if err != nil {
				t.Fatal(err)
			}
			h, err := store.ReadPlan(v.ID)
			if err != nil {
				t.Fatal(err)
			}
			h.Status = s.Status
			if err = store.SavePlan(h, s); err != nil {
				t.Fatal(err)
			}
			recovered := f.call(1, "runs", "recover", "--run-id", v.ID, "--to-pause")
			if recovered.Error == nil || recovered.Error.Node != "task" || recovered.Error.Code != "publication_integrity" || recovered.Status != "failed" || len(f.probe.calls) != 2 {
				t.Fatal(recovered.Error)
			}
			f.finish(1, next)
			if len(readPlanState(t, next.ID).Versions["task"]) != len(s.Versions["task"]) {
				t.Fatal("recovery manufactured a new version")
			}
		})
	}
}

func TestP9UnownedHead(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = func(_ string, _ int, req executor.ExecuteRequest) error {
		if err := os.WriteFile(filepath.Join(req.Workspace, "foreign"), []byte("other"), 0600); err != nil {
			return err
		}
		worktreeFixtureGit(t, req.Workspace, "add", "foreign")
		worktreeFixtureGit(t, req.Workspace, "-c", "user.name=Other", "-c", "user.email=other@local", "commit", "-qm", "CSM task build")
		return errors.New("unexpected commit")
	}
	v := f.call(1, "run", "--workspace", f.repo, "--workspace-mode", "worktree", "--executor", "fake", "--task", "test")
	path := f.probe.calls[0].Workspace
	if v.Status != "failed" || len(v.Recoveries) != 1 || v.Recoveries[0].Applied || worktreeFixtureGit(t, path, "show", "HEAD:foreign") != "other" || worktreeFixtureGit(t, path, "rev-parse", "HEAD^") != v.Base || len(f.probe.calls) != 1 {
		t.Fatal(v.Error, v.Recoveries)
	}
}

func TestP9RetiredDecisions(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = nil
	v := f.call(10, "run", "--plan", "testdata/ordinary.json", "--hold", "--max-live-turns", "3")
	root := os.Getenv("CSM_STATE_DIR")
	before := treeSnapshot(t, root)
	for _, arg := range []string{"--scene=old", "--attempt=1", "--continue-session", "--decision=abort", "--decision=accept", "--decision=continue", "--decision=rollback"} {
		f.call(1, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, arg, "--summary", "retired")
		if !maps.Equal(before, treeSnapshot(t, root)) || len(f.probe.calls) != 1 {
			t.Fatal("retired action changed run", arg)
		}
	}
	f.call(2, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--abort")
}

func TestP9DeadlineDuringRetry(t *testing.T) {
	f := newPlanFixture(t)
	ledger := filepath.Join(t.TempDir(), "ledger")
	f.probe.write = func(_ string, _ int, _ executor.ExecuteRequest) error {
		return &executor.ExecutionError{Kind: executor.FailureEnvError, Retryable: true, ReplaySafe: true, Message: "before launch"}
	}
	v := f.call(124, "run", "--workspace", f.repo, "--workspace-mode", "worktree", "--executor", "fake", "--task", "test", "--timeout", "4s", "--retry-backoff", "8s", "--max-live-turns", "2", "--budget-ledger", ledger)
	if len(f.probe.calls) != 1 || v.Status != workflow.StatusTimedOut || v.Attempts[0].Disposition != "retry" {
		t.Fatal(v.Attempts, v.Error)
	}
	f.call(1, "runs", "recover", "--run-id", v.ID, "--to-pause")
	checkCharges(t, ledger, 1)
}

// A24. A lost repair must not be accepted as output. The independent
// branch survives, and only the new verified integration can be approved.
func TestP9RecoveryDownstream(t *testing.T) {
	for _, retain := range []bool{false, true} {
		t.Run(fmt.Sprint(retain), func(t *testing.T) {
			f := newForumFixture(t, retain, nil, 0)
			f.p.Budgets.PerTask.Protocol = 1
			ledger := filepath.Join(t.TempDir(), "charges")
			a := f.startForum(10, "forum", "--budget-ledger", ledger, "--max-live-turns", "6")
			f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
				if err := f.defaultWrite(name, n, req); err != nil {
					return err
				}
				if n == 4 && strings.Contains(req.Prompt, "Task ID: database\n") {
					return &executor.ExecutionError{Kind: executor.FailureProtocolError, ReplaySafe: true, Message: "interrupted repair"}
				}
				return nil
			}
			c := f.resume(10, a, "revise", "--target", "database", "--feedback", "fix invalid author")
			if len(c.Recoveries) != 1 || c.Recoveries[0].Stage != "restored" || c.Attempts[3].Version != 0 || c.Attempts[4].Session != "new" || c.Attempts[4].Round != 2 {
				t.Fatal("unexpected replay", c.Recoveries, c.Attempts)
			}
			if c.Results["database"].Version != 2 || c.Results["database"].Commit == a.Results["database"].Commit || c.Results["frontend"].Commit != a.Results["frontend"].Commit || !c.Nodes["frontend"].Reused || c.Results["backend"].Commit == a.Results["backend"].Commit || c.Interrupt.Kind != "review_required" || c.Interrupt.ID == a.Interrupt.ID || c.Interrupt.Commit == a.Interrupt.Commit {
				t.Fatal("incorrect invalidation", c.Interrupt)
			}
			f.resume(1, a, "approve")
			if retain {
				if len(f.probe.calls) != 5 || len(c.Retentions) != 1 || c.Retentions[0].Disposition != "confirmed" || c.Retentions[0].VerifiedCommit != c.Interrupt.Commit {
					t.Fatal("candidate unverified", c.Retentions)
				}
			} else if len(f.probe.calls) != 6 {
				t.Fatal("stale dependent retained")
			}
			d := f.resume(0, c, "approve")
			checkCharges(t, ledger, len(f.probe.calls))
			if d.Delivery == nil || d.Delivery.FinalCommit != d.Delivery.VerifiedCommit || d.Delivery.VerifiedCommit != c.Interrupt.Commit || !strings.Contains(worktreeFixtureGit(t, f.repo, "show", d.Delivery.FinalCommit+":db.py"), "fixed") || !strings.Contains(worktreeFixtureGit(t, f.repo, "show", a.Results["database"].Commit+":db.py"), "bug") {
				t.Fatal("lost version")
			}
		})
	}
}
