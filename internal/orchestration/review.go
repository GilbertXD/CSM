package orchestration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

func (r *Run) Decide(ctx context.Context, decision, target, summary, feedback, rollback string) error {
	s := &r.Record
	pause := s.Interrupt
	switch decision {
	case "reject":
		if pause.Kind != "plan_challenge" && pause.Kind != "challenge_evidence_required" {
			return errors.New("no challenge pending")
		}
		if s.Results[pause.Task].Key == "" {
			s.Pending[pause.Task] = TaskRequest{Mode: workflow.ExecutionModeBuild, Feedback: "Challenge rejected: " + summary}
		}
	case "approve":
		if pause.Kind != "review_required" {
			return errors.New("no review pending")
		}
		res := s.Results[pause.Task]
		if res.Commit != pause.Commit || len(res.Reports) == 0 {
			return errors.New("stale review")
		}
		if err := r.Confirm(ctx, res); err != nil {
			return err
		}
		for anc := range r.DAG.Ancestors[pause.Task] {
			if s.Results[anc].PendingRevalidation {
				return fmt.Errorf("cannot approve while candidate %s is pending revalidation", anc)
			}
			if vt := r.DAG.Tasks[anc]; vt.Role == "verifier" && r.DAG.Source[anc] == r.DAG.Source[pause.Task] {
				covered, err := r.ReportsCoverChecks(ctx, s.Results[anc].Reports, vt.Checks, res.Commit)
				if err != nil {
					return err
				}
				if !covered {
					return fmt.Errorf("incomplete or unbound verification reports for %s", anc)
				}
			}
		}
		res.Verdict = "approved"
		res.Version = 0
		res.Approval = summary
		s.Results[pause.Task] = res
	case "revise":
		if feedback == "" || r.DAG.Tasks[target].Role != "builder" || !r.DAG.Ancestors[pause.Task][target] {
			return errors.New("revision requires --feedback and an upstream Builder --target")
		}
		res, ok := s.Results[target]
		if !ok {
			return errors.New("missing target result")
		}
		if err := r.Confirm(ctx, res); err != nil {
			return err
		}
		if rollback != "" {
			if err := r.rollback(ctx, target, rollback); err != nil {
				return err
			}
		}
		r.RevokePendingRetention(target, "explicit_revise")
		delete(s.Origins, target)
		for _, task := range s.Plan.Tasks {
			if r.DAG.Ancestors[task.ID][target] && s.Results[task.ID].PendingRevalidation {
				r.RevokePendingRetention(task.ID, "upstream_revise")
				delete(s.Results, task.ID)
			}
		}
		s.Pending[target] = TaskRequest{Mode: workflow.ExecutionModeReviewRework, Feedback: fmt.Sprintf("Issue %s at %s. %s\nRequired: %s", pause.ID, pause.Commit, summary, feedback)}
		// A blocked verifier has already recorded and removed its failed result.
		if v, ok := s.Results[pause.Task]; ok {
			v.Verdict = "revise"
			s.publish(pause.Task, v)
			delete(s.Results, pause.Task)
		}

	default:
		return errors.New("expected approve, revise, reject or replan")
	}
	return nil
}

func (r *Run) rollback(ctx context.Context, id, to string) error {
	s := &r.Record
	res := s.Results[id]
	tree := &s.Trees[res.Source]
	n := slices.Index(tree.Active, to)
	sha := tree.Base
	if to != "base" {
		if n < 0 {
			return errors.New("rollback requires base or an active checkpoint of the target task")
		}
		for _, ref := range tree.Refs {
			if ref.ID == to {
				sha = ref.CommitSHA
			}
		}
	}
	if err := workspace.Rollback(ctx, tree.Spec, sha, tree.Head); err != nil {
		return err
	}
	tree.Head = sha
	tree.Active = tree.Active[:n+1]
	delete(s.Sessions, id)
	delete(s.Origins, id)
	r.RevokePendingRetention(id, "rollback")
	for _, task := range s.Plan.Tasks {
		if r.DAG.Ancestors[task.ID][id] && s.Results[task.ID].PendingRevalidation {
			r.RevokePendingRetention(task.ID, "rollback")
			delete(s.Results, task.ID)
		}
	}
	s.Events = append(s.Events, "rollback "+id+" "+to+" "+sha)
	return nil
}

// Preflight every tree before removing any. This also covers earlier graphs.
func (r *Run) checkCleanup(ctx context.Context, dirty bool) error {
	if err := r.VerifyTreeOwners(); err != nil {
		return err
	}
	for _, tree := range r.Record.Trees {
		if tree.Cleaned {
			continue
		}
		if err := workspace.CheckCleanup(ctx, tree.Spec, tree.Head, dirty, tree.Refs...); err != nil {
			return err
		}
	}
	return nil
}

func (r *Run) Cleanup(ctx context.Context, dirty bool) error {
	s := &r.Record
	if !s.Status.AllowsWorktreeCleanup() {
		return errors.New("abort before cleanup")
	}
	if dirty && s.Status == workflow.StatusCompleted {
		return errors.New("cannot discard a completed worktree")
	}
	if err := r.checkCleanup(ctx, dirty); err != nil {
		return err
	}
	for i := range s.Trees {
		tree := &s.Trees[i]
		if tree.Cleaned {
			continue
		}
		if err := workspace.CleanupWorktreeWithOptions(ctx, tree.Spec, tree.Head, dirty, tree.Refs...); err != nil {
			return err
		}
		tree.Cleaned = true
		if err := r.Save(); err != nil {
			return err
		}
	}
	for _, req := range s.AllRequests() {
		dir, err := r.Tasks.RunDir(req.RunID)
		if err != nil {
			return err
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		paths := storage.StepPaths(dir, req.ExecutorSelection, 1, "env-001")
		sessions, err := filepath.Rel(dir, filepath.Dir(paths.SessionDataDir))
		if err == nil {
			err = root.RemoveAll(sessions)
		}
		root.Close()
		if err != nil {
			return err
		}
	}
	s.Sessions = nil
	return r.Save()
}

func (s *PlanState) AllRequests() []workflow.RunRequest {
	var reqs []workflow.RunRequest
	for _, a := range s.Archives {
		for _, req := range a.Requests {
			reqs = append(reqs, req)
		}
	}
	for _, req := range s.Requests {
		reqs = append(reqs, req)
	}
	return reqs
}
