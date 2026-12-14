package workflow

import (
	"strings"
	"testing"
)

func TestTaskPlanRejectsInconsistentGraphs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*TaskPlan)
		reason string
	}{
		{"unknown role", func(p *TaskPlan) { p.Tasks[2].Role = "researcher" }, "unknown role"},
		{"unknown dependency", func(p *TaskPlan) { p.Tasks[0].Depends = []string{"absent"} }, "absent"},
		{"task cycle", func(p *TaskPlan) { p.Tasks[0].Depends = []string{"review"} }, "cycle"},
		{"duplicate task", func(p *TaskPlan) { p.Tasks[1].ID = "APP" }, "duplicate"},
		{"duplicate check", func(p *TaskPlan) { p.Verification.Checks = append(p.Verification.Checks, p.Verification.Checks[0]) }, "duplicate"},
		{"unknown check", func(p *TaskPlan) { p.Tasks[1].Checks = []string{"absent"} }, "absent"},
		{"unknown check edge", func(p *TaskPlan) { p.Verification.Checks[0].Depends = []string{"absent"} }, "absent"},
		{"conflicting executor", func(p *TaskPlan) { p.Tasks[0].Instance = "other" }, "executor or instance"},
		{"unsafe output", func(p *TaskPlan) { p.Tasks[0].Outputs = []string{"../outside"} }, "invalid artifact path"},
		{"bypass verification", func(p *TaskPlan) { p.Tasks[2].Depends = []string{"app"} }, "verification"},
		{"wrong target", func(p *TaskPlan) { p.Verification.Checks[0].Targets = []string{"review"} }, "unknown builder target"},
		{"negative budget", func(p *TaskPlan) { p.Budgets.PerTask.Protocol = -1 }, "budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := DefaultTaskPlan()
			p.Version = 1
			p.Tasks = []PlanTask{
				{ID: "app", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "implement"},
				{ID: "verify", Role: "verifier", Depends: []string{"app"}, Checks: []string{"unit"}},
				{ID: "review", Role: "reviewer", Executor: "external", Depends: []string{"verify"}},
			}
			p.Verification.Checks = []PlanCheck{{ID: "unit", Targets: []string{"app"}}}
			tc.change(&p)
			if _, err := p.Compile([]VerifyCommandSpec{{ID: "unit"}}); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("got %v, want %s", err, tc.reason)
			}
		})
	}
}
