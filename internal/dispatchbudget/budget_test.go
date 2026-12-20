package dispatchbudget

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

func TestCrossExecutorSharedQuotaAndPerExecutorCap(t *testing.T) {
	ledger := filepath.Join(privateLedgerDir(t), "shared-budget.json")
	g, err := New(Config{
		LedgerPath:     ledger,
		MaxTurns:       3,
		PerExecutorMax: map[string]int{"codex": 2, "pi": 2},
		Scope:          "test-shared",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1) codex turn 1
	l1, err := g.Reserve(DispatchRequest{Executor: "codex", StepID: "step-1"})
	if err != nil {
		t.Fatalf("reserve 1: %v", err)
	}
	if err := l1.Finalize("completed", 0, ""); err != nil {
		t.Fatalf("finalize 1: %v", err)
	}

	// 2) codex turn 2 (failed attempt STILL consumes!)
	l2, err := g.Reserve(DispatchRequest{Executor: "codex", StepID: "step-2"})
	if err != nil {
		t.Fatalf("reserve 2: %v", err)
	}
	if err := l2.Finalize("failed", 1, "execution_error"); err != nil {
		t.Fatalf("finalize 2: %v", err)
	}

	// 3) codex turn 3 blocked by per-executor cap (2/2)
	if _, err := g.Reserve(DispatchRequest{Executor: "codex", StepID: "step-3"}); err == nil {
		t.Fatal("expected codex per-executor cap to block")
	} else {
		var ex *ExceededError
		if !errors.As(err, &ex) || ex.Scope != "executor" || ex.Used != 2 || ex.Limit != 2 {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	// 4) pi turn 1 allowed (global 2/3 -> 3/3)
	l3, err := g.Reserve(DispatchRequest{Executor: "pi", StepID: "step-4"})
	if err != nil {
		t.Fatalf("reserve pi: %v", err)
	}
	if err := l3.Finalize("completed", 0, ""); err != nil {
		t.Fatalf("finalize pi: %v", err)
	}

	// 5) hermes turn 1 blocked by global shared quota (3/3)
	if _, err := g.Reserve(DispatchRequest{Executor: "hermes", StepID: "step-5"}); err == nil {
		t.Fatal("expected global shared quota to block hermes")
	} else {
		var ex *ExceededError
		if !errors.As(err, &ex) || ex.Scope != "global" || ex.Used != 3 || ex.Limit != 3 {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	// 6) Another Guard opening the same ledger with a LARGER maxTurns cannot raise ceiling
	g2, err := New(Config{LedgerPath: ledger, MaxTurns: 10})
	if err != nil {
		t.Fatalf("New g2: %v", err)
	}
	if _, err := g2.Reserve(DispatchRequest{Executor: "hermes", StepID: "step-6"}); err == nil {
		t.Fatal("expected persisted ledger ceiling (3) to block higher caller cap (10)")
	}
	snap, err := g2.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.EffectiveMaxTurns != 3 || snap.TotalConsumed != 3 || snap.ConsumedByExecutor["codex"] != 2 || snap.ConsumedByExecutor["pi"] != 1 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}

func TestUncertainDispatchedCountsAndStartFailedReleases(t *testing.T) {
	ledger := filepath.Join(privateLedgerDir(t), "uncertain.json")
	g, err := New(Config{LedgerPath: ledger, MaxTurns: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Reserve and release on OS start_failed: does not consume.
	l0, err := g.Reserve(DispatchRequest{Executor: "codex", StepID: "start-fail"})
	if err != nil {
		t.Fatalf("reserve l0: %v", err)
	}
	if err := l0.ReleaseStartFailed("exec_enoent"); err != nil {
		t.Fatalf("release l0: %v", err)
	}

	// Reserve and DO NOT finalize (simulates crash mid-turn).
	if _, err := g.Reserve(DispatchRequest{Executor: "codex", StepID: "crashed"}); err != nil {
		t.Fatalf("reserve crashed: %v", err)
	}

	// Fresh guard reading the ledger must count the unfinalized entry as consumed.
	g2, err := New(Config{LedgerPath: ledger})
	if err != nil {
		t.Fatalf("New g2: %v", err)
	}
	snap, err := g2.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.TotalConsumed != 1 || snap.UncertainCount != 1 {
		t.Fatalf("expected 1 consumed & 1 uncertain, got %+v", snap)
	}
	if _, err := g2.Reserve(DispatchRequest{Executor: "pi", StepID: "after-crash"}); err == nil {
		t.Fatal("expected unfinalized dispatched turn to exhaust cap")
	}
}

func TestCorruptLedgerFailsClosed(t *testing.T) {
	ledger := filepath.Join(privateLedgerDir(t), "corrupt.json")
	if err := os.WriteFile(ledger, []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{LedgerPath: ledger, MaxTurns: 5}); err == nil {
		t.Fatal("expected corrupt ledger to fail closed")
	}
}

func TestConcurrentReservationsEnforceExactCap(t *testing.T) {
	ledger := filepath.Join(privateLedgerDir(t), "race.json")
	const capTurns = 4
	const workers = 16

	var allowed atomic.Int32
	var blocked atomic.Int32
	var wg sync.WaitGroup
	executors := []string{"codex", "pi", "hermes"}

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			g, err := New(Config{LedgerPath: ledger, MaxTurns: capTurns})
			if err != nil {
				t.Errorf("worker %d New: %v", idx, err)
				return
			}
			lease, err := g.Reserve(DispatchRequest{Executor: executors[idx%len(executors)], StepID: "s"})
			if err != nil {
				var ex *ExceededError
				if errors.As(err, &ex) {
					blocked.Add(1)
					return
				}
				t.Errorf("worker %d unexpected err: %v", idx, err)
				return
			}
			allowed.Add(1)
			_ = lease.Finalize("completed", 0, "")
		}(i)
	}
	wg.Wait()

	if allowed.Load() != capTurns || blocked.Load() != workers-capTurns {
		t.Fatalf("expected %d allowed / %d blocked, got %d / %d", capTurns, workers-capTurns, allowed.Load(), blocked.Load())
	}
}

func TestParseExecutorCapsAndFromEnv(t *testing.T) {
	caps, err := ParseExecutorCaps("Codex=2, pi=4")
	if err != nil || caps["codex"] != 2 || caps["pi"] != 4 {
		t.Fatalf("ParseExecutorCaps valid: %v %v", caps, err)
	}
	for _, bad := range []string{"codex", "codex=0", "codex=-1", "=2", "codex=1,codex=2", "codex=abc"} {
		if _, err := ParseExecutorCaps(bad); err == nil {
			t.Fatalf("expected ParseExecutorCaps(%q) to fail", bad)
		}
	}

	t.Setenv(EnvMaxLiveTurns, "bad")
	if _, err := FromEnv(); err == nil {
		t.Fatal("expected malformed env to fail closed")
	}

	t.Setenv(EnvMaxLiveTurns, "2")
	t.Setenv(EnvExecutorMaxTurns, "pi=1")
	t.Setenv(EnvBudgetLedger, filepath.Join(privateLedgerDir(t), "env-ledger.json"))
	g, err := FromEnv()
	if err != nil || g == nil {
		t.Fatalf("FromEnv valid: g=%v err=%v", g, err)
	}
	ctx := WithGuard(context.Background(), g)
	if FromContext(ctx) != g {
		t.Fatal("FromContext roundtrip failed")
	}
}

type stubExec struct {
	name  string
	calls atomic.Int32
}

func (s *stubExec) Name() string                                               { return s.name }
func (s *stubExec) Capabilities() executor.Capabilities                        { return executor.Capabilities{} }
func (s *stubExec) Preflight(context.Context, executor.PreflightRequest) error { return nil }
func (s *stubExec) Execute(context.Context, executor.ExecuteRequest) (executor.ExecuteResult, error) {
	s.calls.Add(1)
	return executor.ExecuteResult{OK: true, Executor: s.name, Outcome: executor.OutcomeCompleted}, nil
}

func TestWrapExecutorBlocksBeforeExecute(t *testing.T) {
	g, err := New(Config{MaxTurns: 1, IncludeSimulated: true})
	if err != nil {
		t.Fatal(err)
	}
	inner := &stubExec{name: "fake"}
	wrapped := WrapExecutor(inner, g, "fake-inst")
	if _, err := wrapped.Execute(context.Background(), executor.ExecuteRequest{StepID: "s1"}); err != nil {
		t.Fatalf("first execute should succeed: %v", err)
	}
	res, err := wrapped.Execute(context.Background(), executor.ExecuteRequest{StepID: "s2"})
	if err == nil {
		t.Fatal("second execute should be blocked by budget")
	}
	var ee *executor.ExecutionError
	if !errors.As(err, &ee) || ee.Kind != executor.FailureRequestBudget || ee.Retryable || res.Outcome != executor.OutcomeBlocked {
		t.Fatalf("expected non-retryable FailureRequestBudget, got res=%+v err=%v", res, err)
	}
	if inner.calls.Load() != 1 {
		t.Fatalf("expected inner Execute called once, got %d", inner.calls.Load())
	}
}

func TestLedgerRejectsInvalidStateBeforeReservation(t *testing.T) {
	path := filepath.Join(privateLedgerDir(t), "budget.json")
	g, err := New(Config{LedgerPath: path, MaxTurns: 3})
	if err != nil {
		t.Fatal(err)
	}
	l, err := g.Reserve(DispatchRequest{Executor: "pi"})
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Finalize("completed", 0, ""); err != nil {
		t.Fatal(err)
	}
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	valid := string(buf)
	for name, raw := range map[string]string{
		"null": "null", "empty": "{}", "other-format": `{"schema_version":1,"attempts":[]}`,
		"missing-count":    strings.Replace(valid, `"consumed": true,`, "", 1),
		"wrong-count":      strings.Replace(valid, `"consumed": true`, `"consumed": false`, 1),
		"missing-executor": strings.Replace(valid, `"executor": "pi"`, `"executor": ""`, 1),
		"duplicate-key":    strings.Replace(valid, `"max_turns": 3`, `"max_turns": 3,"max_turns": 30`, 1),
		"bad-status":       strings.Replace(valid, "completed", "free", 1),
		"bad-cap":          strings.Replace(valid, `"max_turns": 3`, `"per_executor_max":{"pi":0}`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := g.Reserve(DispatchRequest{Executor: "pi"}); err == nil {
				t.Fatal("corrupt ledger accepted")
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != raw {
				t.Fatal("overwrote invalid ledger")
			}
		})
	}
}

func TestLostLedgerCannotRefundOrHideLaunchedTurn(t *testing.T) {
	dir := privateLedgerDir(t)
	path := filepath.Join(dir, "shared.json")
	guard, err := New(Config{LedgerPath: path, MaxTurns: 2})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := guard.Reserve(DispatchRequest{Executor: "pi", StepID: "step"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := lease.Finalize("completed", 0, ""); err == nil {
		t.Fatal("missing reservation accepted")
	}
	if _, err := guard.Snapshot(); err == nil {
		t.Fatal("missing ledger presented as empty")
	}
	if _, err := guard.Reserve(DispatchRequest{Executor: "pi"}); err == nil {
		t.Fatal("quota silently reset")
	}
	if err := os.Rename(path+".bak", path); err != nil {
		t.Fatal(err)
	}
	if err := lease.Finalize("completed", 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := lease.ReleaseStartFailed("too late"); err != nil {
		t.Fatal(err)
	}
	snap, err := guard.Snapshot()
	if err != nil || snap.TotalConsumed != 1 || snap.UncertainCount != 0 {
		t.Fatalf("finalization retry: %+v %v", snap, err)
	}
}

func TestUnexpectedReservationCannotBeReleased(t *testing.T) {
	guard, err := New(Config{MaxTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := guard.Reserve(DispatchRequest{Executor: "pi", StepID: "one"})
	if err != nil {
		t.Fatal(err)
	}
	entry := &guard.memState.Entries[0]
	entry.StepID = "two"
	if err := lease.ReleaseStartFailed("start_failed"); err == nil {
		t.Fatal("released a different step")
	}
	entry.StepID = "one"
	entry.ID = "replacement"
	if err := lease.Finalize("completed", 0, ""); err == nil {
		t.Fatal("missing entry silently ignored")
	}
	if !entry.Consumed || entry.Status != "dispatched" {
		t.Fatalf("unexpected mutation: %+v", entry)
	}
}

type lostLedgerExecutor struct {
	stubExec
	ledger string
}

func (e *lostLedgerExecutor) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	if err := os.Remove(e.ledger); err != nil {
		return executor.ExecuteResult{}, err
	}
	return e.stubExec.Execute(ctx, req)
}

func TestWrapExecutorFailsClosedWhenAccountingIsLost(t *testing.T) {
	path := filepath.Join(privateLedgerDir(t), "budget.json")
	guard, err := New(Config{LedgerPath: path, MaxTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	inner := &lostLedgerExecutor{stubExec: stubExec{name: "fake"}, ledger: path}
	ex := WrapExecutor(inner, guard, "example")
	result, err := ex.Execute(context.Background(), executor.ExecuteRequest{StepID: "one"})
	var failure *executor.ExecutionError
	if !errors.As(err, &failure) || failure.ReplaySafe || failure.Retryable || result.OK || result.Outcome != executor.OutcomeFailed || result.FailureKind != executor.FailureEnvError {
		t.Fatalf("lost accounting after launch: %+v %v", result, err)
	}
	if result, err := ex.Execute(context.Background(), executor.ExecuteRequest{StepID: "two"}); err == nil || result.FailureKind != executor.FailureEnvError || inner.calls.Load() != 1 {
		t.Fatalf("unexpected second launch: %v", err)
	}
}

func TestLedgerRejectsAliasesAndSpecialFiles(t *testing.T) {
	if _, err := New(Config{PerExecutorMax: map[string]int{"PI ": 1, "pi": 2}}); err == nil {
		t.Fatal("ambiguous caps accepted")
	}
	checkUnsafeLedger(t, "symlink", os.Symlink)
	checkUnsafeLedger(t, "hardlink", os.Link)
}

func checkUnsafeLedger(t *testing.T, kind string, replace func(string, string) error) {
	t.Helper()
	for _, suffix := range []string{"", ".lock"} {
		t.Run("ledger"+suffix+"/"+kind, func(t *testing.T) {
			dir := privateLedgerDir(t)
			path, other := filepath.Join(dir, "budget"), filepath.Join(dir, "original")
			guard, err := New(Config{LedgerPath: path, MaxTurns: 2})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := guard.Reserve(DispatchRequest{Executor: "pi"}); err != nil {
				t.Fatal(err)
			}
			target := path + suffix
			if err := os.Rename(target, other); err != nil {
				t.Fatal(err)
			}
			err = replace(other, target)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := guard.Reserve(DispatchRequest{Executor: "pi"}); err == nil {
				t.Fatal("unsafe ledger or lock accepted")
			}
		})
	}
}

func privateLedgerDir(t *testing.T) string {
	t.Helper()
	dir, err := hostfs.MkdirTemp(t.TempDir(), "budget-")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
