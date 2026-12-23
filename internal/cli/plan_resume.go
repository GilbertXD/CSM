package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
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

// Hints describe the next choice, without making a review decision or
// suggesting a stale response from an archived graph.
func nextHint(s *planState, f *flag.FlagSet) string {
	if s.Status == workflow.StatusMaxStepsExceeded && s.Error != nil && s.Error.Code == "request_budget_exhausted" {
		return "run stopped at the dispatch cap and cannot resume. Inspect prior attempts and the shared ledger before starting new work"
	}
	if workflow.ValidateRunID(s.ID) != nil {
		return ""
	}
	// Include the active identity, never copy task text or authorization
	// material into an example command. Quote explicit paths for POSIX shells.
	run := " --run-id " + s.ID
	if flagWasSet(f, "state-dir") {
		run += " --state-dir '" + strings.ReplaceAll(flagValue[string](f, "state-dir"), "'", "'\\''") + "'"
	}
	if s.Status == workflow.StatusFailed && s.Error != nil {
		switch s.Error.Code {
		case "quota_exhausted":
			return "provider quota exhausted. Automatic retries stopped. Inspect preserved work with csm status" + run
		case "auth_rejected":
			return "authentication failed. Check credentials and preserved work with csm status" + run
		case "timed_out", "idle_timeout":
			return "Builder stopped at its time limit. Inspect attempts and recoveries with csm status" + run
		}
	}
	if s.Status == workflow.StatusCanceled || s.Status == workflow.StatusAborted || s.Status == workflow.StatusTimedOut {
		hint := "this run has ended and cannot resume. Inspect csm status" + run + " before starting a new run"
		if s.Revision > 0 && len(s.Results) > 0 {
			hint += fmt.Sprintf(". Read a published result with csm status%s --graph %d --result NODE", run, s.Revision)
		}
		return hint
	}
	if s.Status == workflow.StatusCompleted && s.Delivery != nil && s.Schema == storage.StaticSchema {
		return "preview local integration with csm runs land" + run + " --branch BRANCH"
	}
	// Only suggest a result when its identity is unambiguous. Large graphs
	// keep their bounded summary, and invalidated outputs stay out of hints.
	if s.Status == workflow.StatusCompleted && len(s.Plan.Tasks) == 1 {
		id := s.Plan.Tasks[0].ID
		if v := s.Results[id].Version; v > 0 && v <= len(s.Versions[id]) && !slices.Contains(s.Invalidated, id) && workflow.ValidateRunID(id) == nil {
			return fmt.Sprintf("csm status%s --graph %d --result %s", run, s.Revision, id)
		}
	}
	if s.Interrupt == nil || workflow.ValidateRunID(s.Interrupt.ID) != nil {
		return ""
	}
	base := "csm resume" + run + " --interrupt-id " + s.Interrupt.ID + " --brief"
	switch s.Interrupt.Kind {
	case "graph_complete", "graph_stopped":
		base += fmt.Sprintf(" --graph %d", s.Revision)
		hint := base + " --decision next --plan-file FILE"
		if s.Interrupt.Kind == "graph_complete" && (s.DeliveryMode != "engineering" || s.Delivery != nil) {
			hint += " or " + base + " --decision finish"
		}
		return hint
	case "plan_required":
		if s.Revision == 0 {
			return base + " --plan-file FILE"
		}
		return "inspect csm runs verification" + run + " before " + base + " --decision replan --summary SUMMARY --plan-file FILE"
	case "tool_loop":
		return "inspect preserved work and repeated failures before replan, or " + base + " --abort"
	case "verification_blocked":
		return "inspect csm runs verification" + run + " before " + base + " --decision reverify --summary SUMMARY (no executor), or revise an upstream builder"
	case "review_required":
		return "inspect csm runs diff" + run + " and csm runs verification" + run + " before " + base + " --decision DECISION --summary SUMMARY"
	case "task_ready", "recovered", "paused_limit":
		return base + " --resume-build"
	}
	return ""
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
	if cmd == "runs recover" {
		if !s.CanRecover() {
			return false, errors.New("run has no abandoned work")
		}
		if flagValue[bool](f, "abort") && flagValue[bool](f, "to-pause") {
			return false, errors.New("choose one recovery action")
		}
		for _, a := range s.Attempts {
			if a.Revision != s.Revision || a.Disposition != "intent" || a.EnvID == "" {
				continue
			}
			if seq, ok := workflow.ParseSessionEnvID(a.EnvID); !ok || seq > a.ID {
				return false, errors.New("invalid abandoned session binding")
			}
			if err := r.clearTaskAuth(r.Tasks, s.Requests[a.Task], a.EnvID); err != nil {
				return false, err
			}
		}
	}
	if cmd == "runs cleanup" {
		return false, r.Cleanup(ctx, flagValue[bool](f, "discard-dirty"))
	}
	if cmd == "runs recover" {
		if flagValue[bool](f, "abort") {
			s.Status = workflow.StatusAborted
			s.CrashAborted = true
			s.Interrupt = nil
			s.Waiting = nil
			return false, r.Save()
		}
		if !flagValue[bool](f, "to-pause") {
			return false, nil
		}
		return false, r.RecoverToPause(ctx)
	}
	pause := s.Interrupt
	if pause == nil || pause.ID != flagValue[string](f, "interrupt-id") || s.Status != workflow.StatusInterrupted && s.Status != workflow.StatusPausedLimit {
		return false, executorVersionError{"invalid_resume", "no matching plan interrupt. Check the current interrupt_id with csm status --brief --run-id " + s.ID}
	}
	if flagWasSet(f, "builder-session-action") {
		return false, executorVersionError{"invalid_resume", "use imports with session on a new graph or the graph repair policy"}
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
		s.Waiting = nil
		s.Status = workflow.StatusAborted
		s.Interrupt = nil
		s.Events = append(s.Events, "abort "+flagValue[string](f, "reason"))
		return false, r.Save()
	}
	if s.Unresolved() != nil || s.InFlight != "" || pause.Kind == "recovery_blocked" {
		return false, errors.New("unconfirmed operations block resume")
	}
	if len(s.Waiting) > 0 && (flagValue[string](f, "decision") == "replan" || flagValue[string](f, "decision") == "stop" || flagWasSet(f, "challenge-file")) {
		return false, errors.New("resolve independent pauses before changing the graph")
	}
	if s.Revision == 0 {
		if err := onlyFlags(f, "state-dir", "plugins-dir", "instances-dir", "resources-dir", "config", "timeout", "run-id", "interrupt-id", "plan-file", "max-live-turns", "executor-max-turns", "budget-ledger"); err != nil {
			return false, err
		}
		if err := r.selectTasks(ctx, flagValue[string](f, "plan-file"), f); err != nil {
			return false, err
		}
		if err := r.pin(ctx, f, s.Plan.Tasks); err != nil {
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
	if pause.Kind == "tool_loop" && (decision != "replan" && decision != "stop" || flagWasSet(f, "resume-build") || flagWasSet(f, "challenge-file")) {
		return false, errors.New("repeated tool failures require explicit replan, stop or abort")
	}
	if pause.Kind == "paused_limit" && decision != "stop" && !flagValue[bool](f, "resume-build") {
		return false, errors.New("a provider limit requires --resume-build or --abort")
	}
	if decision == "stop" || decision == "finish" || decision == "next" {
		if !flagWasSet(f, "graph") || flagWasSet(f, "resume-build") || target != "" || rollback != "" || flagWasSet(f, "challenge-file") {
			return false, errors.New("graph action requires --graph and current interrupt")
		}
		if decision != "next" && (flagWasSet(f, "verify-spec") || flagWasSet(f, "plan-file")) {
			return false, errors.New("replacement plan and checks require next or replan")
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
		if err := r.changeGraph(ctx, f, ""); err != nil {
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
	if decision != "replan" && (flagWasSet(f, "plan-file") || (decision != "reverify" && flagWasSet(f, "verify-spec")) || flagWasSet(f, "config") || flagWasSet(f, "instances-dir")) {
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
		if pause.Kind == "task_ready" || pause.Kind == "paused_limit" || pause.Kind == "recovered" {
			for id, req := range s.Requests {
				if pause.Kind == "recovered" && s.Results[id].Version > 0 && s.Pending[id].Mode == "" {
					// No launch is required for a confirmed result. Changed
					// inputs still pass the launch guard if visit rebuilds it.
					continue
				}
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
					next := len(s.Attempts) + 1
					if e = checkResumeBuilder(ctx, reg, req, next, dir); e != nil {
						return false, e
					}
					path := storage.StepPaths(dir, req.ExecutorSelection, next, fmt.Sprintf("env-%03d", next))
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
		case "reverify":
			if pause.Kind != "verification_blocked" || len(s.Waiting) > 0 || feedback != "" {
				return false, errors.New("reverify requires a single verification pause")
			}
			task := r.DAG.Tasks[pause.Task]
			if task.Role != "verifier" || len(task.Depends) == 0 || pause.Commit == "" || s.Results[task.Depends[0]].Commit != pause.Commit {
				return false, errors.New("stale verification checkpoint")
			}
			if err := r.Confirm(ctx, s.Results[task.Depends[0]]); err != nil {
				return false, err
			}
			r.VerifyOnly = true
			// A changed contract must use the existing revision and input-pinning path.
			if flagWasSet(f, "verify-spec") {
				if err := r.changeGraph(ctx, f, summary); err != nil {
					return false, err
				}
			}
		case "replan":
			if err := r.changeGraph(ctx, f, summary); err != nil {
				return false, err
			}
		default:
			if err := r.Decide(ctx, decision, target, summary, feedback, rollback); err != nil {
				return false, err
			}
		}
	}
	s.Events = append(s.Events, fmt.Sprintf("%s %s %s %s %s", pause.ID, decision, target, pause.Commit, summary))
	if s.NextPause() {
		return false, r.Save()
	}
	return true, nil
}

// Preparation stays private to this invocation until the new graph is saved.
func (r *planRun) changeGraph(ctx context.Context, f *flag.FlagSet, revisionReason string) error {
	s := &r.Record
	p := s.Plan
	var err error
	if !r.VerifyOnly {
		p, err = readTaskPlan(flagValue[string](f, "plan-file"))
		if err != nil {
			return err
		}
	}
	cfg := workflow.VerifierConfig{}
	if revisionReason != "" {
		cfg = s.Config
	}
	if flagWasSet(f, "verify-spec") {
		tree := commandTree()
		opts := tree.child("run").newFlagSet()
		if err = opts.Set("verify-spec", flagValue[string](f, "verify-spec")); err != nil {
			return err
		}
		if cfg.DefaultTimeoutMs > 0 {
			opts.Set("verify-timeout", (time.Duration(cfg.DefaultTimeoutMs) * time.Millisecond).String())
		}
		cfg, err = readVerifierConfig(opts)
		if err != nil {
			return err
		}
	}
	pending, err := r.PrepareGraph(ctx, p, cfg, revisionReason)
	if err != nil {
		return err
	}
	if err = r.validateWorkspaces(); err != nil {
		return err
	}
	if len(pending) > 0 {
		globals, _, e := r.loadRuntimeConfig(f)
		if e != nil {
			return e
		}
		globals.Permissions, globals.Proxy = s.GlobalPermissions, s.Proxy
		for _, t := range pending {
			if err = r.resolveTask(ctx, t, f, globals, false); err != nil {
				return err
			}
		}
	}
	if err = r.CheckLimits(); err != nil {
		return err
	}
	if err = r.BindContinuations(ctx); err != nil {
		return err
	}
	if flagWasSet(f, "verify-spec") {
		if err = verifier.PinInputs(r.Dir, s.Config.Commands); err != nil {
			return err
		}
	}
	s.Groups = r.Waves()
	return r.pin(ctx, f, pending)
}
