package cli

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
)

// The simulated external effect is deliberately independent of the Git
// checkout, the result, the scheduler's attempt count and the dispatch ledger.
type receiptGapProbe struct {
	executor.Executor
	fault   string
	effects int
}

func (p *receiptGapProbe) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	r, err := p.Executor.Execute(ctx, req)
	if err != nil || !r.OK {
		return r, err
	}
	p.effects++
	if p.effects == 1 {
		switch p.fault {
		case "missing":
			r.Output = nil
		case "malformed":
			r.Output.Structured = []byte("{")
		case "schema":
			r.Output.Structured = []byte("{}")
		case "adapter", "transient":
			kind := executor.FailureProtocolError
			if p.fault == "transient" {
				kind = executor.FailureEnvError
			}
			r.OK, r.Outcome, r.FailureKind, r.Output, r.Retryable = false, executor.OutcomeFailed, kind, nil, true
			return r, &executor.ExecutionError{Kind: kind, Outcome: r.Outcome, Retryable: true, Message: "receipt missing after execution"}
		}
	}
	return r, err
}

func TestP8ExternalReceiptGap(t *testing.T) {
	for _, fault := range []string{"missing", "malformed", "schema", "adapter", "transient"} {
		t.Run(fault, func(t *testing.T) {
			f := newPlanFixture(t)
			probe := &receiptGapProbe{Executor: f.probe.Executor, fault: fault}
			f.probe.Executor = probe
			f.probe.write = nil
			ledger := filepath.Join(t.TempDir(), "ledger")
			v := f.call(10, "run", "--workspace", f.repo, "--executor", "fake", "--workspace-mode", "worktree", "--task", "Perform the simulated operation once", "--budget-ledger", ledger, "--max-live-turns", "2")
			code := "protocol_error"
			if fault == "transient" {
				code = "env_error"
			}
			if len(v.Attempts) != 1 || v.Attempts[0].Error != code || v.Attempts[0].Disposition != "halt" || v.Attempts[0].Blocked || v.Attempts[0].ReplaySafe || v.Attempts[0].Usage == nil || v.Attempts[0].Usage.TotalTokens != 30 ||
				v.Used["task"].Protocol != 0 || v.Used["task"].Env != 0 || v.Delivery != nil || len(v.Checks) > 0 || len(v.Versions["task"]) != 0 {
				t.Fatal("wrong failure or accounting", v.Attempts, v.Used)
			}
			ev := v.Recovery
			if ev == nil || ev.Receipt != "failure" || len(ev.Changed) != 0 || !slices.Contains(ev.Actions, "continue") || slices.Contains(ev.Actions, "accept") || slices.Contains(ev.Actions, "rollback") {
				t.Fatal("unexpected evidence", ev)
			}
			if worktreeFixtureGit(t, f.probe.calls[0].Workspace, "status", "--porcelain") != "" {
				t.Fatal("expected clean worktree")
			}
			f.call(1, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--resume-build")
			again := f.call(0, "runs", "recover", "--run-id", v.ID)
			if again.Recovery == nil || again.Recovery.Scene != ev.Scene || probe.effects != 1 || len(f.probe.calls) != 1 {
				t.Fatal("replayed an unconfirmed effect", probe.effects)
			}
			checkCharges(t, ledger, 1)
			if fault != "missing" {
				f.call(2, resolveArgs(t, v, "abort")...)
				checkCharges(t, ledger, 1)
				return
			}
			args := resolveArgs(t, v, "continue")
			done := f.call(0, args...)
			f.call(1, args...)
			if probe.effects != 2 || len(f.probe.calls) != 2 || len(done.Attempts) != 2 || done.Attempts[1].Mode != "recovery" || done.Attempts[0].Error != code ||
				!strings.Contains(f.probe.calls[1].Prompt, "Do not repeat") || f.probe.calls[1].Session.Action != "new" {
				t.Fatal("unexpected authorized continuation", done.Attempts)
			}
			checkCharges(t, ledger, 2)
		})
	}
}

// Interrupt the durable retry request before another worker can run. Old
// requests look identical except for the missing proof of replay safety.
func TestP8ReplayEvidenceCrash(t *testing.T) {
	binary := crashBinary(t)
	for _, stage := range []string{"old-retry", "safe-retry"} {
		t.Run(stage, func(t *testing.T) {
			repo := orchestrationRepo(t)
			ledger := filepath.Join(t.TempDir(), "charges")
			stopAt(t, binary, stage, filepath.Join(t.TempDir(), "ready"), "run", "--run-id", "evidence", "--task", "check",
				"--workspace", repo, "--workspace-mode", "worktree", "--executor", "fake", "--executor-config", `{"scenario":"protocol_error"}`, "--max-protocol-retries", "1", "--budget-ledger", ledger, "--max-live-turns", "2")
			state := readPlanState(t, "evidence")
			if len(state.Attempts) != 1 || state.Attempts[0].Disposition != "retry" || state.Pending["task"].Retry == "" || state.Attempts[0].ReplaySafe != (stage == "safe-retry") {
				t.Fatal("missed retry boundary", state.Attempts)
			}
			checkCharges(t, ledger, 1)
			var v planView
			runProcessDiscovery(t, binary, 0, &v, "runs", "recover", "--run-id", "evidence", "--to-pause")
			args := []string{"resume", "--run-id", "evidence", "--interrupt-id", v.Interrupt.ID, "--resume-build"}
			if stage == "old-retry" {
				if v.Interrupt.Kind != "uncertain_effects" || v.Recovery == nil {
					t.Fatal("unproven retry authorized", v.Interrupt)
				}
				runProcessDiscovery(t, binary, 1, new(map[string]any), args...)
				checkCharges(t, ledger, 1)
				return
			}
			if v.Interrupt.Kind != "recovered" {
				t.Fatal("lost retry proof", v.Interrupt)
			}
			var end planView
			runProcessDiscovery(t, binary, 2, &end, args...)
			if len(end.Attempts) != 2 || end.Attempts[1].Mode != "retry" || end.Attempts[1].Disposition != "exhausted" || end.Used["task"].Protocol != 1 {
				t.Fatal(end.Attempts, end.Used)
			}
			checkCharges(t, ledger, 2)
		})
	}
}
