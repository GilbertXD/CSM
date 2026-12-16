package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/roleadapter"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

func (r *planRun) evidence(ctx context.Context, cmd string, f *flag.FlagSet, out, stderr io.Writer) int {
	s := &r.state
	if cmd == "runs verification" {
		var reports []workflow.VerificationReport
		for _, c := range s.Checks {
			if c.Report == nil {
				continue
			}
			report, err := r.store.LoadVerificationReport(s.ID, *c.Report)
			if err != nil {
				return commandError(out, stderr, "verification_integrity_error", err.Error())
			}
			reports = append(reports, report)
		}
		return reportJSON(out, stderr, map[string]any{"reports": reports, "checks": s.Checks})
	}
	res, ok := s.Results[r.graph.Final]
	if !ok || flagValue[string](f, "from") != "base" || flagValue[string](f, "to") != "head" {
		return commandError(out, stderr, "invalid_diff", "requires final review and base to head")
	}
	diff, err := workspace.DiffBetween(ctx, s.Trees[res.Source].Spec, s.Base, res.Commit)
	if err != nil {
		return commandError(out, stderr, "git_error", err.Error())
	}
	return reportJSON(out, stderr, map[string]any{"from": s.Base, "to": res.Commit, "patch": diff.Patch, "diff_stat": workflow.DiffStat(diff.DiffStat)})
}

func (r *planRun) respond(ctx context.Context, cmd string, f *flag.FlagSet) (bool, error) {
	s := &r.state
	if !slices.Contains([]string{"resume", "runs cleanup", "runs recover"}, cmd) {
		return false, nil
	}
	for _, req := range s.allRequests() {
		if err := r.tasks.RequireNoResidualProcesses(req.RunID); err != nil {
			return false, err
		}
	}
	if cmd == "runs cleanup" {
		return false, r.cleanup(ctx, flagValue[bool](f, "discard-dirty"))
	}
	if cmd == "runs recover" {
		if s.Status != workflow.StatusRunning {
			return false, errors.New("not an abandoned run")
		}
		if flagValue[bool](f, "abort") {
			s.Status = workflow.StatusAborted
			return false, r.save()
		}
		if !flagValue[bool](f, "to-pause") {
			return false, nil
		}
		return false, r.recoverToPause(ctx)
	}
	pause := s.Interrupt
	if pause == nil || pause.ID != flagValue[string](f, "interrupt-id") || s.Status != workflow.StatusInterrupted && s.Status != workflow.StatusPausedLimit {
		return false, errors.New("no matching plan interrupt")
	}
	if err := onlyFlags(f, "run-id", "state-dir", "plugins-dir", "interrupt-id", "decision", "target", "challenge-file", "summary", "feedback", "rollback-to", "plan-file", "verify-spec", "config", "instances-dir", "resources-dir", "abort", "reason", "timeout", "resume-build", "max-live-turns", "executor-max-turns", "budget-ledger"); err != nil {
		return false, err
	}
	if flagValue[bool](f, "abort") {
		if err := onlyFlags(f, "run-id", "state-dir", "plugins-dir", "interrupt-id", "reason", "abort"); err != nil {
			return false, err
		}
		s.Status = workflow.StatusAborted
		s.Interrupt = nil
		s.Events = append(s.Events, "abort "+flagValue[string](f, "reason"))
		return false, r.save()
	}
	if s.Revision == 0 {
		if err := onlyFlags(f, "state-dir", "plugins-dir", "instances-dir", "resources-dir", "config", "timeout", "run-id", "interrupt-id", "plan-file", "max-live-turns", "executor-max-turns", "budget-ledger"); err != nil {
			return false, err
		}
		if err := r.selectTasks(ctx, flagValue[string](f, "plan-file"), f); err != nil {
			return false, err
		}
		if err := r.pin(ctx, f); err != nil {
			return false, err
		}
		s.Interrupt = nil
		return true, nil
	}
	decision := flagValue[string](f, "decision")
	target := flagValue[string](f, "target")
	summary := strings.TrimSpace(flagValue[string](f, "summary"))
	feedback := strings.TrimSpace(flagValue[string](f, "feedback"))
	rollback := flagValue[string](f, "rollback-to")
	if pause.Kind == "paused_limit" && !flagValue[bool](f, "resume-build") {
		return false, errors.New("a provider limit requires --resume-build or --abort")
	}
	if pause.Kind == "uncertain_effects" {
		return false, errors.New("unconfirmed side effects block replay; inspect and abort")
	}
	if flagWasSet(f, "challenge-file") {
		if decision != "" || flagValue[bool](f, "resume-build") || target == "" || r.graph.Tasks[target].Role != "builder" || target != pause.Task && !r.graph.Ancestors[pause.Task][target] {
			return false, errors.New("challenge requires only an upstream --target and --challenge-file")
		}
		data, err := os.ReadFile(flagValue[string](f, "challenge-file"))
		if err != nil {
			return false, err
		}
		c, err := roleadapter.ParseChallenge(data, target, s.Revision)
		if err != nil {
			return false, err
		}
		res, ok := s.Results[target]
		if !ok {
			return false, errors.New("missing challenged result")
		}
		if err = r.confirm(ctx, res); err != nil {
			return false, err
		}
		r.challenge(c, res.Commit)
		return false, r.save()
	}
	if decision != "replan" && (flagWasSet(f, "plan-file") || flagWasSet(f, "verify-spec") || flagWasSet(f, "config") || flagWasSet(f, "instances-dir")) {
		return false, errors.New("a replacement plan requires replan")
	}
	if decision != "revise" && (target != "" || rollback != "") {
		return false, errors.New("target and rollback require revise")
	}
	if flagValue[bool](f, "resume-build") {
		if (pause.Kind != "recovered" && pause.Kind != "paused_limit") || decision != "" {
			return false, errors.New("no recovered plan to resume")
		}
	} else {
		if summary == "" {
			return false, errors.New("decision requires --summary")
		}
		switch decision {
		case "reject":
			if pause.Kind != "plan_challenge" && pause.Kind != "challenge_evidence_required" {
				return false, errors.New("no challenge pending")
			}
			if s.Results[pause.Task].Key == "" {
				s.Pending[pause.Task] = taskRequest{Mode: workflow.ExecutionModeBuild, Feedback: "Challenge rejected: " + summary}
			}
		case "approve":
			if pause.Kind != "review_required" {
				return false, errors.New("no review pending")
			}
			res := s.Results[pause.Task]
			if res.Commit != pause.Commit || len(res.Reports) == 0 {
				return false, errors.New("stale review")
			}
			if err := r.confirm(ctx, res); err != nil {
				return false, err
			}
			for anc := range r.graph.Ancestors[pause.Task] {
				if s.Results[anc].PendingRevalidation {
					return false, fmt.Errorf("cannot approve while candidate %s is pending revalidation", anc)
				}
				if vt := r.graph.Tasks[anc]; vt.Role == "verifier" && r.graph.Source[anc] == r.graph.Source[pause.Task] {
					covered, err := r.reportsCoverChecks(ctx, s.Results[anc].Reports, vt.Checks, res.Commit)
					if err != nil {
						return false, err
					}
					if !covered {
						return false, fmt.Errorf("incomplete or unbound verification reports for %s", anc)
					}
				}
			}
			res.Approval = summary
			s.Results[pause.Task] = res
		case "revise":
			if feedback == "" || r.graph.Tasks[target].Role != "builder" || !r.graph.Ancestors[pause.Task][target] {
				return false, errors.New("revision requires --feedback and an upstream Builder --target")
			}
			res, ok := s.Results[target]
			if !ok {
				return false, errors.New("missing target result")
			}
			if err := r.confirm(ctx, res); err != nil {
				return false, err
			}
			if rollback != "" {
				if err := r.rollback(ctx, target, rollback); err != nil {
					return false, err
				}
			}
			r.revokePendingRetention(target, "explicit_revise")
			delete(s.Origins, target)
			for _, task := range s.Plan.Tasks {
				if r.graph.Ancestors[task.ID][target] && s.Results[task.ID].PendingRevalidation {
					r.revokePendingRetention(task.ID, "upstream_revise")
					delete(s.Results, task.ID)
				}
			}
			s.Pending[target] = taskRequest{Mode: workflow.ExecutionModeReviewRework, Feedback: fmt.Sprintf("Issue %s at %s. %s\nRequired: %s", pause.ID, pause.Commit, summary, feedback)}
			delete(s.Results, pause.Task)
		case "replan":
			if err := r.replan(ctx, f, summary); err != nil {
				return false, err
			}
		default:
			return false, errors.New("expected approve, revise or replan")
		}
	}
	s.Events = append(s.Events, fmt.Sprintf("%s %s %s %s %s", pause.ID, decision, target, pause.Commit, summary))
	s.Interrupt = nil
	return true, nil
}

func (r *planRun) rollback(ctx context.Context, id, to string) error {
	s := &r.state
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
	r.revokePendingRetention(id, "rollback")
	for _, task := range s.Plan.Tasks {
		if r.graph.Ancestors[task.ID][id] && s.Results[task.ID].PendingRevalidation {
			r.revokePendingRetention(task.ID, "rollback")
			delete(s.Results, task.ID)
		}
	}
	s.Events = append(s.Events, "rollback "+id+" "+to+" "+sha)
	return nil
}

func (r *planRun) replan(ctx context.Context, f *flag.FlagSet, reason string) error {
	s := &r.state
	if s.Interrupt.Kind == "challenge_evidence_required" {
		return errors.New("supply evidence before accepting a challenge")
	}
	if len(s.History) >= s.Plan.Budgets.Run.MaxReplans {
		return errors.New("replan budget exhausted")
	}
	p, err := readTaskPlan(flagValue[string](f, "plan-file"))
	if err != nil {
		return err
	}
	if p.Budgets != s.Plan.Budgets {
		return errors.New("replan cannot change reserved budgets")
	}
	cfg := s.Config
	if flagWasSet(f, "verify-spec") {
		tree := commandTree()
		opts := tree.child("run").newFlagSet()
		opts.Set("verify-spec", flagValue[string](f, "verify-spec"))
		opts.Set("verify-timeout", (time.Duration(cfg.DefaultTimeoutMs) * time.Millisecond).String())
		cfg, err = readVerifierConfig(opts, workflow.RoleModeCommand)
		if err != nil {
			return err
		}
	}
	if flagWasSet(f, "verify-spec") {
		if err = verifier.PinInputs(r.dir, cfg.Commands); err != nil {
			return err
		}
	}
	graph, err := p.Compile(cfg.Commands)
	if err != nil {
		return err
	}
	var changed []workflow.PlanTask
	for _, t := range p.Tasks {
		old, found := r.graph.Tasks[t.ID]
		if found && (old.Role != t.Role || old.Kind != t.Kind) {
			return fmt.Errorf("role changed for %s; choose a new ID", t.ID)
		}
		if t.Role != "builder" {
			continue
		}
		if fingerprint(old) == fingerprint(t) {
			continue
		}
		s.Pending[t.ID] = taskRequest{Mode: workflow.ExecutionModeReplan, Feedback: reason}
		old.Task, old.Depends, old.Inputs, old.Outputs, old.RevalidateWith = t.Task, t.Depends, t.Inputs, t.Outputs, t.RevalidateWith
		if fingerprint(old) != fingerprint(t) {
			changed = append(changed, t)
		}
	}
	for id := range s.Results {
		if _, ok := graph.Tasks[id]; !ok {
			delete(s.Results, id)
			delete(s.Pending, id)
			delete(s.Sessions, id)
			delete(s.Bindings, id)
		}
	}
	for id, res := range s.Results {
		if res.PendingRevalidation {
			r.revokePendingRetention(id, "replan")
			delete(s.Results, id)
		}
	}
	s.Origins = map[string]builderOrigin{}
	s.FailedRetentions = map[string]bool{}
	s.ConfigHistory = append(s.ConfigHistory, s.Config.Clone())
	s.History = append(s.History, s.Plan)
	s.Revision++
	s.Plan, s.Config, r.graph = p, cfg, graph
	if len(changed) > 0 {
		globals, _, err := r.loadRuntimeConfig(f)
		if err != nil {
			return err
		}
		// A replacement plan may not relax the original user ceiling or
		// switch the proxy used by the pinned execution environment.
		globals.Permissions, globals.Proxy = s.GlobalPermissions, s.Proxy
		for _, t := range changed {
			if old, ok := s.Requests[t.ID]; ok {
				s.Retired = append(s.Retired, old)
			}
			if err = r.resolveTask(ctx, t, f, globals, false); err != nil {
				return err
			}
			req := s.Requests[t.ID]
			req.RunID = newID()
			s.Requests[t.ID] = req
		}
		for _, t := range changed {
			if err = r.resolveTask(ctx, t, f, globals, true); err != nil {
				return err
			}
			delete(s.Sessions, t.ID)
		}
	}
	if r.graph.Tasks[s.Interrupt.Task].Role == "builder" {
		s.Pending[s.Interrupt.Task] = taskRequest{Mode: workflow.ExecutionModeReplan, Feedback: reason}
	} else {
		delete(s.Results, s.Interrupt.Task)
	}
	s.Groups = r.waves()
	return nil
}

func (r *planRun) cleanup(ctx context.Context, dirty bool) error {
	s := &r.state
	if s.Status == workflow.StatusInterrupted || s.Status == workflow.StatusRunning || s.Status == workflow.StatusPausedLimit {
		return errors.New("abort before cleanup")
	}
	if dirty && s.Status == workflow.StatusCompleted {
		return errors.New("cannot discard a completed worktree")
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
		if err := r.save(); err != nil {
			return err
		}
	}
	for _, req := range s.allRequests() {
		dir, err := r.tasks.RunDir(req.RunID)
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
	return r.save()
}

func (s *planState) allRequests() []workflow.RunRequest {
	reqs := slices.Clone(s.Retired)
	for _, req := range s.Requests {
		reqs = append(reqs, req)
	}
	return reqs
}
