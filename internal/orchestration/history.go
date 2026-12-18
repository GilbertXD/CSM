package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"os"
	"slices"
	"strings"
)

// Trees, checks and attempts keep their Run-wide indices across graph switches.
// The sealed view contains only graph-local state and references.
type Archive struct {
	PlanView
	Plan     workflow.TaskPlan
	Config   workflow.VerifierConfig
	Reason   string
	Requests map[string]workflow.RunRequest
	Sessions map[string]workflow.SessionRef
}
type GraphSummary struct {
	ID     int    `json:"graph_id"`
	Status string `json:"status"`
	Reason string `json:"boundary,omitempty"`
	Nodes  int    `json:"nodes"`
}

func (s *PlanState) Graphs() []GraphSummary {
	var out []GraphSummary
	for _, a := range s.Archives {
		out = append(out, GraphSummary{a.Revision, a.GraphStatus, a.Reason, len(a.Plan.Tasks)})
	}
	if s.Revision > len(s.Archives) {
		out = append(out, GraphSummary{s.Revision, s.GraphStatus, "", len(s.Plan.Tasks)})
	}
	return out
}

func (s *PlanState) SelectGraph(g int) error {
	if g == s.Revision && g > 0 {
		return nil
	}
	if g < 1 || g > len(s.Archives) {
		return errors.New("unknown graph")
	}
	a := s.Archives[g-1]
	attempts, checks, trees := s.Attempts, s.Checks, s.Trees
	s.PlanView, s.Config, s.Plan, s.Requests = a.PlanView, a.Config, a.Plan, a.Requests
	s.Attempts = slices.DeleteFunc(attempts, func(x TaskAttempt) bool { return x.Revision != g })
	s.Checks = slices.DeleteFunc(checks, func(c CheckRecord) bool { return c.Graph != g })
	// Preserve source indices without exposing worktrees from later graphs.
	for _, tree := range trees {
		if tree.Graph <= g {
			s.Trees = append(s.Trees, tree)
		}
	}
	return nil
}
func (r *Run) Seal(reason string) error {
	s := &r.Record
	if s.InFlight != "" || len(s.Archives)+1 != s.Revision || slices.ContainsFunc(s.Attempts, func(a TaskAttempt) bool { return a.Finished.IsZero() }) {
		return errors.New("unfinished operations block graph switch")
	}
	view := s.PlanView
	view.Attempts, view.Checks, view.Trees, view.Events = nil, nil, nil, nil
	if reason == "replan" {
		view.GraphStatus = "canceled"
	}
	a := Archive{view, s.Plan, s.Config, reason, s.Requests, s.Sessions}
	// Freeze nested slices even for a replan retaining identical task inputs.
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	var frozen Archive
	if err = json.Unmarshal(data, &frozen); err != nil {
		return err
	}
	s.Archives = append(s.Archives, frozen)
	s.Versions = nil
	s.Nodes = nil
	s.Schedule = nil
	s.Delivery = nil
	s.CheckCoverage = nil
	s.Challenges = nil
	s.Sessions = map[string]workflow.SessionRef{}
	s.Continued = nil
	s.Origins = nil
	s.FailedRetentions = nil
	s.Retentions = nil
	s.Consecutive = map[string]int{}
	s.Pending = map[string]TaskRequest{}
	s.Revision++
	return nil
}
func (r *Run) importResult(ctx context.Context, ref workflow.InputRef) (TaskResult, error) {
	s := &r.Record
	if ref.Graph < 1 || ref.Graph > len(s.Archives) {
		return TaskResult{}, errors.New("unknown source graph")
	}
	a := s.Archives[ref.Graph-1]
	res, ok := a.Results[ref.Node]
	if !ok || res.PendingRevalidation || len(res.Candidates) > 0 && a.Delivery == nil || res.Version != ref.Version || ref.Version < 1 || ref.Version > len(a.Versions[ref.Node]) || slices.Contains(a.Invalidated, ref.Node) || Fingerprint(res) != Fingerprint(a.Versions[ref.Node][ref.Version-1]) {
		return TaskResult{}, errors.New("unavailable or superseded input")
	}
	if ref.Kind == "git" {
		if res.Commit == "" || res.Source < 0 || res.Source >= len(s.Trees) || s.Trees[res.Source].Spec.RepoRoot != s.Repo {
			return TaskResult{}, errors.New("unbound Git source")
		}
	} else if res.Body == nil || res.Body.Graph != ref.Graph || res.Body.Node != ref.Node || res.Body.Version != ref.Version {
		return TaskResult{}, errors.New("unbound result body")
	}
	return res, r.Confirm(ctx, res)
}
func (r *Run) ValidateImports(ctx context.Context) error {
	for _, t := range r.Record.Plan.Tasks {
		for _, ref := range t.Imports {
			if _, err := r.importResult(ctx, ref); err != nil {
				return fmt.Errorf("%s: %w", t.ID, err)
			}
		}
	}
	return nil
}
func (r *Run) Imported(ctx context.Context, t workflow.PlanTask) (string, string, error) {
	var text strings.Builder
	var commit string
	for _, ref := range t.Imports {
		res, err := r.importResult(ctx, ref)
		if err != nil {
			return "", "", err
		}
		fmt.Fprintf(&text, "\nGraph %d node %s version %d (input only)\n", ref.Graph, ref.Node, ref.Version)
		if ref.Kind == "git" {
			commit = res.Commit
			text.WriteString(commit)
			continue
		}
		body, err := r.Store.LoadResult(r.Record.ID, *res.Body)
		if err != nil {
			return "", "", err
		}
		text.WriteString(body.Text)
		text.Write(body.Structured)
	}
	return text.String(), commit, nil
}

// Explicit continuation is exclusive to the immediately preceding graph. It
// may reuse only the exact private environment and a confirmed workspace.
func (r *Run) BindContinuations(ctx context.Context) error {
	s := &r.Record
	s.Continued = map[string]int{}
	taken := map[string]bool{}
	for _, t := range s.Plan.Tasks {
		for _, ref := range t.Imports {
			if ref.Session == "" {
				continue
			}
			res, err := r.importResult(ctx, ref)
			if err != nil {
				return err
			}
			a := s.Archives[ref.Graph-1]
			old, b := a.Requests[ref.Node], s.Bindings[t.ID]
			prior := a.Bindings[ref.Node]
			session := a.Sessions[ref.Node]
			dir, err := r.Tasks.RunDir(old.RunID)
			ok := err == nil && ref.Graph+1 == s.Revision && !taken[old.RunID] && session.SessionID != "" && session.Validate() == nil && session.Executor == b.Executor && b.Resume && b.Digest == prior.Digest && b.Resources == prior.Resources && b.Preset == prior.Preset && b.Instance == prior.Instance && r.CanContinue(ctx, old)
			if ok {
				path := storage.StepPaths(dir, old.ExecutorSelection, len(s.Attempts)+1, session.EnvID).SessionDataDir
				info, e := os.Lstat(path)
				ok = e == nil && info.Mode() == os.ModeDir|0700
			}
			if t.Plain() {
				i := slices.IndexFunc(a.Plan.Tasks, func(v workflow.PlanTask) bool { return v.ID == ref.Node })
				ok = ok && i >= 0 && res.Source == -1 && t.Workspace != "direct" && a.Plan.Tasks[i].Workspace != "direct"
			} else {
				ok = ok && ref.Kind == "git" && res.Source >= 0
			}
			if !ok {
				if ref.Session == "require" {
					return fmt.Errorf("%s: incompatible required session", t.ID)
				}
				s.Events = append(s.Events, "new session: incompatible binding or workspace "+t.ID)
				continue
			}
			old.TaskID, old.Requirement = t.ID, t.Task
			s.Requests[t.ID] = old
			s.Sessions[t.ID] = session
			s.Continued[t.ID] = res.Source
			taken[old.RunID] = true
		}
	}
	return nil
}
