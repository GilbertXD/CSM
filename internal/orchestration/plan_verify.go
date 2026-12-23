package orchestration

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/internal/roleadapter"
	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

type Coverage struct {
	Commit   string `json:"commit"`
	Complete bool   `json:"complete"`
	Passed   bool   `json:"passed"`
}

type checkGuard struct {
	tree   TaskTree
	before workspace.VerificationSnapshot
}

func (g *checkGuard) BeforeVerify(ctx context.Context, cp *workflow.CodeCheckpoint) error {
	if cp.CommitSHA != g.tree.Head {
		return errors.New("verification checkpoint mismatch")
	}
	if err := workspace.VerifyCheckpointRefs(ctx, g.tree.Spec, g.tree.Refs); err != nil {
		return err
	}
	snapshot, err := workspace.CaptureVerificationState(ctx, g.tree.Spec, g.tree.Head)
	g.before = snapshot
	return err
}
func (g *checkGuard) AfterVerify(ctx context.Context) error {
	if err := g.before.VerifyUnchanged(ctx, g.tree.Spec, g.tree.Head); err != nil {
		return &worktreeVerificationError{"verification_worktree_mutated", err}
	}
	return workspace.VerifyCheckpointRefs(ctx, g.tree.Spec, g.tree.Refs)
}

func (r *Run) Priority(t workflow.PlanTask, previous map[string]CheckRecord, changed []string, full string, revalidate ...map[string]string) map[string]string {
	reasons := map[string]string{}
	var reval map[string]string
	if len(revalidate) > 0 {
		reval = revalidate[0]
	}
	for _, id := range t.Checks {
		c := r.DAG.Checks[id]
		switch {
		case previous[id].Passed == nil || !*previous[id].Passed:
			reasons[id] = "failed_or_unverified"
		case reval[id] != "":
			reasons[id] = reval[id]
		case c.AlwaysRun:
			reasons[id] = "always_run"
		}
		if len(c.Paths) == 0 && len(c.Depends) == 0 && full == "" {
			full = "incomplete_scope"
		}
	}
	if len(reval) > 0 {
		var queue []string
		for _, id := range r.DAG.CheckOrder {
			if reval[id] != "" {
				queue = append(queue, id)
			}
		}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, dep := range r.DAG.Checks[cur].Depends {
				if reasons[dep] == "" {
					reasons[dep] = "revalidate_dep:" + cur
					queue = append(queue, dep)
				}
			}
		}
	}
	for _, path := range changed {
		if matchesPath(path, r.Record.Plan.Verification.GlobalPaths) {
			full = "global_path"
			break
		}
		found := false
		for _, id := range t.Checks {
			if matchesPath(path, r.DAG.Checks[id].Paths) {
				reasons[id] = "changed_path"
				found = true
			}
		}
		if !found {
			full = "unmapped_path"
			break
		}
	}
	for _, id := range r.DAG.CheckOrder {
		if !slices.Contains(t.Checks, id) {
			continue
		}
		if full != "" {
			reasons[id] = full
			continue
		}
		for _, dep := range r.DAG.Checks[id].Depends {
			if reasons[dep] != "" && reasons[id] == "" {
				reasons[id] = "depends_on:" + dep
			}
		}
	}
	return reasons
}

func (r *Run) verify(ctx context.Context, t workflow.PlanTask, input TaskResult, key string) (bool, error) {
	s := &r.Record
	if err := verifier.CheckInputs(s.Config.Commands); err != nil {
		return false, err
	}
	tree := s.Trees[input.Source]
	if err := r.Confirm(ctx, input); err != nil {
		return false, err
	}
	previous := map[string]CheckRecord{}
	var last string
	for _, c := range s.Checks {
		if (c.Graph == s.Revision || s.Replans > 0 && c.Graph == s.Revision-1 && s.Archives[c.Graph-1].Reason == "replan") && c.Task == t.ID && c.Reason != "omitted_by_scope" {
			if c.Revoked {
				delete(previous, c.ID)
				continue
			}
			previous[c.ID] = c
			last = c.Commit
		}
	}
	full := "first_run"
	var changed []string
	if last != "" {
		paths, err := workspace.ChangedPaths(ctx, tree.Spec, last, tree.Head)
		if err != nil {
			full = "diff_unavailable"
		} else {
			full = ""
			changed = paths
		}
	}
	priorReports := map[string]workflow.VerificationReport{}
	for id, c := range previous {
		if c.Report != nil {
			report, err := r.Store.LoadVerificationReport(s.ID, *c.Report)
			if err != nil {
				return false, err
			}
			priorReports[id] = report
		}
	}
	var pendingCandidates []string
	revalidateChecks := map[string]string{}
	for _, task := range s.Plan.Tasks {
		if task.Role != "builder" || len(task.RevalidateWith) == 0 {
			continue
		}
		if r.DAG.RevalidateSource[task.ID] != r.DAG.Source[t.ID] {
			continue
		}
		if bRes, ok := s.Results[task.ID]; ok && bRes.PendingRevalidation {
			pendingCandidates = append(pendingCandidates, task.ID)
			for _, cid := range task.RevalidateWith {
				if slices.Contains(t.Checks, cid) {
					revalidateChecks[cid] = "revalidate:" + task.ID
				}
			}
		}
	}
	reasons := r.Priority(t, previous, changed, full, revalidateChecks)
	commands := map[string]workflow.VerifyCommandSpec{}
	for _, cmd := range s.Config.Commands {
		commands[cmd.ID] = cmd
	}
	res := TaskResult{Source: input.Source, Commit: tree.Head, Key: key}
	checkStart := len(s.Checks)
	failed := map[string][]string{}
	changedChecks := map[string]bool{}
	var ambiguous bool
	var hold string
	for _, phase := range []bool{true, false} {
		omit := len(failed) > 0 || ambiguous || hold != ""
		for _, id := range r.DAG.CheckOrder {
			if !slices.Contains(t.Checks, id) || (reasons[id] != "") != phase {
				continue
			}
			record := CheckRecord{Graph: s.Revision, Task: t.ID, ID: id, Commit: tree.Head, Reason: reasons[id]}
			if omit {
				record.Reason = "omitted_by_scope"
				s.Checks = append(s.Checks, record)
				continue
			}
			if !phase {
				record.Reason = "complete_coverage"
			}
			cmd := commands[id]
			_, digest, err := verifier.MergeCommands([]workflow.VerifyCommandSpec{cmd}, nil)
			if err != nil {
				return false, err
			}
			prior := previous[id]
			priorReport, hasPriorReport := priorReports[id]
			depsChanged := slices.ContainsFunc(r.DAG.Checks[id].Depends, func(dep string) bool { return changedChecks[dep] })
			if prior.Commit == tree.Head && prior.Report != nil && hasPriorReport && priorReport.Passed && priorReport.GitCommitBound && priorReport.VerifiedCommit == tree.Head && priorReport.Integrity.AfterChecked && prior.Report.CommandSetSHA256 == digest && prior.Passed != nil && *prior.Passed && !depsChanged && prior.Scope == Fingerprint(r.DAG.Checks[id]) {

				res.Reports = append(res.Reports, *prior.Report)
				s.Events = append(s.Events, "reuse check "+id+" "+tree.Head)
				continue
			}
			changedChecks[id] = true
			record.Scope = Fingerprint(r.DAG.Checks[id])
			s.InFlight = "verify " + t.ID + " " + id
			if err = r.Save(); err != nil {
				return false, err
			}
			cfg := s.Config
			cfg.Commands = []workflow.VerifyCommandSpec{cmd}
			adapter := roleadapter.VerifierCommandAdapter{Config: cfg, Workspace: tree.Spec.WorktreePath, Worktree: &checkGuard{tree: tree},
				Allocate: func() (string, string, error) { return r.Store.ReservePlanReport(s.ID, len(s.Checks)+1) },
				Commit: func(report workflow.VerificationReport) (workflow.VerificationReportRef, error) {
					ref, err := r.Store.SavePlanReport(s.ID, report)
					if err == nil {
						record.Report = &ref
						record.Passed = &report.Passed
					}
					return ref, err
				}}
			cp := workflow.CodeCheckpoint{CommitSHA: tree.Head, ID: tree.Active[len(tree.Active)-1], PlanVersion: s.Revision}
			out, err := adapter.Verify(ctx, workflow.VerifierInput{TaskID: t.ID, Plan: workflow.Plan{Version: s.Revision}, CodeCheckpoint: &cp})
			if err == nil && !out.Passed && out.Report != nil {
				diagnosis := verifier.Diagnose(*out.Report)
				record.Category, record.FailureKey = diagnosis.Category, diagnosis.Fingerprint
				record.Action = "pause"
				targets := r.DAG.Checks[id].Targets
				switch {
				case !diagnosis.Repairable:
					hold = id + ": " + diagnosis.Category
				case r.VerifyOnly:
					hold = id + ": verification-only check failed"
				case len(targets) == 1:
					owner := targets[0]
					previousFailure := prior.Passed != nil && !*prior.Passed && prior.Graph == s.Revision && prior.Scope == record.Scope && prior.Report != nil && prior.Report.CommandSetSHA256 == digest
					if previousFailure && (prior.Commit == tree.Head || prior.FailureKey == record.FailureKey) {
						hold = id + ": repeated failure without progress"
					} else if noChangeRepair(s, owner) {
						hold = id + ": repair produced no changes"
					} else {
						record.Action = "repair"
					}
				}
			}
			s.Checks = append(s.Checks, record)
			s.InFlight = ""
			if err != nil {
				return false, err
			}
			if err = r.Save(); err != nil {
				return false, err
			}
			res.Reports = append(res.Reports, *record.Report)
			if !out.Passed {
				targets := r.DAG.Checks[id].Targets
				if len(targets) != 1 {
					ambiguous = true
					continue
				}
				target := targets[0]
				failed[target] = append(failed[target], fmt.Sprintf("Check %s failed on %s (%s, report SHA-256 %s). %s", id, tree.Head, record.Report.VerifyID, record.Report.ReportSHA256, out.Feedback))
			}
		}
	}
	if s.CheckCoverage == nil {
		s.CheckCoverage = map[string]Coverage{}
	}
	s.CheckCoverage[t.ID] = Coverage{Commit: tree.Head, Complete: len(res.Reports) == len(t.Checks), Passed: !ambiguous && len(failed) == 0 && len(res.Reports) == len(t.Checks)}
	if ambiguous || len(failed) > 0 {
		res.Verdict = "failed"
		s.publish(t.ID, res)
		delete(s.Results, t.ID)
	}
	if hold != "" || ambiguous {
		// A verifier can cover several targets. Never queue a partial repair pass
		// when any check requires host intervention.
		for i := len(s.Checks) - 1; i >= checkStart; i-- {
			c := &s.Checks[i]
			if c.Action == "repair" {
				c.Action = "pause"
			}
		}
	}
	if hold != "" {
		r.Pause("verification_blocked", t.ID, hold+"; inspect verification evidence before rechecking or revising", tree.Head)
		return false, r.Save()
	}
	if ambiguous {
		for _, cand := range pendingCandidates {
			r.markFailedCandidate(cand, "verify_failed_ambiguous", tree.Head, res.Reports, "failed_revalidation")
		}
		r.Pause("plan_required", t.ID, "check failure with no unique owner; inspect verification reports", tree.Head)
		return false, r.Save()
	}
	if len(failed) > 0 {
		for _, cand := range pendingCandidates {
			if _, owned := failed[cand]; owned {
				r.markFailedCandidate(cand, "verify_failed_unique_owner", tree.Head, res.Reports, "failed_revalidation")
			} else {
				r.markFailedCandidate(cand, "upstream_verify_failed", tree.Head, res.Reports, "revoked")
			}
		}
		for target, feedback := range failed {
			s.Consecutive[target]++
			s.Pending[target] = TaskRequest{Mode: workflow.ExecutionModeVerifyRework, Feedback: strings.Join(feedback, "\n")}
		}
		delete(s.Results, t.ID)
		return true, r.Save()
	}
	if len(res.Reports) != len(t.Checks) {
		return false, errors.New("incomplete check coverage")
	}
	for id := range r.DAG.Ancestors[t.ID] {
		if r.DAG.Tasks[id].Role == "builder" {
			s.Consecutive[id] = 0
		}
	}
	res.Verdict = "passed"
	s.Results[t.ID] = res
	if err := r.recordVerifiedOrigins(ctx, t, tree.Head, res.Reports); err != nil {
		return false, err
	}
	return false, r.Save()
}

func (r *Run) deliver(ctx context.Context) error {
	if err := verifier.CheckInputs(r.Record.Config.Commands); err != nil {
		return err
	}
	s := &r.Record
	if r.DAG.Final == "" {
		for _, id := range r.DAG.Ends {
			res, ok := s.Results[id]
			if !ok || res.Version < 1 {
				return fmt.Errorf("missing terminal result %s", id)
			}
			if err := r.Confirm(ctx, res); err != nil {
				return err
			}
		}
		if s.Hold || s.DeliveryMode == "engineering" {
			r.Pause("graph_complete", "", "select next graph or finish", "")
			return nil
		}
		s.Status = workflow.StatusCompleted
		return nil
	}
	if err := r.verifyApproval(ctx, false); err != nil {
		return err
	}
	final := s.Results[r.DAG.Final]
	tree := s.Trees[final.Source]
	stat, err := workspace.DiffStatBetween(ctx, tree.Spec, s.Base, final.Commit)
	if err != nil {
		return err
	}
	s.Delivery = &workflow.DeliverySummary{
		FinalCommit: final.Commit, VerifiedCommit: final.Commit, GitCommitBound: true,
		Branch: tree.Spec.Branch, CodeVerified: true, WorktreeClean: true, DiffStat: workflow.DiffStat(stat),
		VerificationMode: workflow.RoleModeCommand, VerificationNote: "Per-check evidence is in results.",
		MainRepoDirtyAtStart: s.Dirty, MainRepoDirtyCount: s.DirtyCount, Limitations: s.Limits,
	}
	if s.Hold {
		r.Pause("graph_complete", r.DAG.Final, "confirm verified delivery or continue", final.Commit)
		return nil
	}
	s.Status = workflow.StatusCompleted
	return nil
}

// VerifyTreeOwners reconstructs each tree's ID from the Run and creator,
// including prior generations retained across replans or cleanup.
func (r *Run) VerifyTreeOwners() error {
	root, err := filepath.EvalSymlinks(r.Dir)
	if err != nil {
		return err
	}
	generations := make(map[string]int)
	for _, tree := range r.Record.Trees {
		id := r.BranchID(tree.Task, generations[tree.Task])
		generations[tree.Task]++
		if tree.Spec.RunID != id || tree.Spec.RepoRoot != r.Record.Repo || tree.Spec.RunDir != filepath.Join(root, "trees", id) {
			return errors.New("unexpected delivery worktree ownership")
		}
	}
	return nil
}

// VerifyLanding checks persisted approvals and reports without changing the
// Run or invoking executors. Explicitly cleaned checkouts can still be proved
// by their recorded heads and private refs. Resume always requires live trees.
func (r *Run) VerifyLanding(ctx context.Context) error {
	s := &r.Record
	if s.Status != workflow.StatusCompleted || s.Interrupt != nil || len(s.Waiting) != 0 || s.InFlight != "" || s.Unresolved() != nil ||
		r.DAG.Final == "" || s.Delivery == nil {
		return errors.New("landing requires a completed, verified Git delivery")
	}
	if err := r.VerifyTreeOwners(); err != nil {
		return err
	}
	final, d := s.Results[r.DAG.Final], s.Delivery
	if final.Source < 0 || final.Source >= len(s.Trees) || !d.GitCommitBound ||
		!d.WorktreeClean || !d.CodeVerified || d.FinalCommit != final.Commit ||
		d.VerifiedCommit != final.Commit || s.Trees[final.Source].Spec.Branch != d.Branch {
		return errors.New("delivery does not match the verified Git result")
	}
	if err := verifier.CheckInputs(s.Config.Commands); err != nil {
		return err
	}
	return r.verifyApproval(ctx, true)
}

func (r *Run) verifyApproval(ctx context.Context, allowCleaned bool) error {
	s := &r.Record
	final := s.Results[r.DAG.Final]
	if final.Approval == "" || len(final.Reports) == 0 {
		return errors.New("final approval or verification missing")
	}
	for _, task := range s.Plan.Tasks {
		res := s.Results[task.ID]
		active := true
		if allowCleaned && res.Source >= 0 && res.Source < len(s.Trees) && s.Trees[res.Source].Cleaned {
			if s.Trees[res.Source].Head != res.Commit {
				return errors.New("stale task checkpoint")
			}
			active = false
		}
		if err := r.confirmResult(ctx, res, active); err != nil {
			return err
		}
		if res.PendingRevalidation {
			return fmt.Errorf("cannot deliver unvalidated candidate %s", task.ID)
		}
		if res.RetentionID > 0 {
			rec := r.findRetention(res.RetentionID)
			if rec == nil || rec.Disposition != "confirmed" || rec.VerifiedCommit == "" {
				return fmt.Errorf("candidate retention %d for %s is not confirmed", res.RetentionID, task.ID)
			}
			covered, err := r.ReportsCoverChecks(ctx, rec.Reports, task.RevalidateWith, rec.VerifiedCommit)
			if err != nil {
				return err
			}
			if !covered {
				return fmt.Errorf("missing verified revalidation reports for candidate %s", task.ID)
			}
			tree := s.Trees[final.Source]
			if allowCleaned && tree.Cleaned {
				tree.Spec.WorktreePath = tree.Spec.RepoRoot
			}
			isAnc, err := workspace.IsAncestor(ctx, tree.Spec, res.Commit, final.Commit)
			if err != nil {
				return err
			}
			if !isAnc {
				return fmt.Errorf("confirmed candidate %s is not an ancestor of final commit", task.ID)
			}
		}
		if task.Role == "reviewer" && res.Approval == "" {
			return errors.New("missing task review")
		}
		if task.Role != "verifier" {
			continue
		}
		if len(res.Reports) != len(task.Checks) {
			return errors.New("incomplete task verification")
		}
		for _, id := range task.Checks {
			found := false
			for _, cmd := range s.Config.Commands {
				if cmd.ID != id {
					continue
				}
				_, digest, err := verifier.MergeCommands([]workflow.VerifyCommandSpec{cmd}, nil)
				if err != nil {
					return err
				}
				found = slices.ContainsFunc(res.Reports, func(ref workflow.VerificationReportRef) bool {
					return ref.CommandSetSHA256 == digest && ref.VerifiedCommit == res.Commit
				})
			}
			if !found {
				return fmt.Errorf("missing bound report for %s", id)
			}
		}
	}
	return nil
}

type worktreeVerificationError struct {
	code string
	err  error
}

func (e *worktreeVerificationError) Error() string     { return e.err.Error() }
func (e *worktreeVerificationError) ErrorCode() string { return e.code }
func (e *worktreeVerificationError) Unwrap() error     { return e.err }

func (r *Run) VerifyDelivery(ctx context.Context) error {
	s := &r.Record
	if r.DAG.Final == "" || s.Delivery == nil || s.Results[r.DAG.Final].Commit != s.Delivery.FinalCommit {
		return errors.New("no approved target")
	}
	s.Hold = false
	err := r.deliver(ctx)
	s.Hold = true
	return err
}

func noChangeRepair(s *PlanState, owner string) bool {
	for i := len(s.Attempts) - 1; i >= 0; i-- {
		a := s.Attempts[i]
		if a.Revision == s.Revision && a.Task == owner && !a.Blocked {
			return a.Mode == "verify_repair" && a.Commit != "" && a.Commit == a.Base
		}
	}
	return false
}
