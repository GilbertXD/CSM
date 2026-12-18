package cli

import (
	"errors"
	"flag"
	"fmt"
	"github.com/GilbertXD/CSM/internal/workflow"
	"io"
	"slices"
	"strings"
	"time"
)

func (r *planRun) shorthand(f *flag.FlagSet) (workflow.TaskPlan, error) {
	p := workflow.DefaultTaskPlan()
	p.Version = 3
	p.Budgets.PerTask.Verify, p.Budgets.PerTask.Review = 4, 3
	if flagWasSet(f, "max-rework") && flagValue[int](f, "max-rework") < 0 {
		return p, executorVersionError{"invalid_arguments", "negative max-rework"}
	}
	t := workflow.PlanTask{ID: flagValue[string](f, "task-id"), Executor: flagValue[string](f, "executor"), Task: flagValue[string](f, "task"), Workspace: flagValue[string](f, "workspace-mode")}
	if t.ID == "" {
		t.ID = "task"
	}
	s := &r.Record
	s.Backoff = flagValue[time.Duration](f, "retry-backoff")
	name, inst := flagValue[string](f, "builder-executor"), flagValue[string](f, "builder-instance")
	if t.Executor != "" && (name != "" || inst != "") {
		return p, errors.New("select either --executor or a Builder binding")
	}
	if flagWasSet(f, "builder-mode") && flagValue[string](f, "builder-mode") != "executor" {
		return p, errors.New("use --executor fake for offline tasks")
	}
	if flagWasSet(f, "builder-session-action") && flagValue[string](f, "builder-session-action") != "new" {
		return p, executorVersionError{"policy_unsupported", "new tasks start with a new session"}
	}
	if (flagWasSet(f, "builder-instance") && inst == "") || (flagWasSet(f, "executor") && t.Executor == "") || (flagWasSet(f, "builder-executor") && name == "") {
		return p, errors.New("empty executor binding")
	}
	if name != "" || inst != "" {
		t.Executor, t.Instance = name, inst
		if inst != "" {
			t.Executor = ""
		}
		if t.Workspace == "" {
			if reg, err := r.selectedRegistration(name); name != "" && err == nil && reg.Simulated && s.Repo != "" && len(s.Config.Commands) == 0 {
				t.Workspace = "direct"
			} else if s.Base != "" {
				t.Workspace = "worktree"
			} else if s.Repo != "" && name != "" && inst == "" {
				if reg, err := r.selectedRegistration(name); err == nil && reg.Simulated {
					t.Workspace = "direct"
				} else {
					return p, errors.New("Builder requires a Git repository or explicit --workspace-mode direct")
				}
			}
		}
	}
	if t.Executor == "" && t.Instance == "" {
		t.Executor = "fake"
	}
	if t.Workspace != "" && t.Workspace != "worktree" && t.Workspace != "direct" {
		return p, errors.New("unsupported workspace mode")
	}
	if t.Workspace == "worktree" && s.Base == "" {
		return p, errors.New("worktree requires a Git repository and requires a committed HEAD")
	}
	if t.Workspace == "worktree" {
		t.Role = "builder"
	}
	var err error
	t.Permissions, err = readPermissions(f, "builder-permissions")
	if err != nil {
		return p, err
	}
	t.ResourceRefs, err = parseResourceRefFlags(f)
	if err != nil {
		return p, err
	}
	a, err := runAssemblyInput(f)
	if err != nil {
		return p, err
	}
	t.Instructions, t.RulesDir, t.SkillsDir, t.MCPFile = a.Instructions, a.RulesDir, a.SkillsDir, a.MCPFile
	if flagWasSet(f, "max-steps") {
		p.Budgets.Run.MaxAttempts = flagValue[int](f, "max-steps")
	}
	if flagWasSet(f, "max-replans") {
		p.Budgets.Run.MaxReplans = flagValue[int](f, "max-replans")
	}
	if flagWasSet(f, "max-rework") {
		p.Budgets.PerTask.Verify = flagValue[int](f, "max-rework")
		p.Budgets.PerTask.Review = p.Budgets.PerTask.Verify
	}
	for k, v := range map[string]*int{"max-env-retries": &p.Budgets.PerTask.Env, "max-protocol-retries": &p.Budgets.PerTask.Protocol, "max-verify-reworks": &p.Budgets.PerTask.Verify, "max-review-reworks": &p.Budgets.PerTask.Review} {
		if flagWasSet(f, k) {
			*v = flagValue[int](f, k)
		}
	}
	if mode := flagValue[string](f, "verifier-mode"); flagWasSet(f, "verifier-mode") && mode != "command" {
		return p, errors.New("provide trusted --verify-cmd or use an ordinary task")
	}
	if flagWasSet(f, "reviewer-mode") && flagValue[string](f, "reviewer-mode") != "external" {
		return p, errors.New("engineering delivery requires external review")
	}
	if len(s.Config.Commands) > 0 {
		if t.Workspace == "direct" {
			return p, errors.New("trusted engineering checks require a worktree")
		}
		t.Workspace, t.Role = "worktree", "builder"
		verify := workflow.PlanTask{ID: "verify", Role: "verifier", Depends: []string{t.ID}}
		for _, cmd := range s.Config.Commands {
			verify.Checks = append(verify.Checks, cmd.ID)
			p.Verification.Checks = append(p.Verification.Checks, workflow.PlanCheck{ID: cmd.ID, Targets: []string{t.ID}})
		}
		if flagWasSet(f, "verify-repair-session-action") {
			if flagValue[string](f, "verify-repair-session-action") == "new" {
				p.Repair.ResumeRounds = 0
			} else {
				t.RequireResume = true
			}
		}
		p.Tasks = []workflow.PlanTask{t, verify, {ID: "review", Role: "reviewer", Task: "Review verified changes", Executor: "external", Depends: []string{"verify"}}}
	} else {
		for _, k := range []string{"verifier-mode", "reviewer-mode", "verify-repair-session-action", "verify-timeout", "max-verify-reworks", "max-review-reworks", "max-rework"} {
			if flagWasSet(f, k) {
				return p, fmt.Errorf("--%s requires trusted --verify-cmd or --verify-spec", k)
			}
		}
		p.Tasks = []workflow.PlanTask{t}
	}
	s.Requirement = t.Task
	if strings.TrimSpace(t.Task) == "" {
		return p, errors.New("missing --task")
	}
	return p, nil
}
func (r *planRun) validateWorkspaces() error {
	for _, t := range r.Record.Plan.Tasks {
		if !t.Plain() && r.Record.Base == "" {
			return errors.New("Git nodes require a committed --workspace")
		}
		if t.Workspace == "direct" && (len(r.Record.Plan.Tasks) > 1 || r.Record.Repo == "") {
			return errors.New("direct needs a single task and explicit workspace")
		}
	}
	return nil
}
func (r *planRun) readResult(f *flag.FlagSet, out, stderr io.Writer) int {
	s := &r.Record
	id := flagValue[string](f, "result")
	v := flagValue[int](f, "result-version")
	graph := flagValue[int](f, "graph")
	if v == 0 {
		if slices.Contains(s.Invalidated, id) {
			return commandError(out, stderr, "invalid_result", "current result invalidated")
		}
		v = s.Results[id].Version
	}
	if graph != 0 && graph != s.Revision || v < 1 || v > len(s.Versions[id]) {
		return commandError(out, stderr, "invalid_result", "unknown graph, node or version")
	}
	res := s.Versions[id][v-1]
	data := map[string]any{"graph_id": s.Revision, "node_id": id, "result": res}
	if ref := res.Body; ref != nil {
		if ref.Graph != s.Revision || ref.Node != id || ref.Version != v {
			return commandError(out, stderr, "invalid_result", "identity mismatch")
		}
		body, err := r.Store.LoadResult(s.ID, *ref)
		if err != nil {
			return commandError(out, stderr, "invalid_result", fmt.Sprint(err))
		}
		data["text"] = body.Text
		if len(body.Structured) > 0 {
			data["structured"] = body.Structured
		}
	}
	return reportJSON(out, stderr, data)
}
