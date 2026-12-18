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
    if point=="applied" && len(s.Recoveries)>0 && s.Recoveries[0].Applied ||
       point=="allocated" && len(s.Attempts)>0 && s.Attempts[0].Disposition=="intent" ||
       point=="body" && len(s.Results)>0 {
        if err:=os.WriteFile(os.Getenv("TEST_MARK"),[]byte(point),0600);err!=nil{return err}
        time.Sleep(20*time.Second)
    }
    // Corrupt the host retry proof without changing the request.
    if point=="old-retry" && len(s.Attempts)>0 && s.Attempts[0].Disposition=="retry" {s.Attempts[0].ReplaySafe=false}
    if err:=r.Store.SavePlan(h,s);err!=nil{return err}
    if (point=="sync-error" || point=="sync-parallel") && len(s.Results)>0 {
        os.Unsetenv("TEST_CRASH") // only one failing save, even with a late sibling
        return fmt.Errorf("injected directory sync failure after rename")
    }
    if point=="before-intent" && len(s.Attempts)==0 && len(s.Nodes)>0 {
        if err:=os.WriteFile(os.Getenv("TEST_MARK"),[]byte(point),0600);err!=nil{return err}
        time.Sleep(20*time.Second)
    }
    if len(s.Attempts)==0{return nil}
    a:=s.Attempts[0]
    if (point=="old-retry" || point=="safe-retry") && a.Disposition=="retry" ||
       point=="bound" && a.Charge!="" || point=="intent"&&a.Disposition=="intent" || point=="prepared"&&a.Prepared!=nil || point=="failed"&&s.Status==workflow.StatusRunning&&s.Nodes[a.Task].State=="failed" ||
       point=="published"&&s.Status==workflow.StatusRunning&&s.Results[a.Task].Version>0 ||
       point=="resolving" && len(s.Recoveries)>0 && s.Recoveries[0].Pin!=nil {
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
	replace("internal/workspace/recovery.go", "if base != p.Pin.CommitSHA {", `
    if os.Getenv("TEST_CRASH")=="pinned" {
      if err:=os.WriteFile(os.Getenv("TEST_MARK"),[]byte("hit"),0600);err!=nil{return err}
      select{}
    }
    if base != p.Pin.CommitSHA {`)
	replace("internal/orchestration/plan_execution.go", "tree.Refs = append(tree.Refs, prepared.Pin)", `
    if os.Getenv("TEST_CRASH")=="moved" {
      if err:=os.WriteFile(os.Getenv("TEST_MARK"),[]byte("hit"),0600);err!=nil{return false,err}
      time.Sleep(20*time.Second)
    }
    tree.Refs = append(tree.Refs, prepared.Pin)`)
	replace("internal/execruntime/step.go", "observed := result.Observed", `
    if name:=os.Getenv("TEST_EFFECT_FILE"); name!="" {
       f,e:=os.OpenFile(name,os.O_CREATE|os.O_APPEND|os.O_WRONLY,0600)
       if e!=nil{panic(e)}
       f.WriteString(step.StepID+"\n")
       f.Close()
       if os.Getenv("TEST_CRASH")=="sync-parallel" {
          // Both Execute calls must return before either receipt can publish.
          wait, cancel := context.WithTimeout(ctx, 10*time.Second)
          defer cancel()
          for {
             b, err := os.ReadFile(name)
             if err==nil && len(strings.Fields(string(b)))==2 {break}
             if wait.Err()!=nil {panic("workers did not overlap")}
             time.Sleep(time.Millisecond)
          }
       }
       if result.OK && len(a.Schema)>0 {if err:=os.WriteFile(filepath.Join(a.Workspace,"written"),[]byte("work"),0600);err!=nil{panic(err)}}
    }
    observed := result.Observed`)
	key = filepath.Join(root, "internal/execruntime/step.go")
	data = string(readExecutorFile(t, files[key]))
	writeWorktreeFixtureFile(t, files[key], strings.Replace(data, "import (", "import (\n \"time\"", 1))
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
			if stage == "resolving" {
				// Another process must reject takeover while this owner holds
				// the lock, even though its recovery intent is already durable.
				runProcessDiscovery(t, binary, 1, new(map[string]any), args...)
			}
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
				runProcessDiscovery(t, binary, 1, &v, args...)
				disk := readPlanState(t, "window")
				var l dispatchbudget.LedgerState
				if err := json.Unmarshal(readExecutorFile(t, ledger), &l); err != nil || len(l.Entries) != 1 || l.Entries[0].Consumed || l.Entries[0].FailureKind != "binding_failed" ||
					len(disk.Attempts) != 1 || disk.Attempts[0].Charge != "" || disk.Attempts[0].Disposition != "intent" || disk.Status != workflow.StatusRunning {
					t.Fatal("failed launch reservation", err, l, v.Attempts)
				}
				assertWorktreeFixtureAbsent(t, edit)
				return
			}
			if stage == "fail-intent" {
				t.Setenv("TEST_CRASH", stage)
				var v planView
				runProcessDiscovery(t, binary, 1, &v, args...)
				if disk := readPlanState(t, "window"); len(disk.Attempts) != 0 || disk.Status != workflow.StatusRunning {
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
			recoverCode := 1
			if stage == "published" || stage == "intent" {
				recoverCode = 0
			}
			runProcessDiscovery(t, production, recoverCode, &v, "runs", "recover", "--run-id", "window", "--to-pause")
			if recoverCode == 0 {
				if v.Interrupt.Kind != "recovered" {
					t.Fatal(v.Interrupt)
				}
				if stage == "published" {
					runProcessDiscovery(t, production, 0, &v, "resume", "--run-id", "window", "--interrupt-id", v.Interrupt.ID, "--resume-build")
					if v.Results["task"].Version != 1 || len(v.Attempts) != 1 || !v.Nodes["task"].Reused {
						t.Fatal(v.Attempts)
					}
				} else if !v.Attempts[0].Blocked || v.Usage.TotalSteps != 0 {
					t.Fatal(v.Attempts)
				}
			} else {
				if v.Status != workflow.StatusFailed || v.Interrupt != nil || v.Error.Node != "task" {
					t.Fatal(v.Status, v.Error)
				}
				runProcessDiscovery(t, production, 1, new(map[string]any), "resume", "--run-id", "window", "--interrupt-id", "stale", "--resume-build")
			}
			if stage == "bound" {
				if s.Attempts[0].Charge == "" || !s.Attempts[0].Finished.IsZero() || len(v.Recoveries) != 1 || v.Recoveries[0].Receipt != "unknown" {
					t.Fatal("missing bound reservation", s.Attempts, v.Recoveries)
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

func TestP9PublicationSyncParallel(t *testing.T) {
	binary := crashBinary(t)
	orchestrationRepo(t)
	dir := t.TempDir()
	ledger, effects := filepath.Join(dir, "charges"), filepath.Join(dir, "effects")
	t.Setenv("TEST_EFFECT_FILE", effects)
	t.Setenv("TEST_CRASH", "sync-parallel")
	plan := writeResponseFile(t, `{"version":3,"max_parallel":2,"tasks":[{"id":"left","executor":"fake","task":"left"},{"id":"right","executor":"fake","task":"right"}]}`)
	runProcessDiscovery(t, binary, 1, new(map[string]any), "run", "--run-id", "siblings", "--plan", plan, "--budget-ledger", ledger, "--max-live-turns", "3")
	t.Setenv("TEST_CRASH", "")
	s := readPlanState(t, "siblings")
	if s.Status != workflow.StatusRunning || len(s.Attempts) != 2 || len(s.Results) != 1 || len(s.Versions) != 1 {
		t.Fatal(s.Status, s.Attempts, s.Results)
	}
	var v planView
	runProcessDiscovery(t, binary, 1, &v, "runs", "recover", "--run-id", s.ID, "--to-pause")
	if v.Status != "failed" || len(v.Attempts) != 2 || len(v.Results) != 1 || len(v.Versions) != 1 || v.Error == nil || v.Delivery != nil {
		t.Fatal(v.Status, v.Error, v.Attempts)
	}
	for _, a := range s.Attempts {
		if a.Disposition == "published" {
			if a.Version != 1 || len(v.Versions[a.Task]) != 1 || v.Attempts[a.ID-1].Publication != a.Publication || v.Results[a.Task].Version != 1 {
				t.Fatal("lost confirmed sibling", a)
			}
		} else if a.Disposition != "intent" || v.Error.Node != a.Task || v.Attempts[a.ID-1].Disposition != "failed" {
			t.Fatal("late save overwrote disk", a, v.Error)
		}
	}
	checkCharges(t, ledger, 2)
	if len(strings.Fields(string(readExecutorFile(t, effects)))) != 2 {
		t.Fatal("expected exactly two effects")
	}
}

// A26/A27. A real verifier and review follow the single Builder. Count the
// worker's effect in a separate file that neither Git nor the ledger owns.
func TestP9PublicationWindows(t *testing.T) {
	binary := crashBinary(t)
	for _, stage := range []string{"before-intent", "allocated", "intent", "prepared", "pinned", "moved", "body", "published", "missing-body", "missing-pin", "changed", "resolving", "applied", "ledger"} {
		t.Run(stage, func(t *testing.T) {
			repo := orchestrationRepo(t)
			dir := t.TempDir()
			ledger := filepath.Join(dir, "charges")
			effects := filepath.Join(dir, "effects")
			t.Setenv("TEST_EFFECT_FILE", effects)
			spec := writeResponseFile(t, `[{"id":"check","kind":"custom","argv":["cmp","expected.txt","expected.txt"]}]`)
			plan := writeResponseFile(t, `{"version":3,"verification":{"checks":[{"id":"check","targets":["api"]}]},"tasks":[{"id":"api","role":"builder","executor":"fake","task":"write a file"},{"id":"verify","role":"verifier","checks":["check"],"depends_on":["api"]},{"id":"review","role":"reviewer","executor":"external","depends_on":["api","verify"],"task":"review"}]}`)
			point := stage
			switch stage {
			case "missing-body", "missing-pin":
				point = "published"
			case "changed", "resolving", "applied", "ledger":
				point = "moved"
			}
			stopAt(t, binary, point, filepath.Join(dir, "hit"), "run", "--run-id", "win", "--plan", plan, "--verify-spec", spec, "--workspace", repo, "--budget-ledger", ledger, "--max-live-turns", "2")
			s := readPlanState(t, "win")
			if len(s.Checks) != 0 || s.Delivery != nil {
				t.Fatal("premature handoff")
			}
			recoverArgs := []string{"runs", "recover", "--run-id", "win", "--to-pause"}
			before := point == "before-intent" || point == "allocated" || point == "intent"
			if before {
				checkCharges(t, ledger, 0)
				assertWorktreeFixtureAbsent(t, effects)
			} else {
				checkCharges(t, ledger, 1)
				if point != "published" && (len(s.Versions["api"]) != 0 || s.Attempts[0].Prepared == nil) {
					t.Fatal("orphan published", s.Attempts)
				}
			}
			var v planView
			switch stage {
			case "before-intent", "intent", "allocated", "published":
				runProcessDiscovery(t, binary, 0, &v, recoverArgs...)
				if v.Interrupt.Kind != "recovered" {
					t.Fatal(v.Interrupt)
				}
				args := []string{"resume", "--run-id", "win", "--interrupt-id", v.Interrupt.ID, "--resume-build"}
				runProcessDiscovery(t, binary, 10, &v, args...)
				runProcessDiscovery(t, binary, 1, new(map[string]any), args...)
				a := v.Attempts[len(v.Attempts)-1]
				if v.Interrupt.Kind != "review_required" || len(v.Checks) != 1 || len(v.Versions["api"]) != 1 || a.Version != 1 || v.Results["api"].Version != 1 || a.Disposition != "published" || v.Usage.TotalSteps != 1 {
					t.Fatal(v.Attempts, v.Checks)
				}
				if point == "published" && (len(v.Attempts) != 1 || !v.Nodes["api"].Reused || a.Publication != s.Attempts[0].Publication) {
					t.Fatal("published result changed")
				}
				if (point == "allocated" || point == "intent") && (len(v.Attempts) != 2 || !v.Attempts[0].Blocked || a.Step == v.Attempts[0].Step) {
					t.Fatal("reused allocation")
				}
			default:
				tree := s.Trees[0]
				file := filepath.Join(tree.Spec.WorktreePath, "written")
				switch stage {
				case "missing-body":
					if err := os.Remove(filepath.Join(os.Getenv("CSM_STATE_DIR"), "win", "results", s.Results["api"].Body.SHA)); err != nil {
						t.Fatal(err)
					}
				case "missing-pin":
					worktreeFixtureGit(t, repo, "update-ref", "-d", tree.Refs[0].Ref)
				case "changed", "resolving", "applied", "ledger":
					second := stage
					if stage == "changed" || stage == "ledger" {
						second = "resolving"
					}
					stopAt(t, binary, second, filepath.Join(dir, "second"), recoverArgs...)
					if stage == "changed" {
						writeWorktreeFixtureFile(t, file, "later")
					}
					if stage == "ledger" {
						data := string(readExecutorFile(t, ledger))
						if err := os.WriteFile(ledger, []byte(strings.ReplaceAll(data, s.Attempts[0].Charge, "disp-0000000000000000")), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				runProcessDiscovery(t, binary, 1, &v, recoverArgs...)
				if v.Status != "failed" || v.Error == nil || v.Error.Node != "api" || v.Delivery != nil || len(v.Checks) != 0 || len(v.Attempts) != 1 || v.Nodes["api"].State != "failed" {
					t.Fatal(v.Status, v.Error, v.Recoveries)
				}
				if point == "published" {
					if v.Error.Code != "publication_integrity" || len(v.Versions["api"]) != 1 {
						t.Fatal(v.Error)
					}
				} else if stage == "changed" || stage == "ledger" {
					if v.Recoveries[0].Applied || worktreeFixtureGit(t, tree.Spec.WorktreePath, "rev-parse", "HEAD") != s.Attempts[0].Prepared.Pin.CommitSHA {
						t.Fatal("overwrote newer scene")
					}
					if stage == "changed" && string(readExecutorFile(t, file)) != "later" {
						t.Fatal("lost later edit")
					}
				} else {
					if len(v.Recoveries) != 1 || !v.Recoveries[0].Applied || v.Recoveries[0].Pin == nil || worktreeFixtureGit(t, repo, "show", v.Recoveries[0].Pin.Ref+":written") != "work" || len(v.Versions["api"]) != 0 || worktreeFixtureGit(t, tree.Spec.WorktreePath, "rev-parse", "HEAD") != s.Attempts[0].Base {
						t.Fatal(v.Recoveries, v.Error)
					}
					assertWorktreeFixtureAbsent(t, file)
				}
				runProcessDiscovery(t, binary, 1, new(map[string]any), recoverArgs...)
			}
			checkCharges(t, ledger, 1)
			if lines := strings.Fields(string(readExecutorFile(t, effects))); len(lines) != 1 || lines[0] != v.Attempts[len(v.Attempts)-1].Step {
				t.Fatal("duplicate worker effects", lines)
			}
			if worktreeFixtureGit(t, repo, "rev-parse", "HEAD") != s.Base {
				t.Fatal("original repo changed")
			}
		})
	}
}
