package cli

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/orchestration"
	"github.com/GilbertXD/CSM/internal/roleadapter"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/usage"
	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

type planRun struct {
	application
	*orchestration.Run
}

func fingerprint(v any) string { return orchestration.Fingerprint(v) }

type taskAttempt = orchestration.TaskAttempt
type taskResult = orchestration.TaskResult
type taskRequest = orchestration.TaskRequest
type checkRecord = orchestration.CheckRecord
type planView = orchestration.PlanView
type taskBinding = orchestration.TaskBinding
type planState = orchestration.PlanState
type builderOrigin = orchestration.BuilderOrigin
type retentionRecord = orchestration.RetentionRecord
type coverage = orchestration.Coverage
type taskResources = orchestration.TaskResources
type preferenceWarning = orchestration.PreferenceWarning
type problem = orchestration.Problem
type policyField = orchestration.PolicyField

func readTaskPlan(name string) (workflow.TaskPlan, error) {
	p := workflow.DefaultTaskPlan()
	data, err := os.ReadFile(name)
	if err == nil {
		err = jsonv2.Unmarshal(data, &p, jsonv2.RejectUnknownMembers(true))
	}
	for i := range p.Tasks {
		t := &p.Tasks[i]
		if t.Role == "builder" && t.Workspace == "" {
			t.Workspace = "worktree"
		}
	}
	capSafeRetries(&p)
	return p, err
}

func capSafeRetries(p *workflow.TaskPlan) {
	b := &p.Budgets.PerTask
	b.Env, b.Protocol = min(b.Env, 1), min(b.Protocol, 1)
}

func onlyFlags(flags *flag.FlagSet, names ...string) error {
	var err error
	flags.Visit(func(f *flag.Flag) {
		if err == nil && f.Name != "brief" && !slices.Contains(names, f.Name) {
			err = fmt.Errorf("--%s is not applicable to a task plan", f.Name)
		}
	})
	return err
}

func (app application) planCommand(ctx context.Context, cmd string, f *flag.FlagSet, store *storage.Store, h storage.PlanHeader, out, stderr io.Writer) int {
	fail := func(err error) int {
		fallback := "task_plan"
		if cmd == "run" && !flagWasSet(f, "plan") {
			fallback = "invalid_request"
		}
		if cmd == "resume" {
			fallback = "invalid_resume"
		}
		if errors.Is(err, orchestration.ErrInactiveAttempt) {
			fallback = "invalid_cancel"
		}
		if errors.Is(err, orchestration.ErrCancelPending) {
			fallback = "cancel_already_requested"
		}

		var locked *storage.ErrRunLocked
		if errors.As(err, &locked) || errors.Is(err, storage.ErrRunExists) {
			fallback = storageErrorCode(err)
		}
		code := executorErrorCode(err, fallback)
		mode := "task_plan"
		if flagValue[bool](f, "dry-run") {
			mode = "dry_run"
		}
		writeJSON(out, stderr, map[string]any{"ok": false, "status": "failed", "mode": mode, "blocker": app.resolved.Blocker, "error": workflow.ErrorInfo{Code: code, Message: err.Error()}})
		return 1
	}
	id := flagValue[string](f, "run-id")
	if id == "" && cmd == "run" && !flagWasSet(f, "run-id") {
		id = orchestration.NewID()
	}
	dir, err := store.CandidateRunDir(id)
	if err != nil {
		return fail(err)
	}
	tasks, err := storage.New(filepath.Join(dir, "tasks"), storage.StaticGraph)
	if err != nil {
		return fail(err)
	}
	r := &planRun{application: app, Run: &orchestration.Run{Store: store, Tasks: tasks, Dir: dir}}
	r.Prepare = r.prepareStep
	r.CanContinue = r.canContinue
	s := &r.Record
	dry := flagValue[bool](f, "dry-run")
	timeout := flagValue[time.Duration](f, "timeout")
	if timeout < 0 {
		return fail(executorVersionError{"invalid_arguments", "timeout must be non-negative"})
	}
	ctx, cancel := executionContext(ctx, timeout)
	defer cancel()
	aborting := cmd == "resume" && flagValue[bool](f, "abort")
	if cmd == "run" {
		if err = r.initialize(ctx, id, f, timeout); err != nil {
			if ctx.Err() != nil {
				status, exit := workflow.StatusCanceled, 130
				if ctx.Err() == context.DeadlineExceeded {
					status, exit = workflow.StatusTimedOut, 124
				}
				writeJSON(out, stderr, map[string]any{"ok": false, "status": status, "error": workflow.ErrorInfo{Code: string(status), Message: ctx.Err().Error()}})
				return exit
			}
			return fail(err)
		}
		if !dry {
			lock, err := store.CreateRun(id)
			if err != nil {
				return fail(err)
			}
			defer lock.Close()
			if err = verifier.PinInputs(dir, s.Config.Commands); err != nil {
				return fail(err)
			}
			if s.Revision != 0 {
				if err = r.pin(ctx, f, s.Plan.Tasks); err != nil {
					return fail(err)
				}
			}
		}
	} else {
		inspectRecovery := cmd == "runs recover" && !flagValue[bool](f, "abort") && !flagValue[bool](f, "to-pause")
		readOnly := inspectRecovery || cmd == "cancel" || cmd == "status" || cmd == "runs verification" || cmd == "runs diff" || cmd == "runs checkpoints"
		if !readOnly {
			if h.Schema != storage.StaticSchema {
				return fail(errors.New("read-only historical run: use matching original CLI and state root"))
			}
			lock, err := store.LockRun(id)
			if err != nil {
				return fail(err)
			}
			defer lock.Close()
			// Only writers need to reload. The owner may have published a
			// newer snapshot since command routing read the verified header.
			h, err = store.ReadPlan(id)
			if err != nil {
				return fail(err)
			}
		}
		if err = json.Unmarshal(h.State, s); err != nil {
			return fail(err)
		}
		if s.ID != id || s.Status != h.Status || s.Graph != h.Graph || s.Schema != h.Schema || (!readOnly && h.Schema != storage.StaticSchema) {
			return fail(errors.New("inconsistent task run header"))
		}
		if readOnly && cmd != "cancel" && flagWasSet(f, "graph") {
			if err = s.SelectGraph(flagValue[int](f, "graph")); err != nil {
				return fail(err)
			}
		}
		if inspectRecovery {
			active, e := store.PlanActive(id)
			if e != nil {
				return fail(e)
			}
			assessment := storage.RecoveryAssessment{
				Status: s.Status, RunID: id, ActiveLock: active, Error: s.Error,
				ResidualProcessSteps: []string{}, BlockingReasons: []string{},
			}
			for _, req := range s.AllRequests() {
				steps, e := r.Tasks.ProbeResidualProcesses(req.RunID)
				if e != nil {
					return fail(e)
				}
				assessment.ResidualProcessSteps = append(assessment.ResidualProcessSteps, steps...)
			}
			assessment.ResidualProcessActive = len(assessment.ResidualProcessSteps) > 0
			if s.Schema != storage.StaticSchema {
				assessment.BlockingReasons = append(assessment.BlockingReasons, "read_only_run")
			}
			if active {
				assessment.BlockingReasons = append(assessment.BlockingReasons, "active_lock")
			}
			if assessment.ResidualProcessActive {
				assessment.BlockingReasons = append(assessment.BlockingReasons, "residual_process_running")
			}
			if len(assessment.BlockingReasons) == 0 && !s.CanRecover() {
				assessment.BlockingReasons = append(assessment.BlockingReasons, "no_abandoned_work")
			}
			// Both recovery actions take the same lock and check CanRecover
			// again. Eligibility does not predict the result of reconciliation.
			assessment.CanRecoverToPause = len(assessment.BlockingReasons) == 0
			assessment.CanAbort = assessment.CanRecoverToPause
			assessment.ProcessDetectionScope = "Run lock and inherited task leases"
			assessment.ProcessDetectionLimitation = "Locks cannot detect detached writers that closed their leases or prove external effects."
			if !active && !assessment.ResidualProcessActive && s.Schema == storage.StaticSchema && s.Revision > 0 {
				r.DAG, err = s.Plan.Compile(s.Config.Commands)
				if err != nil {
					return fail(err)
				}
				assessment.BlockingDetails = map[string]string{}
				assessment.CheckpointRefsIntact, assessment.WorktreeOwnershipIntact, assessment.WorktreeClean = true, true, true
				for _, tree := range s.Trees {
					if tree.Cleaned {
						continue
					}
					assessment.CheckedWorktrees++
					if err := workspace.VerifyCheckpointRefs(ctx, tree.Spec, tree.Refs); err != nil {
						assessment.CheckpointRefsIntact = false
						assessment.BlockingDetails[tree.Spec.RunID] = err.Error()
					} else if err := workspace.VerifyExclusiveState(ctx, tree.Spec, tree.Head, false); err != nil {
						assessment.WorktreeOwnershipIntact = false
						assessment.BlockingDetails[tree.Spec.RunID] = err.Error()
					} else if _, paths, err := workspace.InspectEdits(ctx, tree.Spec, tree.Head); err != nil || len(paths) > 0 {
						assessment.WorktreeClean = false
						detail := fmt.Sprintf("%d unconfirmed paths", len(paths))
						if err != nil {
							detail = err.Error()
						}
						assessment.BlockingDetails[tree.Spec.RunID] = fmt.Sprintf("expected HEAD %s: %s", tree.Head, detail)
					}
				}
				assessment.CheckpointIntact = assessment.CheckpointRefsIntact && assessment.WorktreeOwnershipIntact
			}
			return reportJSON(out, stderr, struct {
				storage.RecoveryAssessment
				Recoveries []orchestration.RecoveryRecord `json:"recoveries,omitempty"`
				Interrupt  *orchestration.PlanPause       `json:"interrupt,omitempty"`
			}{assessment, s.Recoveries, s.Interrupt})
		}
		if cmd == "cancel" && h.Schema != storage.StaticSchema {
			return fail(errors.New("read-only historical graph"))
		}
		if cmd == "cancel" {
			if err = r.Cancel(flagValue[int](f, "graph"), flagValue[string](f, "target"), flagValue[int](f, "attempt")); err != nil {
				return fail(err)
			}
			return reportJSON(out, stderr, map[string]any{"requested": true})
		}
		if s.RoleVersion != 0 && !readOnly && (workflow.RoleContracts(s.RoleVersion) == nil || fingerprint(s.Contracts) != fingerprint(workflow.RoleContracts(s.RoleVersion))) {
			return fail(errors.New("role contract version mismatch"))
		}
		if s.Revision > 0 {
			r.DAG, err = s.Plan.Compile(s.Config.Commands)
			if err != nil {
				return fail(err)
			}
			if len(s.Config.Commands) > 0 && s.Config.Validate(workflow.RoleModeCommand) != nil || fingerprint(s.Groups) != fingerprint(r.Waves()) {
				return fail(errors.New("inconsistent plan bindings"))
			}
		} else {
			r.DAG = &workflow.TaskGraph{}
		}
		if cmd == "runs export" {
			return r.exportFiles(ctx, f, out, stderr)
		}
		if cmd == "runs land" {
			return r.land(ctx, f, out, stderr)
		}
		if flagWasSet(f, "result-version") && (!flagWasSet(f, "result") || flagValue[int](f, "result-version") < 1) {
			return fail(errors.New("use --result with a positive version"))
		}
		if cmd == "status" && flagWasSet(f, "result") {
			return r.readResult(f, out, stderr)
		}
		if cmd == "resume" && !aborting && !flagWasSet(f, "verify-spec") {
			if err = verifier.CheckInputs(s.Config.Commands); err != nil {
				return fail(err)
			}
		}
		if cmd == "resume" && !aborting {
			s.ResumeClock(time.Now().UTC())
		}
		if cmd == "resume" && !s.Deadline.IsZero() && time.Now().After(s.Deadline) && !aborting {
			commandError(out, stderr, "timed_out", "Run deadline expired")
			return 124
		}
	}
	if cmd == "run" || cmd == "resume" && !aborting {
		var guard *dispatchbudget.Guard
		var budgetErr error
		if cmd == "resume" && s.Budget != nil {
			guard, budgetErr = dispatchbudget.New(*s.Budget)
			if slices.ContainsFunc(s.Attempts, func(a taskAttempt) bool { return a.Charge != "" }) {
				if _, err := os.Stat(s.Budget.LedgerPath); err != nil {
					return fail(errors.New("bound dispatch ledger missing"))
				}
			}
			if flagWasSet(f, "budget-ledger") || flagWasSet(f, "max-live-turns") || flagWasSet(f, "executor-max-turns") {
				override, e := resolveCommandDispatchBudget(f, filepath.Join(dir, "dispatch-budget.json"), "plan:"+id, true)
				if e != nil || override == nil || fingerprint(override.Config()) != fingerprint(*s.Budget) {
					return fail(errors.New("cannot replace bound dispatch budget"))
				}
			}
		} else {
			guard, budgetErr = resolveCommandDispatchBudget(f, filepath.Join(dir, "dispatch-budget.json"), "plan:"+id, true)
			if guard != nil {
				cfg := guard.Config()
				s.Budget = &cfg
			}
		}
		if budgetErr != nil {
			return fail(budgetErr)
		}
		if guard != nil {
			if !dry {
				snap, err := guard.Snapshot()
				if err != nil {
					return fail(err)
				}
				if snap.TotalConsumed < s.BudgetFloor {
					return fail(errors.New("bound dispatch ledger lost previous charges"))
				}
				s.BudgetFloor = max(s.BudgetFloor, snap.TotalConsumed-snap.UncertainCount)
			}
			if err := s.CheckReservations(guard); err != nil {
				return fail(err)
			}
			guard.Bind = r.BindReservation
			r.dispatchBudget = guard
			ctx = dispatchbudget.WithGuard(ctx, guard)
		}
	}
	if cmd != "status" && cmd != "run" {
		proceed, err := r.respond(ctx, cmd, f)
		if err != nil {
			return fail(err)
		}
		if proceed {
			cmd = "execute"
			s.ResumeCount++
		}
	}
	execute := !dry && s.Revision > 0 && (cmd == "run" || cmd == "execute")
	if !dry && cmd == "run" && s.Revision == 0 {
		if err = r.Save(); err != nil {
			return fail(err)
		}
	}
	if execute && cmd == "run" && flagValue[bool](f, "start-paused") {
		r.Pause("task_ready", "", "bindings pinned; use --resume-build", s.Base)
		if err = r.Save(); err != nil {
			return fail(err)
		}
		execute = false
	}
	if execute {
		s.ResumeClock(time.Now().UTC())
		if !s.Deadline.IsZero() {
			var stop context.CancelFunc
			ctx, stop = context.WithDeadline(ctx, s.Deadline)
			defer stop()
		}
		s.Status = workflow.StatusRunning
		if err = r.Save(); err != nil {
			return fail(err)
		}
		if err = r.Advance(ctx); err != nil {
			s.Status = workflow.StatusFailed
			s.Interrupt = nil
			if errors.Is(err, context.DeadlineExceeded) {
				s.Status = workflow.StatusTimedOut
			}
			if errors.Is(err, context.Canceled) {
				s.Status = workflow.StatusCanceled
			}
			s.Error = &workflow.ErrorInfo{Code: executorErrorCode(err, "task_failed"), Message: err.Error()}
			if s.Status == workflow.StatusTimedOut || s.Status == workflow.StatusCanceled {
				s.Error.Code = string(s.Status)
			}
			for _, task := range s.Plan.Tasks {
				if n := s.Nodes[task.ID]; n != nil && (n.State == "failed" || n.State == "canceled") {
					s.Error.Node = task.ID
					break
				}
			}
			s.Events = append(s.Events, err.Error())
		}
		if guard := r.dispatchBudget; guard != nil {
			snap, err := guard.Snapshot()
			if err != nil {
				return fail(err)
			}
			s.BudgetFloor = max(s.BudgetFloor, snap.TotalConsumed-snap.UncertainCount)
			// Publish an observation for this graph. A later status call must
			// neither lock the ledger nor attribute another run's turns here.
			snap.LedgerPath = ""
			s.LastDispatchBudget = &snap
		}
		if saveErr := r.Save(); saveErr != nil {
			return fail(saveErr)
		}
	}
	if cmd == "runs verification" || cmd == "runs diff" {
		return r.evidence(ctx, cmd, f, out, stderr)
	}
	s.UpdateCounters()
	s.Usage = storage.PlanUsage(s.UsageRecords())
	if cmd == "status" {
		s.ActiveLock, err = store.PlanActive(id)
		if err != nil {
			return fail(err)
		}
	}
	result, err := planResponse(s, f, dir)
	if err != nil {
		return fail(err)
	}
	if !writeJSON(out, stderr, result) {
		return 1
	}
	if !execute {
		if cmd == "runs recover" && flagValue[bool](f, "to-pause") && (s.Status == workflow.StatusFailed || s.Status == workflow.StatusMaxStepsExceeded || s.Status == workflow.StatusCanceled || s.Interrupt != nil && s.Interrupt.Kind == "recovery_blocked") {
			return 1
		}
		if cmd == "resume" && s.Status == workflow.StatusAborted {
			return 2
		}
		if (cmd == "run" || cmd == "resume") && (s.Status == workflow.StatusInterrupted || s.Status == workflow.StatusPausedLimit) && !dry {
			return 10
		}
		return 0
	}
	switch s.Status {
	case workflow.StatusCompleted:
		return 0
	case workflow.StatusInterrupted, workflow.StatusPausedLimit:
		return 10
	case workflow.StatusTimedOut:
		return 124
	case workflow.StatusCanceled:
		return 130
	case workflow.StatusMaxStepsExceeded, workflow.StatusAborted:
		return 2
	default:
		return 1
	}
}

// Keep the identifying fields ahead of the potentially large trace without
// changing the marshalled PlanView used for disk records and integrity checks.
// Direct fields shadow their embedded equivalents in the full JSON response.
type runResponse struct {
	TimeLimits   *orchestration.TimeLimits      `json:"time_limits,omitempty"`
	ID           string                         `json:"run_id"`
	Status       workflow.Status                `json:"status"`
	Revision     *int                           `json:"revision,omitempty"`
	GraphID      int                            `json:"graph_id,omitempty"`
	Archived     bool                           `json:"archived,omitempty"`
	Interrupt    *orchestration.PlanPause       `json:"interrupt"`
	Error        *workflow.ErrorInfo            `json:"error,omitempty"`
	Next         string                         `json:"next,omitempty"`
	Mode         string                         `json:"mode,omitempty"`
	OK           *bool                          `json:"ok,omitempty"`
	Metered      *usage.Aggregate               `json:"metered_usage,omitempty"`
	UsageScope   string                         `json:"executor_usage_scope,omitempty"`
	Schema       int                            `json:"storage_schema_version"`
	GraphStatus  string                         `json:"graph_status,omitempty"`
	ActiveLock   bool                           `json:"active_lock"`
	DeliveryMode string                         `json:"delivery_mode,omitempty"`
	WeakExecutor string                         `json:"allow_weak_isolation,omitempty"`
	RequireLive  bool                           `json:"require_live_verified"`
	NodeCount    int                            `json:"node_count"`
	ReworkCount  int                            `json:"rework_count"`
	States       map[string]int                 `json:"node_states,omitempty"`
	Simulated    []string                       `json:"simulated_executors,omitempty"`
	Warnings     map[string][]preferenceWarning `json:"task_warnings,omitempty"`
	Delivery     *workflow.DeliverySummary      `json:"delivery,omitempty"`
	Usage        workflow.ExecutorTokenTotal    `json:"executor_usage"`
	Limits       []string                       `json:"limitations"`

	ActiveAttempts     map[string]int           `json:"active_attempts,omitempty"`
	LastDispatchBudget *dispatchbudget.Snapshot `json:"last_dispatch_budget,omitempty"`
	*planView
	*orchestration.Resolution
	Executor        string                                 `json:"executor,omitempty"`
	Graphs          []orchestration.GraphSummary           `json:"graphs,omitempty"`
	Plan            *workflow.TaskPlan                     `json:"plan,omitempty"`
	Resources       map[string]taskResources               `json:"task_resources,omitempty"`
	UsageByTask     map[string]workflow.ExecutorTokenTotal `json:"usage_by_task,omitempty"`
	UsageByExecutor map[string]workflow.ExecutorTokenTotal `json:"usage_by_executor,omitempty"`
	UsageSummary    *usage.Summary                         `json:"usage_summary,omitempty"`
	CostReport      *usage.CostReport                      `json:"cost_report,omitempty"`
}

func planResponse(s *planState, f *flag.FlagSet, dir string) (runResponse, error) {
	result := runResponse{
		ID: s.ID, Status: s.Status, Interrupt: s.Interrupt, Error: s.Error, LastDispatchBudget: s.LastDispatchBudget,
		Schema:      s.Schema,
		GraphStatus: s.GraphStatus, ActiveLock: s.ActiveLock, DeliveryMode: s.DeliveryMode,
		WeakExecutor: s.WeakExecutor, RequireLive: s.RequireLive, NodeCount: s.NodeCount, ReworkCount: s.ReworkCount,
		Delivery: s.Delivery, Usage: s.Usage, Limits: s.Limits, TimeLimits: s.TimeLimits,
	}
	// Static attempts carry their selected model. Never inherit a later
	// graph's binding for a node with the same local ID.
	var legacyBindings map[string]taskBinding
	if !storage.IsStaticSchema(s.Schema) {
		legacyBindings = s.Bindings
	}
	totals := planUsage(s.ID, s.Attempts, legacyBindings, observeAttempts(dir, s))
	if flagValue[bool](f, "brief") {
		result.Metered = &totals.RunTotal
		result.GraphID = s.Revision
		result.Archived = s.Revision > 0 && s.Revision <= len(s.Archives)
		result.UsageScope = "run"
		if f.Lookup("result") != nil && flagWasSet(f, "graph") {
			result.UsageScope = "graph"
		}
		if !result.Archived && s.Schema == storage.StaticSchema {
			result.Next = nextHint(s, f)
			if s.ActiveLock && s.Status == workflow.StatusRunning {
				result.ActiveAttempts = make(map[string]int)
				for _, a := range s.Attempts {
					if a.Revision == s.Revision && a.Finished.IsZero() && !a.Blocked {
						result.ActiveAttempts[a.Task] = a.ID
					}
				}
			}
		}
		result.States = make(map[string]int)
		for _, node := range s.Nodes {
			if node != nil {
				result.States[node.State]++
			}
		}
		result.Warnings = make(map[string][]preferenceWarning)
		for id, b := range s.Bindings {
			if b.Simulated && !slices.Contains(result.Simulated, b.Executor) {
				result.Simulated = append(result.Simulated, b.Executor)
			}
			if b.Resolution != nil && len(b.Resolution.Warnings) > 0 {
				result.Warnings[id] = b.Resolution.Warnings
			}
		}
		slices.Sort(result.Simulated)
		return result, nil
	}
	ok := s.Status == workflow.StatusCompleted
	result.Mode, result.OK, result.Revision = "task_plan", &ok, &s.Revision
	if flagValue[bool](f, "dry-run") {
		result.Mode, ok = "dry_run", true
	}
	result.planView = &s.PlanView
	result.Graphs = s.Graphs()
	result.Resources = s.ResourceSummary()
	if len(s.Plan.Tasks) == 1 {
		b := s.Bindings[s.Plan.Tasks[0].ID]
		result.Resolution, result.Executor = b.Resolution, b.Executor
	}
	// System instructions are private launch data, not review context.
	plan := s.Plan
	plan.Tasks = slices.Clone(plan.Tasks)
	for i := range plan.Tasks {
		plan.Tasks[i].Instructions = ""
	}
	result.Plan = &plan
	result.UsageByTask = groupUsage(s.Attempts, func(a taskAttempt) string {
		if s.Revision > 1 {
			return fmt.Sprintf("%d/%s", a.Revision, a.Task)
		}
		return a.Task
	})
	result.UsageByExecutor = groupUsage(s.Attempts, func(a taskAttempt) string { return a.Executor })
	result.UsageSummary = &totals
	var err error
	result.CostReport, err = loadAndEstimateCost(flagValue[string](f, "rates"), totals)
	return result, err
}

func (r *planRun) initialize(ctx context.Context, id string, f *flag.FlagSet, timeout time.Duration) error {
	external := flagValue[string](f, "plan") == "external"
	allowed := []string{"builder-timeout", "builder-idle-timeout", "hold", "delivery", "allow-weak-isolation", "plan", "run-id", "state-dir", "plugins-dir", "workspace", "dry-run", "verify-spec", "verify-timeout", "require-live-verified", "timeout", "max-live-turns", "executor-max-turns", "budget-ledger"}
	if !flagWasSet(f, "plan") {
		allowed = append(allowed, "executor", "task", "task-id", "workspace-mode", "allow-unverified-env", "allow-unverified-cli", "start-paused", "run-instructions", "run-instructions-file", "run-rules-dir", "run-mcp-file", "resource-ref", "max-steps", "max-replans", "max-env-retries", "max-protocol-retries", "max-rework", "max-verify-reworks", "max-review-reworks", "verify-cmd", "verifier-mode", "reviewer-mode", "verify-repair-session-action", "retry-backoff")
		for _, o := range slices.Concat(builderFlags, authFlags()) {
			allowed = append(allowed, o.Name)
		}
		if flagWasSet(f, "planner-mode") {
			return errors.New("use --plan external for a host plan or --start-paused for a pinned task")
		}
		if flagWasSet(f, "mock-scenario") || flagWasSet(f, "mock-config") {
			return errors.New("use --executor fake --executor-config instead of mock workflow scripts")
		}
		if flagValue[time.Duration](f, "retry-backoff") < 0 {
			return errors.New("negative backoff")
		}
	}
	if external {
		allowed = append(allowed, "task", "resources-dir")
	} else {
		allowed = append(allowed, "instances-dir", "resources-dir", "config", "run-skills-dir")
	}
	if err := onlyFlags(f, allowed...); err != nil {
		return err
	}
	builder := flagValue[time.Duration](f, "builder-timeout")
	idle := flagValue[time.Duration](f, "builder-idle-timeout")
	if builder < 0 || idle < 0 {
		return executorVersionError{"invalid_arguments", "Builder timeouts must be non-negative"}
	}
	cfg, err := readVerifierConfig(f)
	if err != nil {
		return err
	}

	if _, err = os.Lstat(r.Dir); !os.IsNotExist(err) {
		return fmt.Errorf("run directory already exists or inaccessible: %s", r.Dir)
	}
	var repo workspace.RepoInfo
	if path := flagValue[string](f, "workspace"); path != "" {
		if path, err = filepath.Abs(path); err != nil {
			return err
		}
		if err = isolation.ValidateNonOverlappingDirs(path, r.Dir); err != nil {
			return executorVersionError{"env_error", "path_overlap: " + err.Error()}
		}
		if !flagWasSet(f, "plan") && flagValue[string](f, "workspace-mode") == "direct" {
			if info, e := os.Stat(path); e != nil || !info.IsDir() {
				return errors.New("invalid workspace")
			}
		} else {
			repo, err = workspace.InspectRepo(ctx, path)
		}
		if err != nil {
			return err
		}
		if repo.IsGitRepo {
			if err = isolation.ValidateNonOverlappingDirs(repo.RepoRoot, r.Dir); err != nil {
				return err
			}
		}
		if !repo.IsGitRepo {
			repo.RepoRoot = path
		}
	}
	if external && len(cfg.Commands) > 0 && !repo.IsGitRepo {
		return errors.New("engineering delivery needs a Git workspace")
	}
	s := &r.Record
	s.PlanView = planView{
		RoleVersion: workflow.RoleVersion, Contracts: workflow.RoleContracts(workflow.RoleVersion),
		WeakExecutor: flagValue[string](f, "allow-weak-isolation"),
		ID:           id, Graph: storage.StaticGraph, Schema: storage.StaticSchema, DeliveryMode: flagValue[string](f, "delivery"), Status: "ready",
		Base: repo.BaseCommit, Dirty: repo.MainRepoDirtyAtStart, DirtyCount: repo.MainRepoDirtyCount,
		Bindings: map[string]taskBinding{}, Results: map[string]taskResult{}, Used: map[string]workflow.TaskBudget{},
		CheckCoverage: map[string]coverage{}, RequireLive: flagValue[bool](f, "require-live-verified"),
		Limits: []string{
			"Trusted workspace only. Private HOME does not prevent external reads.",
			"File reads and network access may expose data. Model turns do not measure HTTP requests.",
		},
	}
	if repo.IsGitRepo {
		s.Limits = append(s.Limits, "Git-bound verification restricts writes on macOS. After checks run, inspect security_boundary with csm runs verification --run-id "+id)
	}
	s.TimeLimits = &orchestration.TimeLimits{
		RunMs: millis(timeout), BuilderMs: millis(builder), IdleMs: millis(idle),
		IdleOverride: flagWasSet(f, "builder-idle-timeout"), ExcludePauses: !flagWasSet(f, "timeout"),
	}
	s.Hold = flagValue[bool](f, "hold")
	if mode := flagValue[string](f, "delivery"); mode != "" && mode != "ordinary" && mode != "engineering" {
		return errors.New("invalid delivery mode")
	}
	s.Repo, s.Config, s.Started = repo.RepoRoot, cfg, time.Now().UTC()
	s.Requests = map[string]workflow.RunRequest{}
	s.Sessions = map[string]workflow.SessionRef{}
	s.Pending = map[string]taskRequest{}
	s.Consecutive = map[string]int{}
	s.Origins = map[string]builderOrigin{}
	s.FailedRetentions = map[string]bool{}
	if timeout > 0 {
		s.Deadline = s.Started.Add(timeout)
	}
	if external {
		globals, _, err := r.loadRuntimeConfig(f)
		if err != nil {
			return err
		}
		s.Proxy, s.GlobalPermissions = globals.Proxy, globals.Permissions
		s.Requirement = flagValue[string](f, "task")
		if strings.TrimSpace(s.Requirement) == "" {
			return errors.New("--plan external requires --task")
		}
		r.Pause("plan_required", "", s.Requirement, s.Base)
		return nil
	}
	return r.selectTasks(ctx, flagValue[string](f, "plan"), f)
}

func (r *planRun) selectTasks(ctx context.Context, name string, f *flag.FlagSet) error {
	s := &r.Record
	var p workflow.TaskPlan
	var err error
	if f.Lookup("plan") != nil && !flagWasSet(f, "plan") {
		p, err = r.shorthand(f)
	} else if name == "" {
		return errors.New("a plan file is required")
	} else {
		p, err = readTaskPlan(name)
	}
	if err != nil {
		return err
	}
	capSafeRetries(&p)
	r.DAG, err = p.Compile(s.Config.Commands)
	if err != nil {
		return err
	}
	s.Plan, s.Revision = p, 1
	if s.DeliveryMode == "" {
		s.DeliveryMode = "ordinary"
		if r.DAG.Final != "" {
			s.DeliveryMode = "engineering"
		}
	}
	if r.DAG.Final != "" && s.DeliveryMode == "ordinary" {
		return errors.New("engineering plan cannot downgrade delivery")
	}
	if s.DeliveryMode == "engineering" && s.Base == "" {
		return errors.New("engineering Run requires Git")
	}
	if err = r.ValidateImports(ctx); err != nil {
		return err
	}
	if err = r.validateWorkspaces(); err != nil {
		return err
	}
	globals, _, err := r.loadRuntimeConfig(f)
	if err != nil {
		return err
	}
	if s.Interrupt != nil {
		globals.Proxy, globals.Permissions = s.Proxy, s.GlobalPermissions
	} else {
		s.Proxy = globals.Proxy
		s.GlobalPermissions = globals.Permissions
	}

	for _, t := range p.Tasks {
		if !t.Dispatch() {
			continue
		}
		if err = r.resolveTask(ctx, t, f, globals, false); err != nil {
			return fmt.Errorf("builder %s: %w", t.ID, err)
		}
	}
	if err = r.CheckLimits(); err != nil {
		return err
	}
	s.Groups = r.Waves()
	return nil
}

func (r *planRun) pin(ctx context.Context, f *flag.FlagSet, tasks []workflow.PlanTask) error {
	for _, t := range tasks {
		if !t.Dispatch() {
			continue
		}
		if _, ok := r.Record.Continued[t.ID]; ok {
			continue
		}
		if err := r.resolveTask(ctx, t, f, runtimeConfig{}, true); err != nil {
			return fmt.Errorf("pin %s: %w", t.ID, err)
		}
	}
	return nil
}

func (r *planRun) resolveTask(ctx context.Context, t workflow.PlanTask, f *flag.FlagSet, globals runtimeConfig, publish bool) error {
	app := r.application
	*app.resolved = resolution{Resolution: orchestration.Resolution{WorkspaceMode: workflow.WorkspaceModeWorktree}}
	s := &r.Record
	var base *instance.Instance
	var def instance.Definition
	name := t.Executor
	if t.Instance != "" {
		instances, err := app.openInstanceStore(f)
		if err != nil {
			return err
		}
		base, err = instances.Open(t.Instance)
		if err != nil {
			return err
		}
		defer base.Close()
		def = base.Definition()
		name = def.Executor
	}
	reg, err := app.selectedRegistration(name)
	if err != nil {
		return err
	}
	input := instance.RunAssemblyInput{Instructions: t.Instructions, Skills: t.Skills, SkillsDir: t.SkillsDir, RulesDir: t.RulesDir, MCPFile: t.MCPFile}
	if len(t.Skills) > 0 && input.SkillsDir == "" {
		input.SkillsDir = flagValue[string](f, "run-skills-dir")
		if input.SkillsDir == "" {
			return errors.New("named skills require a skills_dir or --run-skills-dir")
		}
	}
	var expectedPinned []workflow.ResourceRef
	if publish {
		expectedPinned = s.Bindings[t.ID].PinnedResources
	}
	var pinnedRefs []workflow.ResourceRef
	shorthand := f.Lookup("executor") != nil && !flagWasSet(f, "plan")
	if len(t.ResourceRefs) > 0 {
		resStore, storeErr := openResourceStore(f)
		if storeErr != nil {
			return storeErr
		}
		dir, err := os.MkdirTemp("", "csm-res-stage-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		input, pinnedRefs, err = resolveAndStageResourceRefs(ctx, resStore, t.ResourceRefs, expectedPinned, input, dir)
		if err != nil {
			return err
		}
	}
	if publish {
		req := s.Requests[t.ID]
		if name != req.ExecutorSelection.Builder || fingerprint(def) != s.Bindings[t.ID].Preset {
			return errors.New("instance changed after preflight")
		}
		lock, err := r.Tasks.CreateRun(req.RunID)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err = app.prepareRunAssembly(r.Tasks, &req, base, input); err != nil {
			return err
		}
		s.Requests[t.ID] = req
		return nil
	}
	if t.RequireResume && (!reg.Capabilities.SessionResume || s.Plan.Repair.ResumeRounds == 0) {
		return errors.New("required session continuation unavailable")
	}
	req := workflow.RunRequest{RunID: t.ID, TaskID: t.ID, Requirement: t.Task, Workspace: s.Repo, WorkspaceMode: workflow.WorkspaceModeWorktree, RoleModes: workflow.DefaultRoleModes(), ExecutorSelection: workflow.ExecutorSelection{Builder: name, BuilderInstance: t.Instance}}
	if s.Revision > 1 {
		req.RunID = orchestration.NewID()
	}
	if t.Plain() {
		req.WorkspaceMode = workflow.WorkspaceModeDirect
		app.resolved.WorkspaceMode = req.WorkspaceMode
		if t.Workspace == "direct" {
			req.Workspace = flagValue[string](f, "workspace")
			if req.Workspace == "" {
				req.Workspace = s.Repo
			}
			req.Workspace, err = filepath.Abs(req.Workspace)
			if err != nil {
				return err
			}
		} else {
			req.Workspace, err = os.MkdirTemp("", "csm-preview-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(req.Workspace)
		}
	}
	req.RoleModes.Builder = workflow.RoleModeExecutor
	req.RoleModes.Verifier = workflow.RoleModeCommand
	req.RoleModes.Reviewer = workflow.RoleModeExternal
	req.BuilderEnvironment.RequireLiveVerified = s.RequireLive
	req.BuilderEnvironment.WeakIsolation = name == s.WeakExecutor
	tree := commandTree()
	opts := tree.child("run").newFlagSet()
	for key, v := range map[string]string{"builder-model": t.Model, "builder-effort": t.Effort} {
		if v != "" {
			if err = opts.Set(key, v); err != nil {
				return err
			}
		}
	}
	if t.RequireNativeSandbox {
		opts.Set("require-native-sandbox", "true")
	}
	if t.RequireNetworkIsolation {
		opts.Set("require-network-isolation", "true")
	}
	if shorthand {
		opts = f
		req.BuilderEnvironment.AllowUnverified = flagValue[bool](f, "allow-unverified-env")
		if err = req.BuilderEnvironment.Validate(workflow.RoleModeExecutor); err != nil {
			return executorVersionError{"invalid_request", err.Error()}
		}
		if expected := flagValue[string](f, "builder-executor"); expected != "" && expected != name {
			return executorVersionError{"invalid_arguments", "instance executor mismatch"}
		}
	}
	if limits := s.TimeLimits; limits != nil && (limits.IdleOverride || def.Policy.IdleTimeoutMs == 0) {
		if !flagWasSet(opts, "builder-idle-timeout") {
			if err = opts.Set("builder-idle-timeout", (time.Duration(limits.IdleMs) * time.Millisecond).String()); err != nil {
				return err
			}
		}
	}
	if err = app.configureBuilder(ctx, &req, globals, def, opts, base, input, t.Permissions); err != nil {
		return err
	}
	if s.TimeLimits != nil {
		req.BuilderPolicy.TimeoutMs = s.TimeLimits.BuilderMs
		if err = req.BuilderPolicy.Validate(); err != nil {
			return err
		}
	}
	if t.Plain() && t.Workspace != "direct" {
		req.Workspace = filepath.Join(r.Dir, "scratch", req.RunID)
	}
	if err = checkWrites(reg, req); err != nil {
		return err
	}
	if err = app.checkTaskAuditAdmission(ctx, reg, req, t.RequireResume); err != nil {
		return err
	}
	if _, err = app.selectedBuilder(req); err != nil {
		return err
	}
	if err = app.verifyBuilderEnvironment(ctx, req); err != nil {
		return err
	}
	dir, err := r.Tasks.CandidateRunDir(req.RunID)
	if err != nil {
		return err
	}
	if !t.Plain() {
		generation := 0
		for _, tree := range s.Trees {
			if tree.Task == t.ID {
				generation++
			}
		}
		branch := r.BranchID(t.ID, generation)
		planned, err := workspace.PlanWorktree(ctx, s.Repo, filepath.Join(r.Dir, "trees", branch), branch, s.Base)
		if err != nil {
			return err
		}
		req.Workspace = planned.WorktreePath
	}
	if err = validateLayout(reg, req, dir, 1, "env-001"); err != nil {
		return err
	}
	resolved := new(orchestration.Resolution)
	*resolved = app.resolved.Resolution
	for k, v := range app.resolved.Effective {
		if v.Source == "flag" && !shorthand {
			v.Source = "task"
			app.resolved.Effective[k] = v
		}
	}
	s.Bindings[t.ID] = taskBinding{
		Executor: name, Instance: t.Instance, Simulated: reg.Simulated, Resume: reg.Capabilities.SessionResume,
		Resources: req.BuilderResources.AssemblyDigest, Resolution: resolved, Skills: t.Skills,
		PinnedResources: pinnedRefs,
		CLI:             req.BuilderCLIVersion.Normalized, Preset: fingerprint(def), Plugin: req.BuilderPlugin.PluginVersion,
		Digest: fingerprint([]any{req.BuilderConfig, req.BuilderAuth, req.BuilderCLIVersion, req.BuilderPlugin, req.BuilderPolicy, s.Proxy}),
	}
	s.Requests[t.ID] = req
	return nil
}

func groupUsage(attempts []taskAttempt, key func(taskAttempt) string) map[string]workflow.ExecutorTokenTotal {
	groups := make(map[string][]*workflow.TokenUsage)
	for _, attempt := range attempts {
		if attempt.Blocked {
			continue
		}
		name := key(attempt)
		if name == "" {
			name = "unknown"
		}
		groups[name] = append(groups[name], attempt.Usage)
	}
	totals := make(map[string]workflow.ExecutorTokenTotal, len(groups))
	for name, records := range groups {
		totals[name] = storage.PlanUsage(records)
	}
	return totals
}

func (r *planRun) canContinue(ctx context.Context, req workflow.RunRequest) bool {
	reg, err := r.selectedRegistration(req.ExecutorSelection.Builder)
	if err != nil || !reg.Capabilities.SessionResume {
		return false
	}
	if reg.Plugin == nil || reg.Simulated {
		return true
	}
	report := r.evaluateStaticAudit(ctx, reg, req.BuilderConfig, req.BuilderAuth, nil, "")
	return report.Completeness.BasicUsable && report.Completeness.AuditStatus == "audited" && slices.Contains(report.Completeness.Verified, "session_resume")
}

func (r *planRun) prepareStep(ctx context.Context, req workflow.RunRequest, dir string, next int, env string) (*roleadapter.BuilderExecutorAdapter, error) {
	ex, err := r.selectedBuilder(req)
	if err != nil {
		return nil, err
	}
	reg, err := r.selectedRegistration(req.ExecutorSelection.Builder)
	if err != nil {
		return nil, err
	}
	if err = validateLayout(reg, req, dir, next, env); err != nil {
		return nil, err
	}
	if err = reg.ValidatePolicy(executionPolicy(req.BuilderPolicy), req.BuilderResources.Managed()); err != nil {
		return nil, err
	}
	return r.executorBuilder(req, withTransport(ex, r.Record.Proxy), r.Tasks), nil
}
