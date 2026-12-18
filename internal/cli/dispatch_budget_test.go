package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/executor/builtins"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func initGitWorkspaceForBudgetTest(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "CSM Test"},
		{"config", "user.email", "test@csm.local"},
		{"add", "README.md"},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
}

func runCLIForBudgetTest(t *testing.T, args ...string) (map[string]any, int) {
	useEmptyCLIConfig(t)
	t.Helper()
	var out, errBuf bytes.Buffer
	code := RunWithRegistry(context.Background(), builtins.NewRegistry(), args, &out, &errBuf)
	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("decode json (code=%d stdout=%q stderr=%q): %v", code, out.String(), errBuf.String(), err)
	}
	return decoded, code
}

func TestDispatchBudgetBlocksRetryBeforeSecondExecution(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "runs")
	ws := filepath.Join(tmp, "ws")
	initGitWorkspaceForBudgetTest(t, ws)
	ledger := filepath.Join(tmp, "retry-budget.json")

	// fake executor returns invalid_json (protocol_error, retryable in worktree mode with --max-protocol-retries 3).
	// With --max-live-turns 1, attempt 1 runs and fails protocol, and retry #1 MUST be blocked by
	// request_budget_exhausted before a second execution occurs!
	res, code := runCLIForBudgetTest(t,
		"run",
		"--run-id", "budget-retry-run",
		"--state-dir", stateDir,
		"--workspace", ws,
		"--workspace-mode", "worktree",
		"--builder-mode", "executor",
		"--builder-executor", "fake",
		"--executor-config", `{"scenario":"protocol_error"}`,
		"--allow-unverified-env",
		"--max-protocol-retries", "3",
		"--retry-backoff", "1ms",
		"--max-live-turns", "1",
		"--budget-ledger", ledger,
		"--task", "trigger protocol retry against budget cap",
	)
	if code == 0 {
		t.Fatalf("expected non-zero exit when budget blocks retry, got %v", res)
	}
	errObj, _ := res["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "request_budget_exhausted" {
		t.Fatalf("expected error.code=request_budget_exhausted, got %v", res)
	}

	// Verify ledger recorded strictly 1 consumed dispatch (the initial failed turn; retry blocked before launch).
	guard, err := dispatchbudget.New(dispatchbudget.Config{LedgerPath: ledger})
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	snap, err := guard.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.TotalConsumed != 1 || snap.EffectiveMaxTurns != 1 {
		t.Fatalf("expected 1/1 consumed in ledger, got %+v", snap)
	}
}

func TestDispatchBudgetBlocksVerifyReworkBeforeSecondExecution(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "runs")
	ws := filepath.Join(tmp, "ws")
	initGitWorkspaceForBudgetTest(t, ws)
	ledger := filepath.Join(tmp, "rework-budget.json")

	// First build succeeds, verifier fails (triggering verify rework), and rework MUST be blocked by --max-live-turns 1.
	res, code := runCLIForBudgetTest(t,
		"run",
		"--run-id", "budget-rework-run",
		"--state-dir", stateDir,
		"--workspace", ws,
		"--workspace-mode", "worktree",
		"--builder-mode", "executor",
		"--builder-executor", "fake",
		"--allow-unverified-env",
		"--verify-cmd", "false",
		"--max-verify-reworks", "3",
		"--max-live-turns", "1",
		"--budget-ledger", ledger,
		"--task", "trigger verify rework against budget cap",
	)
	if code == 0 {
		t.Fatalf("expected non-zero exit when budget blocks verify rework, got %v", res)
	}
	errObj, _ := res["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "request_budget_exhausted" {
		t.Fatalf("expected error.code=request_budget_exhausted, got %v", res)
	}

	guard, err := dispatchbudget.New(dispatchbudget.Config{LedgerPath: ledger})
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	snap, err := guard.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.TotalConsumed != 1 || snap.EffectiveMaxTurns != 1 {
		t.Fatalf("expected 1/1 consumed in ledger, got %+v", snap)
	}
}

func TestDispatchBudgetBlocksReviewReworkBeforeSecondExecution(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "runs")
	ws := filepath.Join(tmp, "ws")
	initGitWorkspaceForBudgetTest(t, ws)
	ledger := filepath.Join(tmp, "review-rework-budget.json")

	res, code := runCLIForBudgetTest(t,
		"run",
		"--run-id", "budget-review-rework-run",
		"--state-dir", stateDir,
		"--workspace", ws,
		"--workspace-mode", "worktree",
		"--builder-mode", "executor",
		"--builder-executor", "fake",
		"--allow-unverified-env",
		"--verify-cmd", "true",
		"--max-review-reworks", "3",
		"--max-live-turns", "1",
		"--budget-ledger", ledger,
		"--task", "trigger review rework against budget cap",
	)
	if code != 10 {
		t.Fatalf("review expected: %v", res)
	}
	pause := res["interrupt"].(map[string]any)
	res, code = runCLIForBudgetTest(t, "resume", "--run-id", "budget-review-rework-run", "--state-dir", stateDir, "--interrupt-id", pause["interrupt_id"].(string), "--decision", "revise", "--target", "task", "--summary", "revise", "--feedback", "address issue")
	if code == 0 {
		t.Fatalf("expected non-zero exit when budget blocks review rework, got %v", res)
	}
	errObj, _ := res["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "request_budget_exhausted" {
		t.Fatalf("expected error.code=request_budget_exhausted, got %v", res)
	}
	guard, err := dispatchbudget.New(dispatchbudget.Config{LedgerPath: ledger})
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	snap, err := guard.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if snap.TotalConsumed != 1 || snap.EffectiveMaxTurns != 1 {
		t.Fatalf("expected 1/1 consumed in ledger, got %+v", snap)
	}
}

func TestDispatchBudgetEnforcesSharedCrossExecutorQuotaAcrossRuns(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "runs")
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	ledger := filepath.Join(tmp, "shared-cross-exec.json")

	// Pre-populate 1 consumed turn by another executor ("codex") in the shared ledger with global cap=2.
	g, err := dispatchbudget.New(dispatchbudget.Config{LedgerPath: ledger, MaxTurns: 2})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := g.Reserve(dispatchbudget.DispatchRequest{Executor: "codex", StepID: "codex-step-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Finalize("completed", 0, ""); err != nil {
		t.Fatal(err)
	}

	// Run 1 with "fake" consumes the 2nd and final shared turn (succeeds).
	res1, code1 := runCLIForBudgetTest(t,
		"run",
		"--run-id", "shared-run-1",
		"--state-dir", stateDir,
		"--workspace", ws,
		"--workspace-mode", "direct",
		"--builder-mode", "executor",
		"--builder-executor", "fake",
		"--allow-unverified-env",
		"--budget-ledger", ledger,
		"--max-live-turns", "2",
		"--task", "first fake turn uses last shared slot",
	)
	if code1 != 0 || res1["status"] != string(workflow.StatusCompleted) {
		t.Fatalf("expected shared run 1 to succeed (2/2), got code=%d res=%v", code1, res1)
	}

	// Run 2 with "fake" (even trying to pass --max-live-turns 5!) MUST be blocked because shared ledger is at 2/2.
	res2, code2 := runCLIForBudgetTest(t,
		"run",
		"--run-id", "shared-run-2",
		"--state-dir", stateDir,
		"--workspace", ws,
		"--workspace-mode", "direct",
		"--builder-mode", "executor",
		"--builder-executor", "fake",
		"--allow-unverified-env",
		"--budget-ledger", ledger,
		"--max-live-turns", "5",
		"--task", "second fake turn must be blocked by shared ledger",
	)
	if code2 == 0 {
		t.Fatalf("expected shared run 2 to be blocked, got %v", res2)
	}
	errObj, _ := res2["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "request_budget_exhausted" {
		t.Fatalf("expected error.code=request_budget_exhausted, got %v", res2)
	}

	snap, err := g.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap.TotalConsumed != 2 || snap.ConsumedByExecutor["codex"] != 1 || snap.ConsumedByExecutor["fake"] != 1 {
		t.Fatalf("expected 2 total (codex=1, fake=1), got %+v", snap)
	}
}
