package cli

import (
	"context"
	"crypto/sha256"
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
	"sync"
	"time"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/permission"
	"github.com/GilbertXD/CSM/internal/roleadapter"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/usage"
	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

type planPause struct {
	ID     string `json:"interrupt_id"`
	Kind   string `json:"kind"`
	Task   string `json:"task_id"`
	Reason string `json:"reason"`
	Commit string `json:"commit,omitempty"`
}
type taskAttempt struct {
	Model           string                           `json:"model,omitempty"`
	Effort          string                           `json:"effort,omitempty"`
	Instance        string                           `json:"instance,omitempty"`
	Boundary        workflow.SecurityBoundary        `json:"boundary,omitzero"`
	ID              int                              `json:"attempt_id"`
	Task            string                           `json:"task_id"`
	Revision        int                              `json:"plan_revision"`
	Mode            string                           `json:"mode"`
	Session         workflow.SessionAction           `json:"session_action"`
	Base            string                           `json:"base"`
	Binding         string                           `json:"binding_sha256"`
	Feedback        string                           `json:"feedback,omitempty"`
	Started         time.Time                        `json:"started_at"`
	Finished        time.Time                        `json:"finished_at,omitzero"`
	Commit          string                           `json:"commit,omitempty"`
	Error           string                           `json:"error,omitempty"`
	Usage           *workflow.TokenUsage             `json:"usage"`
	Inputs          map[string]string                `json:"inputs,omitempty"`
	UpstreamReports []workflow.VerificationReportRef `json:"upstream_reports,omitempty"`
	Outputs         map[string]string                `json:"outputs,omitempty"`
	Executor        string                           `json:"executor"`
}
type taskTree struct {
	Task    string                    `json:"task_id"`
	Spec    workspace.WorktreeSpec    `json:"spec"`
	Base    string                    `json:"base"`
	Head    string                    `json:"head"`
	Refs    []workspace.CheckpointRef `json:"refs"`
	Active  []string                  `json:"active_chain"`
	Cleaned bool                      `json:"cleaned,omitempty"`
}
type taskResult struct {
	Version int                `json:"version,omitempty"`
	Body    *storage.ResultRef `json:"body,omitempty"`

	Source              int                              `json:"source"`
	Commit              string                           `json:"commit"`
	Key                 string                           `json:"input_sha256"`
	Artifacts           map[string]string                `json:"artifacts,omitempty"`
	Reports             []workflow.VerificationReportRef `json:"reports,omitempty"`
	Approval            string                           `json:"approval,omitempty"`
	PendingRevalidation bool                             `json:"pending_revalidation,omitempty"`
	RetentionID         int                              `json:"retention_id,omitempty"`
	Candidates          []string                         `json:"candidates,omitempty"`
}
type taskRequest struct {
	Mode     workflow.ExecutionMode `json:"mode"`
	Feedback string                 `json:"feedback"`
	Retry    string                 `json:"retry,omitempty"`
}
type checkRecord struct {
	Scope  string                          `json:"scope_sha256,omitempty"`
	Task   string                          `json:"task_id"`
	ID     string                          `json:"id"`
	Commit string                          `json:"commit"`
	Reason string                          `json:"reason"`
	Passed *bool                           `json:"passed"`
	Report *workflow.VerificationReportRef `json:"report,omitempty"`
}
type taskStatus struct {
	Observed    bool      `json:"observed,omitempty"`
	State       string    `json:"state"`
	Wait        string    `json:"wait_reason,omitempty"`
	BlockedBy   []string  `json:"blocked_by,omitempty"`
	Ready       time.Time `json:"ready_at,omitzero"`
	Started     time.Time `json:"started_at,omitzero"`
	Finished    time.Time `json:"finished_at,omitzero"`
	Reused      bool      `json:"reused,omitempty"`
	Disposition string    `json:"disposition,omitempty"`
	RetentionID int       `json:"retention_id,omitempty"`
}
type planView struct {
	Versions     map[string][]taskResult `json:"versions,omitempty"`
	DeliveryMode string                  `json:"delivery_mode,omitempty"`

	RoleVersion   int                         `json:"role_version,omitempty"`
	Contracts     map[string]string           `json:"role_contracts,omitempty"`
	WeakExecutor  string                      `json:"allow_weak_isolation,omitempty"`
	NodeCount     int                         `json:"node_count"`
	ReworkCount   int                         `json:"rework_count"`
	Schedule      []map[string]*taskStatus    `json:"schedule_history,omitempty"`
	Nodes         map[string]*taskStatus      `json:"nodes,omitempty"`
	ResumeCount   int                         `json:"resume_count,omitempty"`
	Challenges    []roleadapter.PlanChallenge `json:"challenges,omitempty"`
	RequireLive   bool                        `json:"require_live_verified"`
	Invalidated   []string                    `json:"invalidated,omitempty"`
	ActiveLock    bool                        `json:"active_lock"`
	Usage         workflow.ExecutorTokenTotal `json:"executor_usage"`
	CheckCoverage map[string]coverage         `json:"coverage,omitempty"`
	Requirement   string                      `json:"requirement,omitempty"`
	DirtyCount    int                         `json:"main_repo_dirty_count"`

	ID         string                         `json:"run_id"`
	Graph      string                         `json:"graph_version"`
	Schema     int                            `json:"storage_schema_version"`
	Status     workflow.Status                `json:"status"`
	Base       string                         `json:"base_commit"`
	Dirty      bool                           `json:"main_repo_dirty_at_start"`
	Revision   int                            `json:"revision"`
	Groups     [][]string                     `json:"groups"`
	Bindings   map[string]taskBinding         `json:"bindings"`
	Attempts   []taskAttempt                  `json:"attempts"`
	Used       map[string]workflow.TaskBudget `json:"used"`
	Results    map[string]taskResult          `json:"results"`
	Trees      []taskTree                     `json:"worktrees"`
	Checks     []checkRecord                  `json:"checks"`
	Retentions []retentionRecord              `json:"retentions,omitempty"`
	Events     []string                       `json:"events"`
	Interrupt  *planPause                     `json:"interrupt"`
	Delivery   *workflow.DeliverySummary      `json:"delivery,omitempty"`
	Limits     []string                       `json:"limitations"`
}
type taskBinding struct {
	Plugin          string                 `json:"plugin_version,omitempty"`
	Digest          string                 `json:"config_sha256"`
	Preset          string                 `json:"preset_sha256"`
	Executor        string                 `json:"executor"`
	Instance        string                 `json:"instance,omitempty"`
	Simulated       bool                   `json:"simulated"`
	Resolution      *resolution            `json:"resolution"`
	Resources       string                 `json:"assembly_digest,omitempty"`
	Skills          []string               `json:"temporary_skills,omitempty"`
	PinnedResources []workflow.ResourceRef `json:"pinned_resources,omitempty"`
	Resume          bool                   `json:"session_resume"`
	CLI             string                 `json:"cli_version"`
}
type planState struct {
	GlobalPermissions permission.Profile `json:"global_permissions,omitempty"`
	planView
	Repo             string
	Plan             workflow.TaskPlan
	ConfigHistory    []workflow.VerifierConfig `json:"verification_history,omitempty"`
	History          []workflow.TaskPlan
	Config           workflow.VerifierConfig
	Proxy            *executor.ProxyConfig
	Requests         map[string]workflow.RunRequest
	Retired          []workflow.RunRequest
	Sessions         map[string]workflow.SessionRef
	Pending          map[string]taskRequest
	Consecutive      map[string]int
	Origins          map[string]builderOrigin `json:"origins,omitempty"`
	FailedRetentions map[string]bool          `json:"failed_retentions,omitempty"`
	Started          time.Time
	Deadline         time.Time
	InFlight         string
}
type planRun struct {
	application
	store, tasks *storage.Store
	dir          string
	graph        *workflow.TaskGraph
	state        planState
	mu           sync.Mutex
}

func fingerprint(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (s *planState) updateCounters() {
	s.NodeCount = len(s.Plan.Tasks)
	s.ReworkCount = 0
	for _, a := range s.Attempts {
		if a.Mode == "verify_repair" || a.Mode == "review_repair" {
			s.ReworkCount++
		}
	}
}

func (r *planRun) save() error {
	r.state.updateCounters()
	s := &r.state
	s.Invalidated = nil
	for _, task := range s.Plan.Tasks {
		for target := range s.Pending {
			if task.ID == target || r.graph.Ancestors[task.ID][target] {
				s.Invalidated = append(s.Invalidated, task.ID)
				break
			}
		}
	}
	s.Schema = storage.StaticSchema
	if s.Versions == nil {
		s.Versions = map[string][]taskResult{}
	}
	for id, res := range s.Results {
		if res.Version != 0 || res.Key == "" || res.PendingRevalidation {
			continue
		}
		res.Version = len(s.Versions[id]) + 1
		s.Versions[id] = append(s.Versions[id], res)
		s.Results[id] = res
	}
	h := storage.PlanHeader{RunID: s.ID, Schema: s.Schema, StartedAt: s.Started, Status: s.Status}
	for _, t := range s.Plan.Tasks {
		if req, ok := s.Requests[t.ID]; ok {
			h.Selections = append(h.Selections, req.ExecutorSelection)
		}
	}
	return r.store.SavePlan(h, s)
}

func (r *planRun) pause(kind, task, reason, commit string) {
	r.state.Status = workflow.StatusInterrupted
	r.state.Interrupt = &planPause{newID(), kind, task, reason, commit}
}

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
	return p, err
}

func onlyFlags(flags *flag.FlagSet, names ...string) error {
	var err error
	flags.Visit(func(f *flag.Flag) {
		if err == nil && !slices.Contains(names, f.Name) {
			err = fmt.Errorf("--%s is not applicable to a task plan", f.Name)
		}
	})
	return err
}

func (app application) planCommand(ctx context.Context, cmd string, f *flag.FlagSet, store *storage.Store, out, stderr io.Writer) int {
	fail := func(err error) int {
		return commandError(out, stderr, executorErrorCode(err, "task_plan"), err.Error())
	}
	id := flagValue[string](f, "run-id")
	if id == "" && cmd == "run" && !flagWasSet(f, "run-id") {
		id = newID()
	}
	dir, err := store.CandidateRunDir(id)
	if err != nil {
		return fail(err)
	}
	tasks, err := storage.New(filepath.Join(dir, "tasks"), storage.PlanGraph)
	if err != nil {
		return fail(err)
	}
	r := &planRun{application: app, store: store, tasks: tasks, dir: dir}
	s := &r.state
	dry := flagValue[bool](f, "dry-run")
	timeout := flagValue[time.Duration](f, "timeout")
	if timeout < 0 {
		return fail(errors.New("timeout must be non-negative"))
	}
	ctx, cancel := executionContext(ctx, timeout)
	defer cancel()
	if cmd == "run" {
		if err = r.initialize(ctx, id, f, timeout); err != nil {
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
			if s.Revision == 0 {
				if err = r.save(); err != nil {
					return fail(err)
				}
			} else if err = r.pin(ctx, f); err != nil {
				return fail(err)
			}
		}
	} else {
		readOnly := cmd == "cancel" || cmd == "status" || cmd == "runs verification" || cmd == "runs diff" || cmd == "runs checkpoints"
		if !readOnly {
			h, err := store.ReadPlan(id)
			if err != nil {
				return fail(err)
			}
			if h.Schema != storage.StaticSchema {
				return fail(errors.New("read-only historical run: use matching original CLI and state root"))
			}
			lock, err := store.LockRun(id)
			if err != nil {
				return fail(err)
			}
			defer lock.Close()
		}
		h, err := store.ReadPlan(id)
		if err != nil {
			return fail(err)
		}
		if err = json.Unmarshal(h.State, s); err != nil {
			return fail(err)
		}
		if s.ID != id || s.Status != h.Status || s.Graph != h.Graph || s.Schema != h.Schema || (!readOnly && h.Schema != storage.StaticSchema) {
			return fail(errors.New("inconsistent task run header"))
		}
		if cmd == "cancel" {
			if err = r.cancel(flagValue[int](f, "graph"), flagValue[string](f, "target"), flagValue[int](f, "attempt")); err != nil {
				return fail(err)
			}
			return reportJSON(out, stderr, map[string]any{"requested": true})
		}
		if s.RoleVersion != 0 && !readOnly && (workflow.RoleContracts(s.RoleVersion) == nil || fingerprint(s.Contracts) != fingerprint(workflow.RoleContracts(s.RoleVersion))) {
			return fail(errors.New("role contract version mismatch"))
		}
		if s.Revision > 0 {
			r.graph, err = s.Plan.Compile(s.Config.Commands)
			if err != nil {
				return fail(err)
			}
			if len(s.Config.Commands) > 0 && s.Config.Validate(workflow.RoleModeCommand) != nil || fingerprint(s.Groups) != fingerprint(r.waves()) {
				return fail(errors.New("inconsistent plan bindings"))
			}
		} else {
			r.graph = &workflow.TaskGraph{}
		}
		if cmd == "status" && flagWasSet(f, "result") {
			return r.readResult(f, out, stderr)
		}
		if cmd == "resume" && !flagValue[bool](f, "abort") && !flagWasSet(f, "verify-spec") {
			if err = verifier.CheckInputs(s.Config.Commands); err != nil {
				return fail(err)
			}
		}
		if cmd != "status" {
			proceed, err := r.respond(ctx, cmd, f)
			if err != nil {
				return fail(err)
			}
			if proceed {
				cmd = "execute"
				s.ResumeCount++
			}
		}
	}
	execute := !dry && s.Revision > 0 && (cmd == "run" || cmd == "execute")
	if cmd == "run" || cmd == "execute" {
		guard, budgetErr := resolveCommandDispatchBudget(f, filepath.Join(dir, "dispatch-budget.json"), "plan:"+id, true)
		if budgetErr != nil {
			return fail(budgetErr)
		}
		if guard != nil {
			r.dispatchBudget = guard
			ctx = dispatchbudget.WithGuard(ctx, guard)
		}
	}
	if execute {
		if !s.Deadline.IsZero() {
			var stop context.CancelFunc
			ctx, stop = context.WithDeadline(ctx, s.Deadline)
			defer stop()
		}
		s.Status = workflow.StatusRunning
		if err = r.save(); err != nil {
			return fail(err)
		}
		if err = r.advance(ctx); err != nil {
			s.Status = workflow.StatusFailed
			s.Interrupt = nil
			if errors.Is(err, context.DeadlineExceeded) {
				s.Status = workflow.StatusTimedOut
			}
			if errors.Is(err, context.Canceled) {
				s.Status = workflow.StatusCanceled
			}
			s.Events = append(s.Events, err.Error())
		}
		if saveErr := r.save(); saveErr != nil {
			return fail(saveErr)
		}
	}
	if cmd == "runs verification" || cmd == "runs diff" {
		return r.evidence(ctx, cmd, f, out, stderr)
	}
	s.updateCounters()
	s.Usage = storage.PlanUsage(s.usageRecords())
	unifiedUsage := buildTaskPlanUsageSummary(s.ID, s.Attempts, s.Bindings)
	costReport, costErr := loadAndEstimateCost(flagValue[string](f, "rates"), unifiedUsage)
	if costErr != nil {
		return fail(costErr)
	}
	if cmd == "status" {
		s.ActiveLock, err = store.PlanActive(id)
		if err != nil {
			return fail(err)
		}
	}
	mode := "task_plan"
	if dry {
		mode = "dry_run"
	}
	result := struct {
		planView
		Mode            string                                 `json:"mode"`
		OK              bool                                   `json:"ok"`
		Plan            workflow.TaskPlan                      `json:"plan"`
		Resources       map[string]taskResources               `json:"task_resources,omitempty"`
		UsageByTask     map[string]workflow.ExecutorTokenTotal `json:"usage_by_task,omitempty"`
		UsageByExecutor map[string]workflow.ExecutorTokenTotal `json:"usage_by_executor,omitempty"`
		UsageSummary    *usage.Summary                         `json:"usage_summary,omitempty"`
		CostReport      *usage.CostReport                      `json:"cost_report,omitempty"`
	}{planView: s.planView, Mode: mode, OK: dry || s.Status == workflow.StatusCompleted, Plan: s.Plan,
		Resources: s.resourceSummary(), UsageByTask: groupUsage(s.Attempts, func(a taskAttempt) string { return a.Task }),
		UsageByExecutor: groupUsage(s.Attempts, func(a taskAttempt) string { return a.Executor }),
		UsageSummary:    &unifiedUsage, CostReport: costReport}
	// System instructions are private launch data, not review context.
	result.Plan.Tasks = slices.Clone(result.Plan.Tasks)
	for i := range result.Plan.Tasks {
		result.Plan.Tasks[i].Instructions = ""
	}
	if !writeJSON(out, stderr, result) {
		return 1
	}
	if !execute {
		if cmd == "resume" && s.Status == workflow.StatusAborted {
			return 2
		}
		if (cmd == "run" || cmd == "resume") && s.Status == workflow.StatusInterrupted && !dry {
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

func (r *planRun) initialize(ctx context.Context, id string, f *flag.FlagSet, timeout time.Duration) error {
	external := flagValue[string](f, "plan") == "external"
	allowed := []string{"allow-weak-isolation", "plan", "run-id", "state-dir", "plugins-dir", "workspace", "dry-run", "verify-spec", "verify-timeout", "require-live-verified", "timeout", "max-live-turns", "executor-max-turns", "budget-ledger"}
	if !flagWasSet(f, "plan") {
		allowed = append(allowed, "executor", "task", "task-id", "workspace-mode")
	}
	if external {
		allowed = append(allowed, "task", "resources-dir")
	} else {
		allowed = append(allowed, "instances-dir", "resources-dir", "config", "run-skills-dir")
	}
	if err := onlyFlags(f, allowed...); err != nil {
		return err
	}
	cfg, err := readVerifierConfig(f, workflow.RoleModeCommand)
	if err != nil {
		return err
	}
	if external && len(cfg.Commands) == 0 {
		return errors.New("a trusted --verify-spec is required")
	}
	if _, err = os.Lstat(r.dir); !os.IsNotExist(err) {
		return fmt.Errorf("run directory already exists or inaccessible: %s", r.dir)
	}
	var repo workspace.RepoInfo
	if path := flagValue[string](f, "workspace"); path != "" {
		if path, err = filepath.Abs(path); err != nil {
			return err
		}
		if err = isolation.ValidateNonOverlappingDirs(path, r.dir); err != nil {
			return err
		}
		repo, err = workspace.InspectRepo(ctx, path)
		if err != nil {
			return err
		}
		if repo.IsGitRepo {
			if err = isolation.ValidateNonOverlappingDirs(repo.RepoRoot, r.dir); err != nil {
				return err
			}
		}
		if !repo.IsGitRepo {
			repo.RepoRoot = path
		}
	}
	if external && !repo.IsGitRepo {
		return errors.New("engineering delivery needs a Git workspace")
	}
	s := &r.state
	s.planView = planView{
		RoleVersion: workflow.RoleVersion, Contracts: workflow.RoleContracts(workflow.RoleVersion),
		WeakExecutor: flagValue[string](f, "allow-weak-isolation"),
		ID:           id, Graph: storage.StaticGraph, Schema: storage.StaticSchema, DeliveryMode: "engineering", Status: "ready",
		Base: repo.BaseCommit, Dirty: repo.MainRepoDirtyAtStart, DirtyCount: repo.MainRepoDirtyCount,
		Bindings: map[string]taskBinding{}, Results: map[string]taskResult{}, Used: map[string]workflow.TaskBudget{},
		CheckCoverage: map[string]coverage{}, RequireLive: flagValue[bool](f, "require-live-verified"),
		Limits: []string{
			"Trusted workspace only. Private HOME does not prevent external reads.",
			"File reads and network access may expose data. Model turns do not measure HTTP requests.",
			"Git-bound command verification restricts writes on macOS. See report for effective boundary.",
		},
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
		s.Requirement = flagValue[string](f, "task")
		if strings.TrimSpace(s.Requirement) == "" {
			return errors.New("--plan external requires --task")
		}
		r.pause("plan_required", "", s.Requirement, s.Base)
		return nil
	}
	return r.selectTasks(ctx, flagValue[string](f, "plan"), f)
}

func (r *planRun) selectTasks(ctx context.Context, name string, f *flag.FlagSet) error {
	s := &r.state
	p, err := readTaskPlan(name)
	if name == "" && !flagWasSet(f, "plan") {
		p, err = r.shorthand(f)
	}
	if err != nil {
		return err
	}
	r.graph, err = p.Compile(s.Config.Commands)
	if err != nil {
		return err
	}
	s.Plan, s.Revision = p, 1
	if r.graph.Final == "" {
		s.DeliveryMode = "ordinary"
	}
	if err = r.validateWorkspaces(); err != nil {
		return err
	}
	globals, _, err := r.loadRuntimeConfig(f)
	if err != nil {
		return err
	}
	s.Proxy = globals.Proxy
	s.GlobalPermissions = globals.Permissions

	for _, t := range p.Tasks {
		if !t.Dispatch() {
			continue
		}
		if err = r.resolveTask(ctx, t, f, globals, false); err != nil {
			return fmt.Errorf("builder %s: %w", t.ID, err)
		}
	}
	for name := range p.ExecutorLimits {
		if !slices.ContainsFunc(p.Tasks, func(t workflow.PlanTask) bool { return s.Bindings[t.ID].Executor == name }) {
			return fmt.Errorf("unknown executor limit %q", name)
		}
	}
	s.Groups = r.waves()
	return nil
}

func (r *planRun) pin(ctx context.Context, f *flag.FlagSet) error {
	for _, t := range r.state.Plan.Tasks {
		if !t.Dispatch() {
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
	app.resolved = &resolution{WorkspaceMode: workflow.WorkspaceModeWorktree}
	s := &r.state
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
	var mcpTransports []string
	if len(t.ResourceRefs) > 0 || input.MCPFile != "" {
		resStore, storeErr := openResourceStore(f)
		if storeErr != nil {
			return storeErr
		}
		var cleanupStage func()
		input, pinnedRefs, mcpTransports, cleanupStage, err = resolveAndStageResourceRefs(ctx, resStore, t.ResourceRefs, expectedPinned, input)
		if err != nil {
			return err
		}
		defer cleanupStage()
	}
	if publish {
		req := s.Requests[t.ID]
		if name != req.ExecutorSelection.Builder || fingerprint(def) != s.Bindings[t.ID].Preset {
			return errors.New("instance changed after preflight")
		}
		lock, err := r.tasks.CreateRun(req.RunID)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err = app.prepareRunAssembly(r.tasks, &req, base, input); err != nil {
			return err
		}
		s.Requests[t.ID] = req
		return nil
	}
	if t.RequireResume && (!reg.Capabilities.SessionResume || s.Plan.Repair.ResumeRounds == 0) {
		return errors.New("required session continuation unavailable")
	}
	req := workflow.RunRequest{RunID: t.ID, TaskID: t.ID, Requirement: t.Task, Workspace: s.Repo, WorkspaceMode: workflow.WorkspaceModeWorktree, RoleModes: workflow.DefaultRoleModes(), ExecutorSelection: workflow.ExecutorSelection{Builder: name, BuilderInstance: t.Instance}}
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
	if !flagWasSet(f, "plan") && flagWasSet(f, "executor") {
		opts = f
	}
	if err = app.configureBuilder(ctx, &req, globals, def, opts, base, input, t.Permissions); err != nil {
		return err
	}
	if t.Plain() && t.Workspace != "direct" {
		req.Workspace = filepath.Join(r.dir, "scratch", req.RunID)
	}
	if err = app.checkTaskAuditAdmission(ctx, t.ID, reg, req.BuilderConfig, req.BuilderAuth, t.RequireResume, input, base, mcpTransports); err != nil {
		return err
	}
	if _, err = app.selectedBuilder(req); err != nil {
		return err
	}
	if err = app.verifyBuilderEnvironment(ctx, req); err != nil {
		return err
	}
	dir, err := r.tasks.CandidateRunDir(req.RunID)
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
		branch := r.branchID(t.ID, generation)
		planned, err := workspace.PlanWorktree(ctx, s.Repo, filepath.Join(r.dir, "trees", branch), branch, s.Base)
		if err != nil {
			return err
		}
		req.Workspace = planned.WorktreePath
	}
	if err = validateLayout(reg, req, dir, 1, "env-001"); err != nil {
		return err
	}
	for k, v := range app.resolved.Effective {
		if v.Source == "flag" {
			v.Source = "task"
			app.resolved.Effective[k] = v
		}
	}
	s.Bindings[t.ID] = taskBinding{
		Executor: name, Instance: t.Instance, Simulated: reg.Simulated, Resume: reg.Capabilities.SessionResume,
		Resources: req.BuilderResources.AssemblyDigest, Resolution: app.resolved, Skills: t.Skills,
		PinnedResources: pinnedRefs,
		CLI:             req.BuilderCLIVersion.Normalized, Preset: fingerprint(def), Plugin: req.BuilderPlugin.PluginVersion,
		Digest: fingerprint([]any{req.BuilderConfig, req.BuilderAuth, req.BuilderCLIVersion, req.BuilderPlugin, req.BuilderPolicy, s.Proxy}),
	}
	s.Requests[t.ID] = req
	return nil
}
func (r *planRun) branchID(task string, generation int) string {
	return "plan-" + fingerprint([]string{r.state.ID, task, fmt.Sprint(generation)})[:24]
}

func (s *planState) usageRecords() []*workflow.TokenUsage {
	records := make([]*workflow.TokenUsage, len(s.Attempts))
	for i, a := range s.Attempts {
		records[i] = a.Usage
	}
	return records
}

type taskResources struct {
	Rules           []string               `json:"rules,omitempty"`
	Instructions    bool                   `json:"instructions,omitempty"`
	Skills          []string               `json:"skills,omitempty"`
	MCPServers      []string               `json:"mcp_servers,omitempty"`
	PinnedResources []workflow.ResourceRef `json:"pinned_resources,omitempty"`
}

// Report only pinned, enabled names. Do not expose MCP argv, credentials or skill files.
func (s *planState) resourceSummary() map[string]taskResources {
	summary := make(map[string]taskResources)
	for id, binding := range s.Bindings {
		res := s.Requests[id].BuilderResources
		var item taskResources
		item.Instructions = res.InstructionsDigest != ""
		for path := range res.RuleDigests {
			item.Rules = append(item.Rules, path)
		}
		slices.Sort(item.Rules)
		for path := range res.SkillDigests {
			if name, ok := strings.CutSuffix(path, "/SKILL.md"); ok && !strings.Contains(name, "/") {
				item.Skills = append(item.Skills, name)
			}
		}
		slices.Sort(item.Skills)
		if res.MCPEnabled {
			item.MCPServers = res.MCPServerNames
		}
		item.PinnedResources = binding.PinnedResources
		if item.Instructions || len(item.Rules)+len(item.Skills)+len(item.MCPServers)+len(item.PinnedResources) > 0 {
			summary[id] = item
		}
	}
	return summary
}

func groupUsage(attempts []taskAttempt, key func(taskAttempt) string) map[string]workflow.ExecutorTokenTotal {
	groups := make(map[string][]*workflow.TokenUsage)
	for _, attempt := range attempts {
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
