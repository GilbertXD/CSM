package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// Build a private CLI with barriers at actual durable writes. The production
// binary never reads fault flags. The child is killed by the parent, so the
// test cannot rely on unwinding, closing locks or returning through the CLI.
func crashBinary(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{}
	replace := func(path, needle, patch string) {
		source := filepath.Join(root, path)
		data := string(readExecutorFile(t, source))
		if strings.Count(data, needle) != 1 {
			t.Fatal("missing fault site", path)
		}
		target := filepath.Join(dir, filepath.Base(path))
		writeWorktreeFixtureFile(t, target, strings.Replace(data, needle, patch, 1))
		files[source] = target
	}
	replace("internal/orchestration/record.go", "return r.Store.SavePlan(h, s)", `
    point:=os.Getenv("TEST_CRASH")
    if point=="fail-intent" && len(s.Attempts)>0 && s.Attempts[0].Finished.IsZero(){return fmt.Errorf("injected save error")}
    if point=="fail-bind" && len(s.Attempts)>0 && s.Attempts[0].Charge!="" && s.Attempts[0].Finished.IsZero(){return fmt.Errorf("injected binding failure")}
    if point=="applied" && len(s.Recoveries)>0 && s.Recoveries[0].Applied{
        if err:=os.WriteFile(os.Getenv("TEST_MARK"),[]byte(point),0600);err!=nil{return err}
        time.Sleep(20*time.Second)
    }
    // Reproduce a pre-fix schema 17 retry with no independent replay evidence.
    if point=="old-retry" && len(s.Attempts)>0 {s.Attempts[0].ReplaySafe=false}
    if err:=r.Store.SavePlan(h,s);err!=nil{return err}
    if point=="sync-error" && len(s.Results)>0 {return fmt.Errorf("injected directory sync failure after rename")}
    if point=="before-intent" && len(s.Attempts)==0 && len(s.Nodes)>0 {
        if err:=os.WriteFile(os.Getenv("TEST_MARK"),[]byte(point),0600);err!=nil{return err}
        time.Sleep(20*time.Second)
    }
    if len(s.Attempts)==0{return nil}
    a:=s.Attempts[0]
    if (point=="old-retry" || point=="safe-retry") && a.Disposition=="retry" ||
       point=="bound" && a.Charge!="" || point=="intent"&&a.Disposition=="intent" || point=="prepared"&&a.Prepared!=nil || point=="failed"&&s.Status==workflow.StatusRunning&&s.Nodes[a.Task].State=="failed" ||
       point=="published"&&s.Status==workflow.StatusRunning&&s.Results[a.Task].Version>0 ||
       point=="resolving"&&strings.HasPrefix(s.InFlight,"resolve ") {
        if err:=os.WriteFile(os.Getenv("TEST_MARK"),[]byte(point),0600);err!=nil{return err}
        time.Sleep(20*time.Second)
    }
    return nil`)
	key := filepath.Join(root, "internal/orchestration/record.go")
	data := string(readExecutorFile(t, files[key]))
	writeWorktreeFixtureFile(t, files[key], strings.Replace(data, "import (", "import (\n \"os\"", 1))
	replace("internal/executor/fake/fake.go", "case ScenarioProtocolThenPass, ScenarioProtocolAlways:\n\t\t\treturn exitProtocol", `case ScenarioDirtyFailThenPass:
            if _,err:=os.Stat("test-pause");err==nil{time.Sleep(1200*time.Millisecond)}
            return exitTransient
        case ScenarioProtocolThenPass, ScenarioProtocolAlways:
            return exitProtocol`)
	overlay, err := json.Marshal(map[string]any{"Replace": files})
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "overlay.json")
	writeWorktreeFixtureFile(t, name, string(overlay))
	binary := filepath.Join(dir, "csm")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-overlay", name, "-o", binary, "./cmd/csm")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("overlay build: %s %v", out, err)
	}
	return binary
}

func stopAt(t *testing.T, binary, stage, mark string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Env = append(os.Environ(), "TEST_CRASH="+stage, "TEST_MARK="+mark)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if b, err := os.ReadFile(mark); err == nil && len(b) > 0 {
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != -1 {
				t.Fatal("child was not killed", err)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("did not reach", stage)
}

func checkCharges(t *testing.T, path string, n int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if n == 0 && os.IsNotExist(err) {
		return
	}
	var l dispatchbudget.LedgerState
	if err != nil || json.Unmarshal(data, &l) != nil || len(l.Entries) != n {
		t.Fatalf("ledger %s %v expected %d", data, err, n)
	}
	for _, e := range l.Entries {
		if !e.Consumed {
			t.Fatal("charge released", e)
		}
	}
}

func TestP8AttemptCrash(t *testing.T) {
	binary := crashBinary(t)
	production := buildCSM(t)
	for _, test := range []struct {
		id    int
		stage string
	}{{14, "fail-intent"}, {14, "fail-bind"}, {15, "intent"}, {15, "bound"}, {16, "editing"}, {17, "failed"}, {18, "published"}} {
		stage := test.stage
		t.Run(fmt.Sprintf("A%d-%s", test.id, stage), func(t *testing.T) {
			orchestrationRepo(t)
			dir := t.TempDir()
			mark := filepath.Join(t.TempDir(), "saved")
			ledger := filepath.Join(t.TempDir(), "ledger.json")
			args := []string{"run", "--run-id", "window", "--workspace", dir, "--workspace-mode", "direct", "--executor", "fake", "--task", "write", "--budget-ledger", ledger, "--max-live-turns", "3"}
			if stage != "published" {
				args = append(args, "--executor-config", `{"scenario":"dirty_fail_then_pass"}`)
			}
			edit := filepath.Join(dir, "failed-edit.txt")
			if stage == "editing" {
				mark = edit
				writeWorktreeFixtureFile(t, filepath.Join(dir, "test-pause"), "ready")
			}
			if stage == "fail-bind" {
				t.Setenv("TEST_CRASH", stage)
				var v planView
				runProcessDiscovery(t, binary, 2, &v, args...)
				var l dispatchbudget.LedgerState
				if err := json.Unmarshal(readExecutorFile(t, ledger), &l); err != nil || len(l.Entries) != 1 || l.Entries[0].Consumed || l.Entries[0].FailureKind != "binding_failed" ||
					len(v.Attempts) != 1 || v.Attempts[0].Charge != l.Entries[0].ID || v.Attempts[0].Disposition != "not_started" || !v.Attempts[0].Blocked || v.Usage.TotalSteps != 0 {
					t.Fatal("failed launch reservation", err, l, v.Attempts)
				}
				assertWorktreeFixtureAbsent(t, edit)
				return
			}
			if stage == "fail-intent" {
				t.Setenv("TEST_CRASH", stage)
				var v planView
				runProcessDiscovery(t, binary, 1, &v, args...)
				if len(v.Attempts) != 1 || !v.Attempts[0].Blocked || v.Usage.TotalSteps != 0 {
					t.Fatal(v.Attempts)
				}
				checkCharges(t, ledger, 0)
				assertWorktreeFixtureAbsent(t, edit)
				return
			}
			stopAt(t, binary, stage, mark, args...)
			s := readPlanState(t, "window")
			if len(s.Attempts) != 1 || s.Status != workflow.StatusRunning {
				t.Fatal(s.Status, s.Attempts)
			}
			if stage == "failed" && (s.Nodes["task"].State != "failed" || s.Attempts[0].Finished.IsZero() || s.Attempts[0].Error == "") {
				t.Fatal("missed failure window")
			}
			if stage == "intent" {
				checkCharges(t, ledger, 0)
				assertWorktreeFixtureAbsent(t, edit)
			} else {
				checkCharges(t, ledger, 1)
			}
			if stage == "editing" {
				if !s.Attempts[0].Finished.IsZero() {
					t.Fatal("missed open intent")
				}
				var leases struct {
					Active bool `json:"residual_process_active"`
				}
				deadline := time.Now().Add(8 * time.Second)
				for {
					runProcessDiscovery(t, production, 0, &leases, "runs", "recover", "--run-id", "window")
					if !leases.Active {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("process lease did not drain")
					}
					time.Sleep(50 * time.Millisecond)
				}
			}
			var v planView
			runProcessDiscovery(t, production, 0, &v, "runs", "recover", "--run-id", "window", "--to-pause")
			resume := []string{"resume", "--run-id", "window", "--interrupt-id", v.Interrupt.ID, "--resume-build"}
			if stage == "published" {
				if v.Interrupt.Kind != "recovered" {
					t.Fatal(v.Interrupt)
				}
				runProcessDiscovery(t, production, 0, &v, resume...)
				if v.Results["task"].Version != 1 || len(v.Attempts) != 1 || !v.Nodes["task"].Reused {
					t.Fatal(v.Attempts)
				}
			} else {
				if v.Interrupt.Kind != "uncertain_effects" {
					t.Fatal(v.Interrupt)
				}
				runProcessDiscovery(t, production, 1, new(map[string]any), resume...)
			}
			if stage == "bound" {
				if s.Attempts[0].Charge == "" || !s.Attempts[0].Finished.IsZero() || v.Recovery == nil || v.Recovery.Receipt != "unknown" {
					t.Fatal("missing bound reservation", s.Attempts, v.Recovery)
				}
				assertWorktreeFixtureAbsent(t, edit)
			}
			if stage == "editing" || stage == "failed" {
				if string(readExecutorFile(t, edit)) != "half-finished simulated edit\n" {
					t.Fatal("changed scene")
				}
			}
			if stage == "intent" {
				checkCharges(t, ledger, 0)
			} else {
				checkCharges(t, ledger, 1)
			}
			if len(readPlanState(t, "window").Attempts) != 1 {
				t.Fatal("replayed intent")
			}
		})
	}
}

// A20. Kill on both sides of the Git operation. Neither recovery of a
// decision nor a stale response may spend an additional dispatch.
func TestP8ResolutionCrash(t *testing.T) {
	binary := crashBinary(t)
	for _, stage := range []string{"resolving", "applied", "changed"} {
		for _, choice := range []string{"accept", "rollback"} {
			t.Run(stage+"/"+choice, func(t *testing.T) {
				repo := orchestrationRepo(t)
				ledger := filepath.Join(t.TempDir(), "ledger")
				var a, b planView
				runProcessDiscovery(t, binary, 10, &a, "run", "--run-id", "repair", "--task", "edit", "--executor", "fake", "--executor-config", `{"scenario":"dirty_fail_then_pass"}`, "--workspace", repo, "--workspace-mode", "worktree", "--budget-ledger", ledger, "--max-live-turns", "2")
				args := resolveArgs(t, a, choice)
				saved := readExecutorFile(t, ledger)
				var l dispatchbudget.LedgerState
				if err := json.Unmarshal(saved, &l); err != nil {
					t.Fatal(err)
				}
				l.Entries[0].ID = "disp-0000000000000000"
				replaced, err := json.Marshal(l)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(ledger, replaced, 0600); err != nil {
					t.Fatal(err)
				}
				runProcessDiscovery(t, binary, 1, new(map[string]any), args...)
				if err = os.WriteFile(ledger, saved, 0600); err != nil {
					t.Fatal(err)
				}
				barrier := stage
				if barrier == "changed" {
					barrier = "resolving"
				}
				stopAt(t, binary, barrier, filepath.Join(t.TempDir(), "hit"), args...)
				state := readPlanState(t, a.ID)
				if state.InFlight != "resolve 1" || state.Status != workflow.StatusRunning || len(state.Recoveries) != 1 || state.Recoveries[0].Applied {
					t.Fatal("missed intent", state.InFlight)
				}
				checkCharges(t, ledger, 1)
				recoverArgs := []string{"runs", "recover", "--run-id", a.ID, "--to-pause"}
				if stage == "changed" {
					file := filepath.Join(a.Trees[0].Spec.WorktreePath, "failed-edit.txt")
					writeWorktreeFixtureFile(t, file, "later unconfirmed edit")
					runProcessDiscovery(t, binary, 0, &b, recoverArgs...)
					runProcessDiscovery(t, binary, 1, new(map[string]any), args...)
					if b.Interrupt.Kind != "uncertain_effects" || b.Recoveries[0].Applied || string(readExecutorFile(t, file)) != "later unconfirmed edit" || worktreeFixtureGit(t, a.Trees[0].Spec.WorktreePath, "rev-parse", "HEAD") != a.Base {
						t.Fatal("overwrote newer scene")
					}
					checkCharges(t, ledger, 1)
					return
				}
				runProcessDiscovery(t, binary, 0, &b, recoverArgs...)
				runProcessDiscovery(t, binary, 1, new(map[string]any), recoverArgs...)
				runProcessDiscovery(t, binary, 1, new(map[string]any), args...)
				pin := b.Recoveries[0].Pin
				if !b.Recoveries[0].Applied || b.Interrupt.Kind != "recovered" || worktreeFixtureGit(t, repo, "show", pin.Ref+":failed-edit.txt") != "half-finished simulated edit" || len(b.Trees[0].Refs) != 1 {
					t.Fatal(b.Recoveries)
				}
				checkCharges(t, ledger, 1)
				var end planView
				runProcessDiscovery(t, binary, 0, &end, "resume", "--run-id", a.ID, "--interrupt-id", b.Interrupt.ID, "--resume-build")
				if choice == "accept" {
					if end.Results["task"].Commit != pin.CommitSHA || len(end.Attempts) != 1 {
						t.Fatal(end.Results)
					}
					checkCharges(t, ledger, 1)
				} else {
					assertWorktreeFixtureAbsent(t, filepath.Join(a.Trees[0].Spec.WorktreePath, "failed-edit.txt"))
					checkCharges(t, ledger, 2)
				}
			})
		}
	}
}

// A26. Even a reported failure after rename must not let the scheduler
// publish the in-memory failure state over the confirmed result.
func TestP9PublicationSyncFailure(t *testing.T) {
	binary := crashBinary(t)
	orchestrationRepo(t)
	t.Setenv("TEST_CRASH", "sync-error")
	ledger := filepath.Join(t.TempDir(), "charges")
	runProcessDiscovery(t, binary, 1, new(map[string]any), "run", "--run-id", "sync", "--plan", "testdata/ordinary.json", "--budget-ledger", ledger, "--max-live-turns", "2")
	t.Setenv("TEST_CRASH", "")
	s := readPlanState(t, "sync")
	if s.Status != workflow.StatusRunning || len(s.Attempts) != 1 || s.Attempts[0].Disposition != "published" || s.Results[s.Attempts[0].Task].Version != 1 {
		t.Fatal(s.Status, s.Attempts)
	}
	var v planView
	runProcessDiscovery(t, binary, 0, &v, "runs", "recover", "--run-id", "sync", "--to-pause")
	runProcessDiscovery(t, binary, 0, &v, "resume", "--run-id", "sync", "--interrupt-id", v.Interrupt.ID, "--resume-build")
	if len(v.Attempts) != 1 || !v.Nodes[s.Attempts[0].Task].Reused {
		t.Fatal(v.Attempts)
	}
	checkCharges(t, ledger, 1)
}
