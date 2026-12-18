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
    if err:=r.Store.SavePlan(h,s);err!=nil{return err}
    if len(s.Attempts)==0{return nil}
    a:=s.Attempts[0]
    if point=="intent"&&a.Finished.IsZero() || point=="failed"&&s.Status==workflow.StatusRunning&&s.Nodes[a.Task].State=="failed" ||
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
	for i, stage := range []string{"fail-intent", "intent", "editing", "failed", "published"} {
		t.Run(fmt.Sprintf("A%d-%s", i+14, stage), func(t *testing.T) {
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
				time.Sleep(1500 * time.Millisecond) // inherited process lock must have drained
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
