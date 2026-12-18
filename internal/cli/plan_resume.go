package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/GilbertXD/CSM/internal/storage"
	"io"
	"os"

	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/roleadapter"

	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

func (r *planRun) evidence(ctx context.Context, cmd string, f *flag.FlagSet, out, stderr io.Writer) int {
	s := &r.Record
	if cmd == "runs verification" {
		var reports []workflow.VerificationReport
		for _, c := range s.Checks {
			if c.Report == nil {
				continue
			}
			report, err := r.Store.LoadVerificationReport(s.ID, *c.Report)
			if err != nil {
				return commandError(out, stderr, "verification_integrity_error", err.Error())
			}
			reports = append(reports, report)
		}
		return reportJSON(out, stderr, map[string]any{"reports": reports, "checks": s.Checks})
	}
	res, ok := s.Results[r.DAG.Final]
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
	s := &r.Record
	if !slices.Contains([]string{"resume", "runs cleanup", "runs recover"}, cmd) {
		return false, nil
	}
	for _, req := range s.AllRequests() {
		if err := r.Tasks.RequireNoResidualProcesses(req.RunID); err != nil {
			return false, err
		}
	}
	if cmd == "runs cleanup" {
		return false, r.Cleanup(ctx, flagValue[bool](f, "discard-dirty"))
	}
	if cmd == "runs recover" {
		if s.Status != workflow.StatusRunning {
			return false, errors.New("not an abandoned run")
		}
		if flagValue[bool](f, "abort") {
			s.Status = workflow.StatusAborted
			s.CrashAborted = true
			return false, r.Save()
		}
		if !flagValue[bool](f, "to-pause") {
			return false, nil
		}
		return false, r.RecoverToPause(ctx)
	}
	pause := s.Interrupt
	if pause == nil || pause.ID != flagValue[string](f, "interrupt-id") || s.Status != workflow.StatusInterrupted && s.Status != workflow.StatusPausedLimit {
		return false, executorVersionError{"invalid_resume", "no matching plan interrupt"}
	}
	if flagWasSet(f, "confirm-transport-from") {
		return false, executorVersionError{"invalid_arguments", "use matching legacy CLI for schema 12"}
	}
	if flagWasSet(f, "plan-json") || flagWasSet(f, "review-json") || flagWasSet(f, "review-file") {
		return false, executorVersionError{"invalid_arguments", "use --plan-file with a full graph or --decision and --summary"}
	}
	if err := onlyFlags(f, "graph", "run-id", "state-dir", "plugins-dir", "interrupt-id", "decision", "target", "challenge-file", "summary", "feedback", "rollback-to", "plan-file", "verify-spec", "config", "instances-dir", "resources-dir", "abort", "reason", "timeout", "resume-build", "max-live-turns", "executor-max-turns", "budget-ledger"); err != nil {
		return false, err
	}
	if flagWasSet(f, "graph") && flagValue[int](f, "graph") != s.Revision {
		return false, errors.New("stale graph")
	}
	if flagValue[bool](f, "abort") {
		if err := onlyFlags(f, "run-id", "state-dir", "plugins-dir", "interrupt-id", "reason", "abort"); err != nil {
			return false, err
		}
		s.Status = workflow.StatusAborted
		s.Interrupt = nil
		s.Events = append(s.Events, "abort "+flagValue[string](f, "reason"))
		return false, r.Save()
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
	if pause.Kind == "paused_limit" && decision != "stop" && !flagValue[bool](f, "resume-build") {
		return false, errors.New("a provider limit requires --resume-build or --abort")
	}
	if pause.Kind == "uncertain_effects" {
		return false, errors.New("unconfirmed side effects block replay; inspect and abort")
	}
	if decision == "stop" || decision == "finish" || decision == "next" {
		if !flagWasSet(f, "graph") || flagWasSet(f, "resume-build") || target != "" || rollback != "" || flagWasSet(f, "challenge-file") {
			return false, errors.New("graph action requires --graph and current interrupt")
		}
		if decision == "stop" {
			if pause.Kind == "graph_complete" || pause.Kind == "graph_stopped" || s.InFlight != "" {
				return false, errors.New("no stoppable graph")
			}
			r.Pause("graph_stopped", "", summary, "")
			return false, r.Save()
		}
		if pause.Kind != "graph_complete" && pause.Kind != "graph_stopped" {
			return false, errors.New("stop or complete the current graph first")
		}
		if decision == "finish" {
			if pause.Kind != "graph_complete" || s.DeliveryMode == "engineering" && s.Delivery == nil {
				return false, errors.New("delivery requirement unsatisfied")
			}
			if s.Delivery != nil && pause.Commit != s.Delivery.FinalCommit {
				return false, errors.New("stale delivery")
			}
			if s.Delivery != nil {
				if err := r.VerifyDelivery(ctx); err != nil {
					return false, err
				}
			}
			for _, id := range r.DAG.Ends {
				if err := r.Confirm(ctx, s.Results[id]); err != nil {
					return false, err
				}
			}
			s.Status = workflow.StatusCompleted
			s.Interrupt = nil
			return false, r.Save()
		}
		if err := r.next(ctx, f); err != nil {
			return false, err
		}
		s.Interrupt = nil
		return true, nil
	}
	if pause.Kind == "graph_complete" || pause.Kind == "graph_stopped" {
		return false, errors.New("expected next, finish or abort")
	}
	if flagWasSet(f, "challenge-file") {
		if decision != "" || flagValue[bool](f, "resume-build") || target == "" || r.DAG.Tasks[target].Role != "builder" || target != pause.Task && !r.DAG.Ancestors[pause.Task][target] {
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
		if err = r.Confirm(ctx, res); err != nil {
			return false, err
		}
		r.Challenge(c, res.Commit)
		return false, r.Save()
	}
	if decision != "replan" && (flagWasSet(f, "plan-file") || flagWasSet(f, "verify-spec") || flagWasSet(f, "config") || flagWasSet(f, "instances-dir")) {
		return false, errors.New("a replacement plan requires replan")
	}
	if decision != "revise" && (target != "" || rollback != "") {
		return false, errors.New("target and rollback require revise")
	}
	if decision == "revise" || decision == "replan" {
		for id, req := range s.Requests {
			if decision == "revise" && id != target {
				continue
			}
			if err := r.verifyBuilderVersion(ctx, req); err != nil {
				return false, err
			}
		}
	}
	if flagValue[bool](f, "resume-build") {
		if pause.Kind == "task_ready" || pause.Kind == "paused_limit" {
			for _, req := range s.Requests {
				if err := r.Tasks.CheckTaskResources(req); err != nil {
					return false, executorVersionError{"invalid_run_state", err.Error()}
				}
				if err := r.verifyBuilderVersion(ctx, req); err != nil {
					return false, err
				}
				if err := r.verifyBuilderEnvironment(ctx, req); err != nil {
					return false, err
				}
				if req.WorkspaceMode == workflow.WorkspaceModeDirect && r.DAG.Tasks[req.TaskID].Workspace == "direct" {
					reg, e := r.selectedRegistration(req.ExecutorSelection.Builder)
					if e != nil {
						return false, e
					}
					dir, e := r.Tasks.RunDir(req.RunID)
					if e != nil {
						return false, e
					}
					meta := storage.RunMetadata{NextStepSeq: len(s.Attempts) + 1, NextSessionEnvSeq: len(s.Attempts) + 1}
					if e = checkResumeBuilder(ctx, reg, req, meta, dir); e != nil {
						return false, e
					}
					path := storage.StepPaths(dir, req.ExecutorSelection, meta.NextStepSeq, fmt.Sprintf("env-%03d", meta.NextSessionEnvSeq))
					if _, e = os.Lstat(path.SessionDataDir); !os.IsNotExist(e) {
						return false, executorVersionError{"invalid_run_state", "unexpected session directory"}
					}
				}
			}
		}
		if (pause.Kind != "task_ready" && pause.Kind != "recovered" && pause.Kind != "paused_limit") || decision != "" {
			return false, errors.New("no recovered plan to resume")
		}
	} else {
		if summary == "" {
			return false, errors.New("decision requires --summary")
		}
		switch decision {
		case "replan":
			if err := r.replan(ctx, f, summary); err != nil {
				return false, err
			}
		default:
			if err := r.Decide(ctx, decision, target, summary, feedback, rollback); err != nil {
				return false, err
			}
		}
	}
	s.Events = append(s.Events, fmt.Sprintf("%s %s %s %s %s", pause.ID, decision, target, pause.Commit, summary))
	s.Interrupt = nil
	return true, nil
}

func (r *planRun) replan(ctx context.Context, f *flag.FlagSet, reason string) error {
	s := &r.Record
	if s.Interrupt.Kind == "challenge_evidence_required" {
		return errors.New("supply evidence before accepting a challenge")
	}
	if s.Replans >= s.Plan.Budgets.Run.MaxReplans {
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
		if err = verifier.PinInputs(r.Dir, cfg.Commands); err != nil {
			return err
		}
	}
	graph, err := p.Compile(cfg.Commands)
	if err != nil {
		return err
	}
	if err = r.Seal("replan"); err != nil {
		return err
	}
	s.Replans++
	for id, res := range s.Results {
		if res.PendingRevalidation || res.Key == "" || r.DAG.Tasks[id].Role == "reviewer" {
			delete(s.Results, id)
			continue
		}
		if res.Body != nil {
			body, err := r.Store.LoadResult(s.ID, *res.Body)
			if err != nil {
				return err
			}
			ref, err := r.Store.SaveResult(s.ID, s.Revision, id, 1, body)
			if err != nil {
				return err
			}
			res.Body = &ref
		}
		res.Version = 0
		s.Results[id] = res
	}
	var changed []workflow.PlanTask
	for _, t := range p.Tasks {
		old, found := r.DAG.Tasks[t.ID]
		if found && (old.Role != t.Role || old.Kind != t.Kind) {
			return fmt.Errorf("role changed for %s; choose a new ID", t.ID)
		}
		if !t.Dispatch() {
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
			r.RevokePendingRetention(id, "replan")
			delete(s.Results, id)
		}
	}
	s.Origins = map[string]builderOrigin{}
	s.FailedRetentions = map[string]bool{}

	s.Plan, s.Config, r.DAG = p, cfg, graph
	if err = r.ValidateImports(ctx); err != nil {
		return err
	}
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

		}
		for _, t := range changed {
			if err = r.resolveTask(ctx, t, f, globals, true); err != nil {
				return err
			}
			delete(s.Sessions, t.ID)
		}
	}
	if r.DAG.Tasks[s.Interrupt.Task].Role == "builder" {
		s.Pending[s.Interrupt.Task] = taskRequest{Mode: workflow.ExecutionModeReplan, Feedback: reason}
	} else {
		delete(s.Results, s.Interrupt.Task)
	}
	s.Groups = r.Waves()
	return nil
}

func (r *planRun) next(ctx context.Context, f *flag.FlagSet) error {
	s := &r.Record
	p, err := readTaskPlan(flagValue[string](f, "plan-file"))
	if err != nil {
		return err
	}
	if p.Budgets.Run != s.Plan.Budgets.Run {
		return errors.New("next graph must retain the Run budget")
	}
	cfg := workflow.VerifierConfig{}
	if flagWasSet(f, "verify-spec") {
		tree := commandTree()
		opts := tree.child("run").newFlagSet()
		if err = opts.Set("verify-spec", flagValue[string](f, "verify-spec")); err != nil {
			return err
		}
		cfg, err = readVerifierConfig(opts, workflow.RoleModeCommand)
		if err != nil {
			return err
		}
	}
	graph, err := p.Compile(cfg.Commands)
	if err != nil {
		return err
	}
	if err = r.Seal("next"); err != nil {
		return err
	}
	s.Plan, s.Config, r.DAG = p, cfg, graph
	s.Requests = map[string]workflow.RunRequest{}
	s.Results = map[string]taskResult{}
	s.Bindings = map[string]taskBinding{}
	s.Used = map[string]workflow.TaskBudget{}
	if err = r.validateWorkspaces(); err != nil {
		return err
	}
	if err = r.ValidateImports(ctx); err != nil {
		return err
	}
	globals, _, err := r.loadRuntimeConfig(f)
	if err != nil {
		return err
	}
	globals.Permissions, globals.Proxy = s.GlobalPermissions, s.Proxy
	for _, t := range p.Tasks {
		if t.Dispatch() {
			if err = r.resolveTask(ctx, t, f, globals, false); err != nil {
				return err
			}
		}
	}
	if err = r.BindContinuations(ctx); err != nil {
		return err
	}
	if err = verifier.PinInputs(r.Dir, cfg.Commands); err != nil {
		return err
	}
	s.Groups = r.Waves()
	return r.pin(ctx, f)
}
