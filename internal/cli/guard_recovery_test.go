package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func preserveDraft(_ string, _ int, req executor.ExecuteRequest) error {
	return os.WriteFile(filepath.Join(req.Workspace, "draft.txt"), []byte("half-complete"), 0600)
}

func checkPreservedDraft(t *testing.T, f *planFixture, v planView) {
	t.Helper()
	if len(f.probe.calls) != 1 || len(v.Attempts) != 1 || len(v.Recoveries) != 1 ||
		!v.Recoveries[0].Applied || v.Recoveries[0].Pin == nil || v.Delivery != nil || v.Attempts[0].Version != 0 {
		t.Fatal("failed attempt must be preserved exactly once without publication", v.Status, v.Attempts, v.Recoveries)
	}
	if got := worktreeFixtureGit(t, f.repo, "show", v.Recoveries[0].Pin.Ref+":draft.txt"); got != "half-complete" {
		t.Fatal("protected draft changed", got)
	}
	assertWorktreeFixtureAbsent(t, filepath.Join(f.probe.calls[0].Workspace, "draft.txt"))
}

func TestGuardPreservesFailures(t *testing.T) {
	for _, kind := range []executor.FailureKind{executor.FailureQuotaExhausted, executor.FailureAuthRejected, executor.FailureIdleTimeout, executor.FailureTimeout, executor.FailureToolLoop} {
		t.Run(string(kind), func(t *testing.T) {
			f := newPlanFixture(t)
			f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
				if err := preserveDraft(name, n, req); err != nil {
					return err
				}
				// A permissive hint must never turn a terminal cause into another dispatch.
				return &executor.ExecutionError{Kind: kind, Retryable: true, ReplaySafe: true, Message: "fixture rejection"}
			}
			code := 1
			if kind == executor.FailureToolLoop {
				code = 10
			}
			v := f.call(code, "run", "--workspace", f.repo, "--workspace-mode", "worktree", "--executor", "fake", "--task", "work")
			checkPreservedDraft(t, f, v)
			if v.Attempts[0].Error != string(kind) || v.Attempts[0].Fault != workflow.FaultNonRetryable {
				t.Fatal(v.Attempts)
			}
			if kind != executor.FailureToolLoop {
				if v.Error == nil || v.Error.Code != string(kind) || v.Status != workflow.StatusFailed || v.Interrupt != nil {
					t.Fatal(v.Status, v.Interrupt, v.Error)
				}
				return
			}
			if v.Status != workflow.StatusInterrupted || v.Interrupt == nil || v.Interrupt.Kind != "tool_loop" || v.Interrupt.Commit != v.Attempts[0].Base || v.Attempts[0].Disposition != "paused" {
				t.Fatal(v.Status, v.Interrupt, v.Attempts)
			}
			f.call(1, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--resume-build")
			if len(f.probe.calls) != 1 {
				t.Fatal("unapproved repeat")
			}
		})
	}
}

type waitForStop struct{ executor.Executor }

func (w waitForStop) Execute(ctx context.Context, _ executor.ExecuteRequest) (executor.ExecuteResult, error) {
	select {
	case <-ctx.Done():
		return executor.ExecuteResult{}, ctx.Err()
	case <-time.After(12 * time.Second):
		return executor.ExecuteResult{}, errors.New("worker was not stopped")
	}
}

func TestGuardPreservesInterruptedDispatch(t *testing.T) {
	for _, manual := range []bool{false, true} {
		status, code := workflow.StatusTimedOut, 124
		if manual {
			status, code = workflow.StatusCanceled, 130
		}
		t.Run(string(status), func(t *testing.T) {
			f := newPlanFixture(t)
			f.probe.Executor = waitForStop{Executor: f.probe.Executor}
			f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
				if err := preserveDraft(name, n, req); err != nil {
					return err
				}
				if manual {
					return os.WriteFile(filepath.Join(os.Getenv("CSM_STATE_DIR"), "interrupt", "cancel-1"), nil, 0600)
				}
				return nil
			}
			v := f.call(code, "run", "--run-id", "interrupt", "--workspace", f.repo, "--workspace-mode", "worktree", "--executor", "fake", "--task", "work", "--timeout", "5s")
			if v.Status != status || v.Error == nil || v.Error.Code != string(status) {
				t.Fatal(v.Status, v.Error)
			}
			checkPreservedDraft(t, f, v)
			if v.Attempts[0].Error != string(status) || v.Attempts[0].ReplaySafe {
				t.Fatal(v.Attempts)
			}
		})
	}
}

func TestGuardCapsReplay(t *testing.T) {
	for _, tc := range []struct {
		kind executor.FailureKind
		flag string
	}{{executor.FailureEnvError, "--max-env-retries"}, {executor.FailureProtocolError, "--max-protocol-retries"}} {
		t.Run(string(tc.kind), func(t *testing.T) {
			f := newPlanFixture(t)
			f.probe.write = func(_ string, _ int, _ executor.ExecuteRequest) error {
				return &executor.ExecutionError{Kind: tc.kind, Retryable: true, ReplaySafe: true, Message: "rejected before launch"}
			}
			v := f.call(2, "run", "--workspace", f.repo, "--workspace-mode", "worktree", "--executor", "fake", "--task", "work", tc.flag, "5", "--retry-backoff", "1ms")
			if len(f.probe.calls) != 2 || len(v.Attempts) != 2 || v.Attempts[0].Disposition != "retry" || v.Attempts[1].Disposition != "exhausted" {
				t.Fatal(v.Attempts)
			}
		})
	}
}

func TestGuardKeepsIndependentPause(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.overlap = make(chan struct{})
	f.probe.write = func(name string, _ int, _ executor.ExecuteRequest) error {
		if name == "server" {
			return &executor.ExecutionError{Kind: executor.FailureToolLoop, Message: "repeating tools"}
		}
		return &executor.ExecutionError{Kind: executor.FailurePausedLimit, Message: "temporary limit"}
	}
	v := f.start(10, "parallel-loop")
	if v.Interrupt == nil || v.Interrupt.Kind != "paused_limit" || v.Interrupt.Task != "client" {
		t.Fatal(v.Interrupt)
	}
	v = f.call(10, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--resume-build")
	if v.Interrupt == nil || v.Interrupt.Kind != "tool_loop" || v.Interrupt.Task != "api" || len(f.probe.calls) != 2 {
		t.Fatal("lost independent loop prevention", v.Interrupt, v.Attempts)
	}
	f.call(2, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--abort")
}

func TestGuardLoopWithoutManagedBaseline(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = func(_ string, _ int, _ executor.ExecuteRequest) error {
		return &executor.ExecutionError{Kind: executor.FailureToolLoop, Message: "repeating tools"}
	}
	v := f.call(10, "run", "--task", "private job", "--executor", "fake")
	if v.Interrupt == nil || v.Interrupt.Kind != "tool_loop" || len(v.Recoveries) != 1 || v.Recoveries[0].Applied || v.Recoveries[0].Pin != nil || v.Attempts[0].Resolution != "unavailable" {
		t.Fatal(v.Interrupt, v.Recoveries, v.Attempts)
	}
}

func TestGuardAmbiguousEditsBlockLoopResume(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if err := preserveDraft(name, n, req); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(req.Workspace, ".gitignore"), []byte("draft.txt\n"), 0600); err != nil {
			return err
		}
		return &executor.ExecutionError{Kind: executor.FailureToolLoop, Message: "repeating tools"}
	}
	v := f.call(1, "run", "--workspace", f.repo, "--workspace-mode", "worktree", "--executor", "fake", "--task", "work")
	if v.Status != workflow.StatusFailed || v.Interrupt != nil || len(f.probe.calls) != 1 || len(v.Recoveries) != 1 || v.Recoveries[0].Applied || v.Recoveries[0].Pin != nil {
		t.Fatal("ignored files require manual inspection", v.Status, v.Interrupt, v.Recoveries)
	}
	if data, err := os.ReadFile(filepath.Join(f.probe.calls[0].Workspace, "draft.txt")); err != nil || string(data) != "half-complete" {
		t.Fatal("untrusted edits removed", err)
	}
}

func TestGuardCoalescesLoopDecision(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.overlap = make(chan struct{})
	f.probe.write = func(name string, n int, req executor.ExecuteRequest) error {
		if err := writeModule(name, n, req); err != nil {
			return err
		}
		return &executor.ExecutionError{Kind: executor.FailureToolLoop, Message: "repeating tools"}
	}
	v := f.start(10, "two-loops")
	if v.Interrupt == nil || v.Interrupt.Kind != "tool_loop" || len(v.Recoveries) != 2 || len(v.Attempts) != 2 {
		t.Fatal(v.Interrupt, v.Attempts, v.Recoveries)
	}
	for _, recovery := range v.Recoveries {
		if !recovery.Applied || recovery.Pin == nil || recovery.Error != "tool_loop" || v.Nodes[recovery.Task].Wait != "tool_loop" {
			t.Fatal("loop evidence lost", recovery)
		}
	}
	stopped := f.resume(10, v, "stop", "--graph", "1")
	if stopped.Interrupt == nil || stopped.Interrupt.Kind != "graph_stopped" || len(f.probe.calls) != 2 {
		t.Fatal("loop decision not applied", stopped.Interrupt, stopped.Attempts)
	}
}
