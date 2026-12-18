package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/fake"
)

func resolveArgs(t *testing.T, v planView, choice string) []string {
	t.Helper()
	e := v.Recovery
	if e == nil || v.Interrupt == nil || e.Scene == "" || v.Interrupt.Kind != "uncertain_effects" {
		t.Fatalf("missing recovery %+v %+v", v.Interrupt, e)
	}
	args := []string{"resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--graph", fmt.Sprint(e.Graph), "--target", e.Task, "--attempt", fmt.Sprint(e.Attempt), "--scene", e.Scene, "--decision", choice, "--summary", "Local changes inspected. External state checked."}
	if choice == "continue" {
		args = append(args, "--feedback", "check existing edits and finish validation")
	}
	return args
}
func dirtyProbe(f *planFixture) {
	f.p.MaxParallel = 1
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if err := writeModule(name, n, req); err != nil {
			return err
		}
		if n == 1 {
			return &executor.ExecutionError{Kind: executor.FailureProtocolError, Message: "lost output"}
		}
		return nil
	}
}

func TestP8Resolution(t *testing.T) {
	for _, choice := range []string{"accept", "continue", "rollback", "abort"} {
		t.Run(choice, func(t *testing.T) {
			f := newPlanFixture(t)
			dirtyProbe(f)
			ledger := filepath.Join(t.TempDir(), "charges")
			v := f.start(10, "repair", "--budget-ledger", ledger, "--max-live-turns", "6")
			args := resolveArgs(t, v, choice)
			e := v.Recovery
			if !slices.Contains(e.Actions, choice) || e.Receipt != "failure" || len(e.Downstream) < 2 || e.Ledger == nil || e.Ledger.TotalConsumed != 1 {
				t.Fatalf("evidence %+v", e)
			}
			path := f.probe.calls[0].Workspace
			file := filepath.Join(path, "server/value.txt")
			writeWorktreeFixtureFile(t, file, "new changes")
			f.call(1, args...)
			if string(readExecutorFile(t, file)) != "new changes" {
				t.Fatal("stale decision modified checkout")
			}
			writeWorktreeFixtureFile(t, file, "ready\n")
			for _, field := range []string{"--target", "--attempt", "--interrupt-id", "--graph", "--scene"} {
				stale := slices.Clone(args)
				stale[slices.Index(stale, field)+1] = "9"
				f.call(1, stale...)
			}
			if len(f.probe.calls) != 1 {
				t.Fatal("unauthorized execution")
			}
			checkCharges(t, ledger, 1)
			if choice == "abort" {
				b := f.call(2, args...)
				if len(b.Recoveries) != 1 || b.Delivery != nil || string(readExecutorFile(t, file)) != "ready\n" {
					t.Fatal("lost abort evidence")
				}
				f.call(1, args...)
				if after := f.call(0, "runs", "recover", "--run-id", v.ID); after.Recovery != nil || after.Status != "aborted" || b.Attempts[0].Resolution != "abort" {
					t.Fatal("terminal run still advertises recovery", after)
				}
				return
			}
			if choice == "continue" {
				f.call(1, append(args, "--continue-session")...)
			}
			b := f.call(10, args...)
			f.call(1, args...)
			if len(b.Recoveries) != 1 || !b.Recoveries[0].Applied || b.Attempts[0].Error == "" || b.Attempts[0].Resolution != choice {
				t.Fatal(b.Recoveries, b.Attempts)
			}
			count := 3
			if choice == "rollback" {
				if b.Interrupt.Kind != "recovered" || len(f.probe.calls) != 1 || worktreeFixtureGit(t, path, "rev-parse", "HEAD") != v.Base {
					t.Fatal("wrong rollback")
				}
				assertWorktreeFixtureAbsent(t, file)
				pin := b.Recoveries[0].Pin
				if worktreeFixtureGit(t, f.repo, "show", pin.Ref+":server/value.txt") != "ready" {
					t.Fatal("lost preserved snapshot")
				}
				b = f.call(10, "resume", "--run-id", b.ID, "--interrupt-id", b.Interrupt.ID, "--resume-build")
			}
			if choice == "accept" {
				count = 2
				if b.Results["api"].Recovery != 1 || b.Attempts[0].Commit != "" || b.Results["api"].Commit != b.Recoveries[0].Pin.CommitSHA {
					t.Fatal("lost provenance or forged receipt")
				}
			} else {
				req := f.probe.calls[1]
				if req.Workspace != path || req.Session.Action != "new" || choice == "continue" && (!strings.Contains(req.Prompt, "Attempt 1") || !strings.Contains(req.Prompt, "server/value.txt") || !strings.Contains(req.Prompt, "finish validation")) {
					t.Fatal("no context or wrong checkout", req.Prompt)
				}
			}
			if b.Interrupt.Kind != "review_required" || len(b.Checks) != 3 || len(f.probe.calls) != count || b.Delivery != nil {
				t.Fatal("bypassed review", b.Interrupt)
			}
			done := f.resume(0, b, "approve")
			if done.Delivery.FinalCommit != done.Delivery.VerifiedCommit || worktreeFixtureGit(t, f.repo, "show", done.Delivery.FinalCommit+":server/value.txt") != "ready" {
				t.Fatal(done.Delivery)
			}
			checkCharges(t, ledger, count)
		})
	}
}

func TestP8AcceptScopeAndBudget(t *testing.T) {
	f := newPlanFixture(t)
	dirtyProbe(f)
	f.probe.write = func(_ string, _ int, req executor.ExecuteRequest) error {
		if err := os.WriteFile(filepath.Join(req.Workspace, "unowned"), []byte("bad"), 0600); err != nil {
			return err
		}
		return errors.New("error")
	}
	a := f.start(10, "unowned", "--max-live-turns", "1")
	f.call(1, resolveArgs(t, a, "accept")...)
	f.call(1, resolveArgs(t, a, "continue")...)
	if slices.Contains(a.Recovery.Actions, "accept") || len(f.probe.calls) != 1 || worktreeFixtureGit(t, f.probe.calls[0].Workspace, "rev-parse", "HEAD") != a.Base {
		t.Fatal(a.Recovery)
	}
}

func TestP8RecoveryDownstream(t *testing.T) {
	for _, retain := range []bool{false, true} {
		t.Run(fmt.Sprint(retain), func(t *testing.T) {
			f := newForumFixture(t, retain, nil, 0)
			a := f.startForum(10, "forum")
			f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
				if err := f.defaultWrite(name, n, req); err != nil {
					return err
				}
				if strings.Contains(req.Prompt, "Task ID: database\n") {
					return errors.New("interrupted repair")
				}
				return nil
			}
			b := f.resume(10, a, "revise", "--target", "database", "--feedback", "fix invalid author")
			c := f.call(10, resolveArgs(t, b, "accept")...)
			if c.Results["database"].Version != 2 || c.Results["database"].Commit == a.Results["database"].Commit || c.Results["frontend"].Commit != a.Results["frontend"].Commit || !c.Nodes["frontend"].Reused || c.Results["backend"].Commit == a.Results["backend"].Commit || c.Interrupt.Kind != "review_required" || c.Interrupt.ID == a.Interrupt.ID || c.Interrupt.Commit == a.Interrupt.Commit {
				t.Fatal("incorrect invalidation", c.Interrupt)
			}
			f.resume(1, a, "approve")
			if retain {
				if len(f.probe.calls) != 4 || len(c.Retentions) != 1 || c.Retentions[0].Disposition != "confirmed" || c.Retentions[0].VerifiedCommit != c.Interrupt.Commit {
					t.Fatal("candidate unverified", c.Retentions)
				}
			} else if len(f.probe.calls) != 5 {
				t.Fatal("stale dependent retained")
			}
			d := f.resume(0, c, "approve")
			if d.Delivery.VerifiedCommit != c.Interrupt.Commit || !strings.Contains(worktreeFixtureGit(t, f.repo, "show", d.Delivery.FinalCommit+":db.py"), "fixed") || !strings.Contains(worktreeFixtureGit(t, f.repo, "show", a.Results["database"].Commit+":db.py"), "bug") {
				t.Fatal("lost version")
			}
		})
	}
}

func TestP8DirectRecovery(t *testing.T) {
	f := newPlanFixture(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "external")
	f.probe.write = func(_ string, n int, req executor.ExecuteRequest) error {
		if n == 1 {
			if err := os.WriteFile(file, []byte("external action already sent"), 0600); err != nil {
				return err
			}
			return errors.New("unknown external acknowledgement")
		}
		if !strings.Contains(req.Prompt, "finish validation") || !strings.Contains(req.Prompt, "Do not repeat") {
			return errors.New("blind replay")
		}
		return nil
	}
	ledger := filepath.Join(t.TempDir(), "ledger")
	v := f.call(1, "run", "--workspace", dir, "--task", "record response", "--executor", "fake", "--workspace-mode", "direct", "--budget-ledger", ledger)
	if before := f.call(0, "runs", "recover", "--run-id", v.ID); before.Recovery == nil || len(before.Recovery.Actions) != 0 {
		t.Fatal("unbound recovery actions before pause", before)
	}
	a := f.call(0, "runs", "recover", "--run-id", v.ID, "--to-pause")
	for _, choice := range []string{"accept", "rollback"} {
		f.call(1, resolveArgs(t, a, choice)...)
	}
	f.call(1, "resume", "--run-id", v.ID, "--interrupt-id", a.Interrupt.ID, "--resume-build")
	args := resolveArgs(t, a, "continue")
	writeWorktreeFixtureFile(t, file, "changed")
	f.call(1, args...)
	if len(f.probe.calls) != 1 || string(readExecutorFile(t, file)) != "changed" {
		t.Fatal("unapproved changes")
	}
	checkCharges(t, ledger, 1)
	updated := f.call(0, "runs", "recover", "--run-id", v.ID)
	if updated.Recovery == nil || updated.Recovery.Scene == a.Recovery.Scene {
		t.Fatal("did not refresh evidence")
	}
	args = resolveArgs(t, updated, "continue")
	b := f.call(0, args...)
	if len(f.probe.calls) != 2 || b.Delivery != nil || b.Results["task"].Recovery != 1 {
		t.Fatal("bad explicit continuation")
	}
	checkCharges(t, ledger, 2)
}

func TestP8ParallelDecisions(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.overlap = make(chan struct{})
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if err := writeModule(name, n, req); err != nil {
			return err
		}
		return errors.New("missing receipt")
	}
	a := f.start(10, "both")
	if len(a.Attempts) != 2 || f.probe.peak != 2 {
		t.Fatal(a.Attempts)
	}
	one := resolveArgs(t, a, "accept")
	b := f.call(10, one...)
	f.call(1, one...)
	if b.Recovery == nil || b.Recovery.Attempt == a.Recovery.Attempt || len(f.probe.calls) != 2 || len(b.Checks) > 0 {
		t.Fatal("lost another intent", b.Recovery)
	}
	c := f.call(10, resolveArgs(t, b, "accept")...)
	if len(c.Recoveries) != 2 || len(f.probe.calls) != 2 || c.Interrupt.Kind != "review_required" || len(c.Checks) != 3 {
		t.Fatal(c.Interrupt)
	}
}

func TestP8ContinueBoundSession(t *testing.T) {
	f, a := seedGraph(t)
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if err := writeModule(name, n, req); err != nil {
			return err
		}
		if n == 2 {
			return errors.New("lost acknowledgement")
		}
		return nil
	}
	b := f.nextGraph(10, a, "["+continuedAPI+"]")
	args := append(resolveArgs(t, b, "continue"), "--continue-session")
	if !b.Recovery.Session {
		t.Fatal(b.Recovery)
	}
	c := f.call(10, args...)
	if c.Interrupt.Kind != "graph_complete" || len(f.probe.calls) != 3 || f.probe.calls[2].Session.Action != "continue" || f.probe.calls[2].Dirs.SessionDataDir != f.probe.calls[0].Dirs.SessionDataDir || worktreeFixtureGit(t, f.repo, "rev-parse", c.Results["api"].Commit+"^") != a.Results["seed"].Commit {
		t.Fatal("failed to continue bound session")
	}
}

// A CEPP executor can report the same failure kind as a local admission
// refusal. Once Execute has run, a provider's label is not proof of zero work.
func TestP8ExecutorReportsBudgetAfterWrite(t *testing.T) {
	for _, capped := range []bool{false, true} {
		t.Run(fmt.Sprint(capped), func(t *testing.T) {
			f := newPlanFixture(t)
			f.p.MaxParallel = 1
			f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
				if err := writeModule(name, n, req); err != nil {
					return err
				}
				return &executor.ExecutionError{Outcome: executor.OutcomeFailed, Kind: executor.FailureRequestBudget, Message: "remote budget depleted"}
			}
			ledger := filepath.Join(t.TempDir(), "charges")
			var options []string
			if capped {
				options = []string{"--budget-ledger", ledger, "--max-live-turns", "1"}
			}
			v := f.start(10, "remote-budget", options...)
			if len(f.probe.calls) != 1 || v.Attempts[0].Blocked || v.Attempts[0].Disposition != "halt" || v.Recovery == nil || v.Recovery.Receipt != "failure" {
				t.Fatal("lost actual dispatch", v.Attempts, v.Recovery)
			}
			f.call(1, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--resume-build")
			if capped {
				f.call(1, resolveArgs(t, v, "continue")...)
				checkCharges(t, ledger, 1)
			}
			if len(f.probe.calls) != 1 || string(readExecutorFile(t, filepath.Join(f.probe.calls[0].Workspace, "server/value.txt"))) != "ready\n" {
				t.Fatal("unapproved execution")
			}
		})
	}
}

// A20. Restart the CLI in a different process with the same pinned test
// executable and a fresh probe. The parent also checks the on-disk charges.
func TestP8MixedResolution(t *testing.T) {
	if pause := os.Getenv("CSM_TEST_MIXED_PAUSE"); pause != "" {
		f := &planFixture{t: t, probe: &planProbe{Executor: fake.New(fake.Config{}), write: writeModule}}
		v := f.call(10, "resume", "--run-id", "mixed", "--interrupt-id", pause, "--resume-build")
		if len(f.probe.calls) != len(v.Attempts)-2 || v.Interrupt.Kind != "review_required" {
			t.Fatal("wrong execution count after restart", len(f.probe.calls), v.Interrupt)
		}
		return
	}
	for _, pair := range [][2]string{{"rollback", "accept"}, {"accept", "rollback"}, {"rollback", "continue"}, {"continue", "rollback"}, {"rollback", "rollback"}} {
		t.Run(strings.Join(pair[:], "-"), func(t *testing.T) {
			f := newPlanFixture(t)
			f.probe.overlap = make(chan struct{})
			f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
				if err := writeModule(name, n, req); err != nil {
					return err
				}
				return errors.New("missing receipt")
			}
			ledger := filepath.Join(t.TempDir(), "charges")
			want := 4
			if slices.Contains(pair[:], "accept") {
				want--
			}
			v := f.start(10, "mixed", "--budget-ledger", ledger, "--max-live-turns", fmt.Sprint(want))
			var accepted, pin string
			waiting := map[string]string{}
			for _, choice := range pair {
				args := resolveArgs(t, v, choice)
				task := v.Recovery.Task
				v = f.call(10, args...)
				f.call(1, args...)
				if len(f.probe.calls) != 2 || len(v.Attempts) != 2 || len(v.Checks) != 0 {
					t.Fatal("dispatch before authorization", v.Interrupt)
				}
				checkCharges(t, ledger, 2)
				if choice == "accept" {
					accepted, pin = task, v.Results[task].Commit
				} else {
					waiting[task] = choice
				}
			}
			// Either worker can start first. The recovered interrupt names
			// the first pending rollback in graph declaration order.
			var rollback string
			for _, task := range f.p.Tasks {
				if waiting[task.ID] == "rollback" {
					rollback = task.ID
					break
				}
			}
			if len(waiting) != want-2 || rollback == "" || v.Interrupt.Kind != "recovered" || v.Interrupt.Task != rollback || len(v.Recoveries) != 2 {
				t.Fatal(v.Interrupt, waiting)
			}
			for range 2 {
				q := f.call(0, "runs", "recover", "--run-id", v.ID)
				if q.Interrupt.ID != v.Interrupt.ID || q.Recovery != nil {
					t.Fatal("changed pending authorization", q.Interrupt)
				}
				f.call(1, "runs", "recover", "--run-id", v.ID, "--to-pause")
			}
			checkCharges(t, ledger, 2)
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestP8MixedResolution$")
			cmd.Env = append(os.Environ(), "CSM_TEST_MIXED_PAUSE="+v.Interrupt.ID)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("restart: %s %v", out, err)
			}
			f.call(1, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--resume-build")
			done := f.call(0, "status", "--run-id", v.ID)
			if len(done.Attempts) != want || len(done.Checks) != 3 || done.Interrupt.Kind != "review_required" || done.Delivery != nil {
				t.Fatal("invalid review after restart", done.Interrupt)
			}
			if accepted != "" && (pin == "" || done.Results[accepted].Commit != pin || !done.Nodes[accepted].Reused) {
				t.Fatal("rebuilt accepted sibling")
			}
			for _, a := range done.Attempts[2:] {
				if a.Mode != "recovery" || a.Task == accepted || waiting[a.Task] == "" {
					t.Fatal("unexpected or duplicate attempt after restart", a)
				}
				delete(waiting, a.Task)
			}
			if len(waiting) != 0 {
				t.Fatal("missing authorized attempts", waiting)
			}
			checkCharges(t, ledger, want)
		})
	}
}
