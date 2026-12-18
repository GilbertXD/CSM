package cli

import (
	"errors"
	"flag"
	"fmt"
	"github.com/GilbertXD/CSM/internal/workflow"
	"io"
)

func (r *planRun) shorthand(f *flag.FlagSet) (workflow.TaskPlan, error) {
	p := workflow.DefaultTaskPlan()
	p.Version = 3
	t := workflow.PlanTask{ID: flagValue[string](f, "task-id"), Executor: flagValue[string](f, "executor"), Task: flagValue[string](f, "task"), Workspace: flagValue[string](f, "workspace-mode")}
	if t.ID == "" {
		t.ID = "task"
	}
	if t.Workspace == "worktree" {
		t.Role = "builder"
	}
	p.Tasks = []workflow.PlanTask{t}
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
