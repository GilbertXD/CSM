package cli

import (
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func TestExecutionLimits(t *testing.T) {
	f := newPlanFixture(t)
	short := f.call(0, "run", "--executor", "fake", "--task", "dry", "--dry-run")
	if v := short.TimeLimits; v == nil || v.BuilderMs != 1200000 || v.RunMs != 3600000 || v.IdleMs != 300000 || !v.ExcludePauses || v.IdleOverride {
		t.Fatal("unexpected time defaults", v)
	}
	if short.Bindings["task"].Resolution.Policy.IdleTimeoutMs != 300000 {
		t.Fatal("unbound idle default")
	}
	graph := f.start(0, "overrides", "--dry-run", "--timeout", "2h", "--builder-timeout", "45m", "--builder-idle-timeout", "10m")
	if v := graph.TimeLimits; v == nil || v.BuilderMs != 2700000 || v.RunMs != 7200000 || v.IdleMs != 600000 || !v.IdleOverride || v.ExcludePauses {
		t.Fatal("unexpected plan policy", v)
	}
	for _, k := range []string{"api", "client"} {
		if graph.Bindings[k].Resolution.Policy.IdleTimeoutMs != 600000 {
			t.Fatal("missing plan override", k)
		}
	}
	if len(f.probe.calls) != 0 {
		t.Fatal("dry-run dispatched work")
	}
	f.start(1, "negative", "--dry-run", "--builder-timeout=-1s")
	f.start(1, "negative-idle", "--dry-run", "--builder-idle-timeout=-1s")
}

func TestExecutionLimitsOnExternalPlan(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.write = nil
	v := f.call(10, "run", "--run-id", "external-limits", "--plan", "external", "--task", "offline", "--builder-timeout", "2m", "--builder-idle-timeout", "35s")
	p := writeResponseFile(t, `{"version":3,"tasks":[{"id":"single","task":"dry","executor":"fake"}]}`)
	done := f.call(0, "resume", "--run-id", v.ID, "--interrupt-id", v.Interrupt.ID, "--plan-file", p)
	if done.Status != workflow.StatusCompleted || len(f.probe.calls) != 1 {
		t.Fatal(done.Status)
	}
	policy := f.probe.calls[0].Policy
	if policy.Timeout != 2*time.Minute || policy.IdleTimeout != 35*time.Second {
		t.Fatal(policy.Timeout, policy.IdleTimeout)
	}
}

func TestBuilderDeadlinePreservesDraft(t *testing.T) {
	f := newPlanFixture(t)
	f.probe.Executor = waitForStop{Executor: f.probe.Executor}
	f.probe.write = preserveDraft
	v := f.call(1, "run", "--task", "test worktree", "--executor", "fake", "--workspace", f.repo, "--workspace-mode", "worktree", "--builder-timeout", "1200ms")
	if v.Error == nil || v.Error.Code != "timed_out" || v.Status != workflow.StatusFailed {
		t.Fatal(v.Error, v.Status)
	}
	checkPreservedDraft(t, f, v)
}

func TestSuspendedRunClock(t *testing.T) {
	start := time.Now().UTC()
	for _, limits := range []*orchestration.TimeLimits{nil, {ExcludePauses: false}, {ExcludePauses: true}} {
		s := planState{PlanView: planView{TimeLimits: limits}, PausedAt: start.Add(12 * time.Minute), Deadline: start.Add(time.Hour)}
		s.ResumeClock(start.Add(2 * time.Hour))
		s.ResumeClock(start.Add(4 * time.Hour))
		want := start.Add(time.Hour)
		if limits != nil && limits.ExcludePauses {
			want = start.Add(168 * time.Minute)
		}
		if !s.Deadline.Equal(want) {
			t.Fatal(limits, s.Deadline, want)
		}
	}
}
