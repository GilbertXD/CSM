package workflow

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"slices"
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

func TestTaskPlanRevalidateWithValidation(t *testing.T) {
	basePlan := func() (TaskPlan, []VerifyCommandSpec) {
		p := DefaultTaskPlan()
		p.Version = 2
		p.Verification.GlobalPaths = []string{"CONTRACT.md"}
		p.Verification.Checks = []PlanCheck{
			{ID: "db-check", Targets: []string{"db"}},
			{ID: "fe-check", Targets: []string{"fe"}},
			{ID: "int-check"},
			{ID: "extra-check"},
		}
		p.Tasks = []PlanTask{
			{ID: "db", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "db", Outputs: []string{"db.py"}},
			{ID: "dbv", Role: "verifier", Depends: []string{"db"}, Checks: []string{"db-check"}},
			{ID: "fe", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "fe", Outputs: []string{"public/"}},
			{ID: "fev", Role: "verifier", Depends: []string{"fe"}, Checks: []string{"fe-check"}},
			{ID: "backend", Role: "builder", Executor: "fake", Workspace: "worktree", Depends: []string{"dbv"}, Task: "api", Inputs: []string{"db.py"}, Outputs: []string{"server.py"}, RevalidateWith: []string{"int-check"}},
			{ID: "join", Kind: "join", Depends: []string{"backend", "fev"}},
			{ID: "verify", Role: "verifier", Depends: []string{"join"}, Checks: []string{"int-check", "extra-check"}},
			{ID: "review", Role: "reviewer", Executor: "external", Depends: []string{"verify"}},
		}
		cmds := []VerifyCommandSpec{{ID: "db-check"}, {ID: "fe-check"}, {ID: "int-check"}, {ID: "extra-check"}}
		return p, cmds
	}

	// Valid plan with join -> verifier compiles cleanly.
	p, cmds := basePlan()
	g, err := p.Compile(cmds)
	if err != nil {
		t.Fatalf("valid plan rejected: %v", err)
	}
	if g.RevalidateSource["backend"] != "join" || !slices.Equal(g.RevalidateVerifiers["backend"], []string{"verify"}) {
		t.Fatalf("unexpected revalidation map: source=%q verifiers=%v", g.RevalidateSource["backend"], g.RevalidateVerifiers["backend"])
	}

	// Valid plan with zero joins (direct builder -> verifier) compiles cleanly.
	pDirect := DefaultTaskPlan()
	pDirect.Version = 2
	pDirect.Verification.Checks = []PlanCheck{{ID: "int-check"}}
	pDirect.Tasks = []PlanTask{
		{ID: "db", Role: "builder", Executor: "fake", Workspace: "worktree", Task: "db", Outputs: []string{"db.py"}},
		{ID: "backend", Role: "builder", Executor: "fake", Workspace: "worktree", Depends: []string{"db"}, Task: "api", Inputs: []string{"db.py"}, Outputs: []string{"server.py"}, RevalidateWith: []string{"int-check"}},
		{ID: "verify", Role: "verifier", Depends: []string{"backend"}, Checks: []string{"int-check"}},
		{ID: "review", Role: "reviewer", Executor: "external", Depends: []string{"verify"}},
	}
	if gd, err := pDirect.Compile([]VerifyCommandSpec{{ID: "int-check"}}); err != nil || gd.RevalidateSource["backend"] != "backend" {
		t.Fatalf("direct verifier failed: err=%v source=%q", err, gd.RevalidateSource["backend"])
	}

	// Omitted vs explicit empty list via JSON v2 unmarshaling.
	rawOmitted, err := json.Marshal(pDirect)
	if err != nil {
		t.Fatal(err)
	}
	var parsed TaskPlan
	if err := jsonv2.Unmarshal(rawOmitted, &parsed, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	if parsed.Tasks[0].RevalidateWith != nil {
		t.Fatalf("omitted revalidate_with should decode as nil, got %#v", parsed.Tasks[0].RevalidateWith)
	}
	pDirect.Tasks[1].RevalidateWith = []string{}
	rawEmpty, err := json.Marshal(pDirect)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawEmpty), `"revalidate_with":[]`) {
		t.Fatalf("expected explicit empty revalidate_with in JSON: %s", rawEmpty)
	}
	parsed = TaskPlan{}
	if err := jsonv2.Unmarshal(rawEmpty, &parsed, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	if parsed.Tasks[1].RevalidateWith == nil || len(parsed.Tasks[1].RevalidateWith) != 0 {
		t.Fatalf("explicit empty revalidate_with should decode as non-nil empty slice, got %#v", parsed.Tasks[1].RevalidateWith)
	}
	if _, err := parsed.Compile([]VerifyCommandSpec{{ID: "int-check"}}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("expected empty revalidate_with error, got %v", err)
	}

	// Reject cases.
	for _, tc := range []struct {
		name   string
		mutate func(*TaskPlan)
		want   string
	}{
		{"plan v1", func(p *TaskPlan) { p.Version = 1 }, "plan version 2"},
		{"empty list", func(p *TaskPlan) { p.Tasks[4].RevalidateWith = []string{} }, "must not be empty"},
		{"duplicate check", func(p *TaskPlan) { p.Tasks[4].RevalidateWith = []string{"int-check", "int-check"} }, "duplicate"},
		{"unknown check", func(p *TaskPlan) { p.Tasks[4].RevalidateWith = []string{"missing"} }, "unknown check"},
		{"non-builder", func(p *TaskPlan) { p.Tasks[5].RevalidateWith = []string{"int-check"} }, "only builders"},
		{"missing inputs", func(p *TaskPlan) { p.Tasks[4].Inputs = nil }, "explicit inputs and outputs"},
		{"missing outputs", func(p *TaskPlan) { p.Tasks[4].Outputs = nil }, "explicit inputs and outputs"},
		{"no upstream dep", func(p *TaskPlan) { p.Tasks[4].Depends = nil }, "upstream dependency"},
		{"upstream check", func(p *TaskPlan) { p.Tasks[4].RevalidateWith = []string{"db-check"} }, "cannot verify candidate"},
		{"other branch check", func(p *TaskPlan) { p.Tasks[4].RevalidateWith = []string{"fe-check"} }, "cannot verify candidate"},
		{"intervening builder before join", func(p *TaskPlan) {
			p.Tasks = append(p.Tasks, PlanTask{ID: "consumer", Role: "builder", Executor: "fake", Workspace: "worktree", Depends: []string{"backend"}, Task: "consume", Outputs: []string{"c.txt"}})
			p.Tasks[5].Depends = []string{"backend", "fev", "consumer"}
		}, "cannot verify candidate"},
		{"consumed by parallel builder before verification", func(p *TaskPlan) {
			p.Tasks = append(p.Tasks,
				PlanTask{ID: "consumer", Role: "builder", Executor: "fake", Workspace: "worktree", Depends: []string{"backend"}, Task: "consume", Outputs: []string{"c.txt"}},
				PlanTask{ID: "final_join", Kind: "join", Depends: []string{"verify", "consumer"}},
				PlanTask{ID: "final_v", Role: "verifier", Depends: []string{"final_join"}, Checks: []string{"extra-check"}},
			)
			p.Tasks[6].Checks = []string{"int-check"}
			p.Tasks[7].Depends = []string{"final_v"}
		}, "consumed by builder consumer before revalidation"},
		{"bypass to review", func(p *TaskPlan) {
			p.Tasks[6].Checks = []string{"int-check"}
			p.Tasks = append(p.Tasks,
				PlanTask{ID: "v2", Role: "verifier", Depends: []string{"join"}, Checks: []string{"extra-check"}},
				PlanTask{ID: "early_review", Role: "reviewer", Executor: "external", Depends: []string{"v2"}},
			)
			p.Tasks[7].Depends = []string{"verify", "early_review"}
		}, "reach reviewer early_review without required revalidation"},
		{"checks split across different sources", func(p *TaskPlan) {
			p.Tasks[4].RevalidateWith = []string{"int-check", "extra-check"}
			p.Tasks[6].Checks = []string{"int-check"}
			p.Tasks = append(p.Tasks,
				PlanTask{ID: "early_v", Role: "verifier", Depends: []string{"backend"}, Checks: []string{"extra-check"}},
			)
			p.Tasks[5].Depends = []string{"early_v", "fev"}
		}, "same candidate source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, cmds := basePlan()
			tc.mutate(&p)
			if _, err := p.Compile(cmds); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
