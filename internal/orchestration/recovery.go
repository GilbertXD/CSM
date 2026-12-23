package orchestration

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

// RecoveryEvidence also decodes historical schema 17 audit entries.
type RecoveryEvidence struct {
	Graph         int                      `json:"graph_id"`
	Task          string                   `json:"task_id"`
	Attempt       int                      `json:"attempt_id"`
	Interrupt     string                   `json:"interrupt_id,omitempty"`
	Scene         string                   `json:"scene_sha256,omitempty"`
	Workspace     string                   `json:"workspace"`
	Digest        string                   `json:"workspace_sha256,omitempty"`
	Changed       []string                 `json:"changed_paths,omitempty"`
	Base          string                   `json:"checkpoint_commit,omitempty"`
	Version       int                      `json:"last_version,omitempty"`
	Downstream    []string                 `json:"downstream,omitempty"`
	Error         string                   `json:"error,omitempty"`
	Receipt       string                   `json:"runtime_receipt"`
	ReceiptDigest string                   `json:"receipt_sha256,omitempty"`
	Disposition   string                   `json:"disposition,omitempty"`
	Attempts      int                      `json:"reserved_attempts,omitempty"`
	Limit         int                      `json:"max_attempts,omitempty"`
	Used          workflow.TaskBudget      `json:"task_used,omitzero"`
	Ledger        *dispatchbudget.Snapshot `json:"dispatch_budget,omitempty"`
	Session       bool                     `json:"session_available,omitempty"`
	Actions       []string                 `json:"actions,omitempty"`
	Limits        []string                 `json:"limitations,omitempty"`
}

type RecoveryRecord struct {
	Stage    string `json:"stage,omitempty"`
	External string `json:"external_effects,omitempty"`

	RecoveryEvidence
	Decision string                   `json:"decision"`
	Summary  string                   `json:"summary,omitempty"`
	At       time.Time                `json:"decided_at"`
	Pin      *workspace.CheckpointRef `json:"preserved,omitempty"`
	Applied  bool                     `json:"applied"`
}

func (s *PlanState) exclusiveTree(idx int) bool {
	spec := s.Trees[idx].Spec
	for i, other := range s.Trees {
		if i != idx && (other.Spec.RunID == spec.RunID || other.Spec.WorktreePath == spec.WorktreePath) {
			return false
		}
	}
	return true
}

func (s *PlanState) treeFor(a *TaskAttempt) int {
	return slices.IndexFunc(s.Trees, func(t TaskTree) bool {
		return a.Tree != "" && t.Spec.RunID == a.Tree && !t.Cleaned && t.Spec.RepoRoot == s.Repo && t.BoundGraph == a.Revision && t.BoundTask == a.Task
	})
}

// Recovery is serialized under the Run lock, after all worker callbacks
// return. An interrupted rollback is represented by the same attempt and
// recovery record on every invocation.
func (r *Run) settle(ctx context.Context, stopping bool) error {
	s := &r.Record
	var guard *dispatchbudget.Guard
	var ledgerErr error
	if s.Budget != nil {
		guard, ledgerErr = dispatchbudget.New(*s.Budget)
		if ledgerErr == nil {
			ledgerErr = s.CheckReservations(guard)
		}
		if ledgerErr == nil {
			var snap dispatchbudget.Snapshot
			snap, ledgerErr = guard.Snapshot()
			if ledgerErr == nil && snap.TotalConsumed < s.BudgetFloor {
				ledgerErr = errors.New("bound ledger lost previous charges")
			}
		}
	}
	if ledgerErr != nil && s.Unresolved() == nil {
		r.failRecovery("", "dispatch_integrity", ledgerErr.Error())
	}
	for i := range s.Attempts {
		a := &s.Attempts[i]
		if a.Revision != s.Revision {
			continue
		}
		switch a.Disposition {
		case "failed":
			r.failRecovery(a.Task, a.Error, "previous recovery failed")
			continue
		case "canceled":
			s.Status, s.Interrupt = workflow.StatusCanceled, nil
			continue
		case "exhausted":
			s.Status, s.Interrupt = workflow.StatusMaxStepsExceeded, nil
			continue
		case "published", "paused", "challenge", "not_started", "superseded", "retry":
			continue
		}
		if err := r.settleAttempt(ctx, a, guard, ledgerErr, stopping); err != nil {
			if r.saveErr != nil {
				return r.saveErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if a.Error == "" {
				a.Error = "unconfirmed_execution"
			}
			rec := r.recoveryRecord(a)
			rec.Summary = err.Error()
			a.Finished = finishTime(a.Finished)
			if stopping && a.Error == "canceled" && (rec.Applied || a.Resolution == "unavailable") {
				a.Disposition = "canceled"
				s.Status, s.Interrupt = workflow.StatusCanceled, nil
				continue
			}
			a.Disposition = "failed"
			r.failRecovery(a.Task, a.Error, err.Error())
		}
	}
	if s.Error != nil && s.Status != workflow.StatusMaxStepsExceeded && s.Status != workflow.StatusCanceled {
		s.Status = workflow.StatusFailed
		if s.Interrupt != nil {
			s.Waiting = append([]PlanPause{*s.Interrupt}, s.Waiting...)
		}
		s.Interrupt = nil
	}
	return r.persist(false)
}

func finishTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t
}

func (r *Run) failRecovery(id, code, message string) {
	s := &r.Record
	r.invalidateAfterFailure(id)
	if n := s.Nodes[id]; n != nil {
		n.State, n.Wait, n.Finished = "failed", "", finishTime(n.Finished)
	}
	if s.Error == nil {
		s.Error = &workflow.ErrorInfo{Code: code, Node: id, Message: message}
	}
	s.Events = append(s.Events, fmt.Sprintf("failed %s: %s", id, message))
}

func (r *Run) settleAttempt(ctx context.Context, a *TaskAttempt, g *dispatchbudget.Guard, ledgerErr error, stopping bool) error {
	var err error
	s := &r.Record
	task := r.DAG.Tasks[a.Task]
	req := s.Requests[a.Task]
	idx := s.treeFor(a)
	if idx >= 0 {
		req.Workspace = s.Trees[idx].Spec.WorktreePath
	}
	if !task.Dispatch() || a.Binding == "" || a.Step == "" || a.ID < 1 || a.ID > len(s.Attempts) || &s.Attempts[a.ID-1] != a || req.TaskID != a.Task || req.ExecutorSelection.Builder != a.Executor || a.Version != 0 || a.Publication != "" {
		return errors.New("inconsistent attempt identity")
	}
	if err = r.Tasks.RequireNoResidualProcesses(req.RunID); err != nil {
		return err
	}
	if ledgerErr != nil {
		return ledgerErr
	}
	if a.Disposition == "allocating" || a.Disposition == "intent" && g != nil && a.Charge == "" {
		if a.Charge != "" || a.Prepared != nil || !a.Finished.IsZero() {
			return errors.New("contradictory pre-dispatch evidence")
		}
		if g != nil {
			if err = g.UnboundStep(a.Step); err != nil {
				return err
			}
		}
		if err = r.Tasks.CheckAllocation(req, a.ID, a.Step, a.Session); err != nil {
			return err
		}
		if a.Disposition == "intent" {
			if _, _, err = r.Tasks.InspectAttempt(req, a.ID, a.Step, a.Session); err != nil {
				return err
			}
			// The original repair request is still pending. Its allocation must
			// not charge the same round again before a worker has even started.
			used := s.Used[a.Task]
			switch a.Mode {
			case "review_repair":
				used.Review--
			case "verify_repair":
				used.Verify--
			}
			s.Used[a.Task] = used
		}
		a.Blocked, a.Disposition, a.Finished = true, "not_started", time.Now().UTC()
		return nil
	}
	if a.Disposition != "intent" && a.Disposition != "halt" {
		return errors.New("unknown attempt disposition")
	}
	if a.Error == "" {
		a.Error = "unpublished_attempt"
	}
	rec := r.recoveryRecord(a)
	if s.InFlight != "" {
		return errors.New("unconfirmed operation " + s.InFlight)
	}
	if err = r.Tasks.CheckTaskResources(req); err != nil {
		return err
	}
	receipt, digest, err := r.Tasks.InspectAttempt(req, a.ID, a.Step, a.Session)
	if err != nil {
		return err
	}
	if rec.ReceiptDigest != "" && (rec.ReceiptDigest != digest || rec.Base != a.Base || rec.Task != a.Task || rec.Graph != s.Revision || rec.Applied) {
		return errors.New("recovery intent or receipt changed")
	}
	rec.Receipt, rec.ReceiptDigest = receipt, digest
	loop := !stopping && receipt == "failure" && a.Error == "tool_loop"
	if task.Plain() {
		rec.Workspace = task.Workspace
		if rec.Workspace == "" {
			rec.Workspace = "private"
		}
		a.Resolution = "unavailable"
		if loop {
			r.pauseToolLoop(a, "no managed baseline; inspect files and external effects before replanning")
			return nil
		}
		return errors.New("no managed baseline; external effects unconfirmed")
	}
	if idx < 0 || s.Trees[idx].Head != a.Base || a.GitGuard == "" {
		return errors.New("missing exclusive attempt baseline")
	}
	tree := &s.Trees[idx]
	root, rootErr := filepath.EvalSymlinks(r.Dir)
	if rootErr != nil || tree.Spec.RunDir != filepath.Join(root, "trees", a.Tree) || !s.exclusiveTree(idx) {
		return errors.New("ambiguous worktree ownership")
	}
	rec.Stage = "baseline"
	if rec.Pin == nil {
		if a.Prepared == nil {
			if err = workspace.VerifyCheckpointRefs(ctx, tree.Spec, tree.Refs); err != nil {
				return err
			}
			current, e := workspace.CaptureAttemptState(ctx, tree.Spec, a.Base)
			if e != nil || current.Evidence() != a.GitGuard {
				return errors.New("the Git identity, history or protected refs changed since launch")
			}
			scene, edits, e := workspace.InspectEdits(ctx, tree.Spec, a.Base)
			if e != nil {
				return e
			}
			if len(edits) > 0 {
				rec.Stage = "preserve"
				a.Prepared, err = workspace.PrepareRecovery(ctx, tree.Spec, a.Base, fmt.Sprintf("cp-%03d", len(tree.Refs)+1), scene)
				if err != nil {
					return err
				}
			}
		}
		if a.Prepared != nil {
			rec.Stage, rec.Decision = "restore", "rollback"
			rec.Pin, rec.Digest = &a.Prepared.Pin, a.Prepared.Digest
			if err = r.persist(false); err != nil {
				return err
			}
		}
	}
	if rec.Pin != nil {
		rec.Stage = "restore"
		if a.Prepared == nil || *rec.Pin != a.Prepared.Pin || rec.Digest != a.Prepared.Digest {
			return errors.New("inconsistent checkpoint intent")
		}
		if err = workspace.ApplyRecovery(ctx, tree.Spec, a.Base, a.GitGuard, tree.Refs, *a.Prepared); err != nil {
			return err
		}
		tree.Refs = append(tree.Refs, *rec.Pin)
		a.Prepared = nil
		a.Resolution = "restored"
	} else {
		if err = workspace.VerifyExclusiveState(ctx, tree.Spec, a.Base, true); err != nil {
			return err
		}
		a.Resolution = "verified"
	}
	rec.Applied, rec.Stage = true, a.Resolution
	a.Finished = finishTime(a.Finished)
	if loop {
		r.pauseToolLoop(a, "baseline "+a.Resolution+"; inspect preserved work and external effects before replanning")
		return nil
	}
	delete(s.Sessions, a.Task)
	delete(s.Continued, a.Task)
	r.invalidateAfterFailure(a.Task)
	// Recheck the actual failure code as well as the recorded category.
	// Older receipts classified idle timeouts as transient.
	if stopping || !a.ReplaySafe || (a.Fault != workflow.FaultProtocol && a.Fault != workflow.FaultEnvTransient) ||
		workflow.ClassifyBuilderFault(a.Error, true) != a.Fault || receipt != "failure" {
		return fmt.Errorf("%s; baseline %s, external effects unconfirmed", a.Error, a.Resolution)
	}
	if a.Session == workflow.SessionActionContinue && (task.RequireResume || requiredSessionImport(task) != nil) {
		return errors.New("required session cannot be continued after recovery")
	}
	if !s.Deadline.IsZero() && !time.Now().Before(s.Deadline) {
		return context.DeadlineExceeded
	}
	used, limit := s.Used[a.Task], s.Plan.Budgets.PerTask
	if a.Fault == workflow.FaultProtocol {
		used.Protocol++
	} else {
		used.Env++
	}
	if used.Env > min(limit.Env, 1) || used.Protocol > min(limit.Protocol, 1) || s.slotsUsed() >= s.Plan.Budgets.Run.MaxAttempts || s.Status == workflow.StatusMaxStepsExceeded {
		a.Disposition = "exhausted"
		r.exhausted(a.Task + " exhausted retries: " + a.Error)
		return nil
	}
	if g != nil {
		snap, e := g.Snapshot()
		if e != nil {
			return e
		}
		per := snap.EffectivePerExec[a.Executor]
		if snap.EffectiveMaxTurns > 0 && snap.TotalConsumed >= snap.EffectiveMaxTurns || per > 0 && snap.ConsumedByExecutor[a.Executor] >= per {
			a.Disposition = "exhausted"
			r.exhausted("dispatch budget exhausted before retry")
			s.Error = &workflow.ErrorInfo{Code: "request_budget_exhausted", Node: a.Task, Message: "dispatch budget exhausted before retry"}
			return nil
		}
	}
	request := s.Pending[a.Task]
	if request.Mode == "" {
		request.Mode = workflow.ExecutionModeBuild
	}
	request.RetryOf, request.Retry = a.ID, "Previous attempt failed: "+a.Error
	s.Pending[a.Task], s.Used[a.Task] = request, used
	a.Disposition = "retry"
	return nil
}

func (r *Run) pauseToolLoop(a *TaskAttempt, detail string) {
	s := &r.Record
	a.Disposition, a.Finished = "paused", finishTime(a.Finished)
	delete(s.Sessions, a.Task)
	delete(s.Continued, a.Task)
	delete(s.Pending, a.Task)
	r.invalidateAfterFailure(a.Task)
	if n := s.Nodes[a.Task]; n != nil {
		n.State, n.Wait = "waiting", "tool_loop"
	}
	r.Pause("tool_loop", a.Task, "repeating failed tool operations without progress; "+detail, a.Base)
}

func (r *Run) recoveryRecord(a *TaskAttempt) *RecoveryRecord {
	s := &r.Record
	for i := range s.Recoveries {
		if s.Recoveries[i].Attempt == a.ID {
			return &s.Recoveries[i]
		}
	}
	rec := RecoveryRecord{At: time.Now().UTC(), Decision: "verify", Stage: "evidence", External: "unknown"}
	if a.ReplaySafe {
		rec.External = "replay_safe"
	}
	rec.Graph, rec.Attempt, rec.Task, rec.Base = s.Revision, a.ID, a.Task, a.Base
	rec.Error, rec.Workspace = a.Error, "worktree"
	s.Recoveries = append(s.Recoveries, rec)
	return &s.Recoveries[len(s.Recoveries)-1]
}

func (r *Run) invalidateAfterFailure(id string) {
	s := &r.Record
	s.Delivery = nil
	for _, task := range s.Plan.Tasks {
		dep := task.ID
		if dep != id && !r.DAG.Ancestors[dep][id] {
			continue
		}
		if !slices.Contains(s.Invalidated, dep) {
			s.Invalidated = append(s.Invalidated, dep)
		}
		if dep == id {
			continue
		}
		if task.Role == "verifier" {
			for i := range s.Checks {
				if s.Checks[i].Task == dep && s.Checks[i].Graph == s.Revision {
					s.Checks[i].Revoked = true
				}
			}
		}
		if task.Role == "reviewer" || task.Role == "verifier" || s.Results[dep].PendingRevalidation {
			r.RevokePendingRetention(dep, "upstream_recovery")
			delete(s.Results, dep)
			delete(s.CheckCoverage, dep)
		}
		if n := s.Nodes[dep]; n != nil {
			n.State, n.Wait = "waiting", "upstream_recovery"
		}
	}
}
