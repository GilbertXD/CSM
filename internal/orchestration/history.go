package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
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
	if g < 1 || g > s.Revision {
		return errors.New("unknown graph")
	}
	attempts, checks := s.Attempts, s.Checks
	if g != s.Revision {
		if g > len(s.Archives) || s.Archives[g-1].Revision != g {
			return errors.New("missing graph archive")
		}
		a := s.Archives[g-1]
		s.PlanView, s.Config, s.Plan, s.Requests = a.PlanView, a.Config, a.Plan, a.Requests
	}
	s.Attempts = slices.DeleteFunc(attempts, func(x TaskAttempt) bool { return x.Revision != g })
	s.Checks = slices.DeleteFunc(checks, func(c CheckRecord) bool { return c.Graph != g })
	return nil
}

func (r *Run) Seal(reason string) error {
	s := &r.Record
	if s.InFlight != "" || len(s.Archives)+1 != s.Revision || s.Unresolved() != nil {
		return errors.New("unfinished operations block graph switch")
	}
	view := s.PlanView
	view.Attempts, view.Checks, view.Events = nil, nil, nil
	// Keep original source indices and heads even if a later graph explicitly
	// continues a session on one of these trees.
	view.Trees = slices.Clone(s.Trees)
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
	s.Invalidated = nil
	s.Versions = nil
	s.Nodes = nil
	s.Schedule = nil
	s.Delivery = nil
	s.CheckCoverage = nil
	s.Challenges = nil
	s.Recoveries = nil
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
	if res.Source >= 0 {
		if res.Source >= len(a.Trees) || res.Source >= len(s.Trees) {
			return TaskResult{}, errors.New("missing historical source")
		}
		frozen, live := a.Trees[res.Source], s.Trees[res.Source]
		if frozen.Spec != live.Spec || !slices.ContainsFunc(frozen.Refs, func(pin workspace.CheckpointRef) bool {
			return pin.Ref != "" && pin.CommitSHA == res.Commit && slices.Contains(live.Refs, pin)
		}) {
			return TaskResult{}, errors.New("historical checkpoint identity mismatch")
		}
	}
	return res, r.confirmResult(ctx, res, false)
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

func privateScratch(root string, req workflow.RunRequest, create bool) bool {
	parent := filepath.Join(root, "scratch")
	if workflow.ValidateRunID(req.RunID) != nil || req.Workspace != filepath.Join(parent, req.RunID) {
		return false
	}
	for _, name := range []string{parent, req.Workspace} {
		if create {
			if err := hostfs.Mkdir(name, 0700); err != nil && !os.IsExist(err) {
				return false
			}
		}
		info, err := os.Lstat(name)
		if err != nil || !hostfs.PrivateDir(name, info) {
			return false
		}
	}
	return true
}

func requiredSessionImport(t workflow.PlanTask) *workflow.InputRef {
	for i := range t.Imports {
		if t.Imports[i].Session == "require" {
			return &t.Imports[i]
		}
	}
	return nil
}

// Older schema 18 pauses dropped Continued even though the imported session
// and its workspace were still bound. Reuse only that exact binding.
func (r *Run) resumeQuotaImport(ctx context.Context, t workflow.PlanTask) error {
	ref := requiredSessionImport(t)
	if ref == nil {
		return nil
	}
	s := &r.Record
	res, err := r.importResult(ctx, *ref)
	if err != nil {
		return err
	}
	from := s.Archives[ref.Graph-1]
	source, bound := s.Continued[t.ID]
	if ref.Graph+1 != s.Revision || s.Requests[t.ID].RunID != from.Requests[ref.Node].RunID ||
		s.Sessions[t.ID] != from.Sessions[ref.Node] || (bound && source != res.Source) {
		return errors.New("required session binding changed during quota pause")
	}
	if res.Source >= 0 {
		tree := s.Trees[res.Source]
		if tree.BoundGraph != s.Revision || tree.BoundTask != t.ID || tree.Base != res.Commit || tree.Head != res.Commit {
			return errors.New("required session worktree changed during quota pause")
		}
	}
	if s.Continued == nil {
		s.Continued = make(map[string]int)
	}
	s.Continued[t.ID] = res.Source
	return nil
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
				ok = e == nil && hostfs.PrivateDir(path, info)
			}
			if t.Plain() {
				i := slices.IndexFunc(a.Plan.Tasks, func(v workflow.PlanTask) bool { return v.ID == ref.Node })
				ok = ok && privateScratch(r.Dir, old, false) && i >= 0 && res.Source == -1 && t.Workspace != "direct" && a.Plan.Tasks[i].Workspace != "direct"
			} else {
				ok = ok && ref.Kind == "git" && res.Source >= 0 && r.Confirm(ctx, res) == nil
				if ok {
					tree := &s.Trees[res.Source]
					ok = tree.BoundGraph != s.Revision && (tree.BoundTask == "" || tree.BoundTask == ref.Node)
					if ok {
						// Keep every pin, but begin a new rollback chain at the imported commit.
						tree.Base, tree.Active = res.Commit, nil
						tree.BoundGraph, tree.BoundTask = s.Revision, t.ID
					}
				}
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

// PrepareGraph modifies the in-memory working copy only. The caller holds the
// Run lock through binding, input pinning and the single publication of the
// new active graph. A rejected submission leaves the old interrupt usable.
func (r *Run) PrepareGraph(ctx context.Context, p workflow.TaskPlan, cfg workflow.VerifierConfig, reason string) ([]workflow.PlanTask, error) {
	s := &r.Record
	if p.Budgets.Run != s.Plan.Budgets.Run {
		return nil, errors.New("cannot replace Run budgets")
	}
	kind := "next"
	if reason != "" {
		kind = "replan"
		if s.Interrupt.Kind == "challenge_evidence_required" {
			return nil, errors.New("supply evidence before accepting a challenge")
		}
		if s.Replans >= s.Plan.Budgets.Run.MaxReplans || p.Budgets != s.Plan.Budgets {
			return nil, errors.New("replan budget exhausted or modified")
		}
	}
	dag, err := p.Compile(cfg.Commands)
	if err != nil {
		return nil, err
	}
	if dag.Final != "" && s.DeliveryMode == "ordinary" {
		return nil, errors.New("start the Run with --delivery engineering for verified delivery")
	}
	// Recheck external effects at the boundary even if the host is not
	// importing that particular publication into the next graph.
	for _, tree := range s.Trees {
		if tree.Cleaned {
			continue
		}
		if tree.Spec.RepoRoot != s.Repo {
			return nil, errors.New("foreign managed tree")
		}
		if err = workspace.VerifyCheckpointRefs(ctx, tree.Spec, tree.Refs); err == nil {
			err = workspace.VerifyExclusiveState(ctx, tree.Spec, tree.Head, true)
		}
		if err != nil {
			return nil, fmt.Errorf("inspect worktree %s with runs recover --run-id %s before retrying this interrupt: %w", tree.Spec.RunID, s.ID, err)
		}
	}
	if err = r.Seal(kind); err != nil {
		return nil, err
	}
	prior := s.Archives[len(s.Archives)-1]
	old := r.DAG
	s.Plan, s.Config, r.DAG = p, cfg, dag
	s.Requests = map[string]workflow.RunRequest{}
	s.Bindings = map[string]TaskBinding{}
	s.Results = map[string]TaskResult{}
	if err = r.ValidateImports(ctx); err != nil {
		return nil, err
	}
	if kind == "next" {
		s.Used = map[string]workflow.TaskBudget{}
		return slices.DeleteFunc(slices.Clone(p.Tasks), func(t workflow.PlanTask) bool { return !t.Dispatch() }), nil
	}
	// A revision keeps the original per-node quotas. Only identical contracts
	// and confirmed publications may seed the next pass. visit checks the
	// dependency identities again, including file scope and command snapshots.
	s.Replans++
	var pending []workflow.PlanTask
	for _, t := range p.Tasks {
		id := t.ID
		orig, exists := old.Tasks[id]
		if exists && (orig.Role != t.Role || orig.Kind != t.Kind) {
			return nil, fmt.Errorf("role changed for %s; choose a new ID", id)
		}
		changed := Fingerprint(orig) != Fingerprint(t)
		if t.Dispatch() {
			if changed || id == s.Interrupt.Task {
				s.Pending[id] = TaskRequest{Mode: workflow.ExecutionModeReplan, Feedback: reason}
			}
			orig.Task, orig.Depends, orig.Inputs, orig.Outputs, orig.RevalidateWith = t.Task, t.Depends, t.Inputs, t.Outputs, t.RevalidateWith
			if !exists || Fingerprint(orig) != Fingerprint(t) {
				pending = append(pending, t)
			} else {
				s.Requests[id], s.Bindings[id] = prior.Requests[id], prior.Bindings[id]
			}
		}
		res := prior.Results[id]
		if changed || id == s.Interrupt.Task || t.Role == "reviewer" || res.PendingRevalidation || res.Key == "" || slices.Contains(prior.Invalidated, id) {
			continue
		}
		if t.Role == "verifier" && (Fingerprint(cfg) != Fingerprint(prior.Config) || Fingerprint(p.Verification) != Fingerprint(prior.Plan.Verification)) {
			continue
		}
		if err = r.Confirm(ctx, res); err != nil {
			return nil, err
		}
		if res.Body != nil {
			body, e := r.Store.LoadResult(s.ID, *res.Body)
			if e != nil {
				return nil, e
			}
			ref, e := r.Store.SaveResult(s.ID, s.Revision, id, 1, body)
			if e != nil {
				return nil, e
			}
			res.Body = &ref
		}
		res.Version = 0
		s.Results[id] = res
	}
	// A cached descendant still needs to prove its inputs in visit before
	// it can be handed off. This includes changes to verification commands.
	for id := range s.Results {
		for dep := range dag.Ancestors[id] {
			if _, ok := s.Results[dep]; !ok {
				s.Invalidated = append(s.Invalidated, id)
				break
			}
		}
	}
	return pending, nil
}

func (r *Run) CheckLimits() error {
	for name := range r.Record.Plan.ExecutorLimits {
		if !slices.ContainsFunc(r.Record.Plan.Tasks, func(t workflow.PlanTask) bool { return r.Record.Bindings[t.ID].Executor == name }) {
			return fmt.Errorf("unknown executor limit %q", name)
		}
	}
	return nil
}
