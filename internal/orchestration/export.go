package orchestration

import (
	"context"
	"errors"
	"slices"

	"github.com/GilbertXD/CSM/internal/workflow"
)

// ExportWorkspace returns the current files of the last task to own a private
// directory. A published text result survives reuse, but the directory is not
// a historical snapshot. Never attribute a continued session to its old graph.
func (r *Run) ExportWorkspace(ctx context.Context, graph int, task string) (string, TaskResult, error) {
	s := &r.Record
	if s.Status != workflow.StatusCompleted || s.Interrupt != nil || s.InFlight != "" || s.Unresolved() != nil {
		return "", TaskResult{}, errors.New("file delivery requires a completed Run")
	}
	for _, req := range s.AllRequests() {
		if err := r.Tasks.RequireNoResidualProcesses(req.RunID); err != nil {
			return "", TaskResult{}, err
		}
	}
	selected := *s
	selected.Attempts = slices.Clone(s.Attempts)
	selected.Checks = slices.Clone(s.Checks)
	if err := selected.SelectGraph(graph); err != nil {
		return "", TaskResult{}, err
	}
	req, ok := selected.Requests[task]
	if !ok || !privateScratch(r.Dir, req, false) || !slices.ContainsFunc(selected.Plan.Tasks, func(t workflow.PlanTask) bool {
		return t.ID == task && t.Plain() && t.Workspace != "direct"
	}) {
		return "", TaskResult{}, errors.New("select a private ordinary task with an existing workspace")
	}
	reused := func(requests map[string]workflow.RunRequest) bool {
		for _, other := range requests {
			if other.RunID == req.RunID || other.Workspace == req.Workspace {
				return true
			}
		}
		return false
	}
	if graph < s.Revision && reused(s.Requests) || slices.ContainsFunc(s.Archives, func(a Archive) bool {
		return a.Revision > graph && reused(a.Requests)
	}) {
		return "", TaskResult{}, errors.New("workspace continued in a later graph, select its latest owner")
	}
	for i := len(selected.Attempts) - 1; i >= 0; i-- {
		a := &selected.Attempts[i]
		if a.Task != task || a.Blocked {
			continue
		}
		published, err := selected.publication(a)
		if err != nil || a.Disposition != "published" || published.Source != -1 || published.Body == nil ||
			slices.Contains(selected.Invalidated, task) || Fingerprint(published) != Fingerprint(selected.Results[task]) {
			break
		}
		if err := r.Confirm(ctx, published); err != nil {
			return "", TaskResult{}, err
		}
		return req.Workspace, published, nil
	}
	return "", TaskResult{}, errors.New("no valid published result for this task")
}
