package orchestration

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

type PlanPause struct {
	ID     string `json:"interrupt_id"`
	Kind   string `json:"kind"`
	Task   string `json:"task_id"`
	Reason string `json:"reason"`
	Commit string `json:"commit,omitempty"`
}
type TaskAttempt struct {
	EnvID       string                        `json:"session_env_id,omitempty"`
	Fault       workflow.FaultCategory        `json:"fault_category,omitempty"`
	Version     int                           `json:"result_version,omitempty"`
	Publication string                        `json:"publication_sha256,omitempty"`
	Prepared    *workspace.PreparedCheckpoint `json:"prepared_checkpoint,omitempty"`
	GitGuard    string                        `json:"git_guard_sha256,omitempty"`
	Step        string                        `json:"step_id,omitempty"`
	Charge      string                        `json:"reservation_id,omitempty"`
	Tree        string                        `json:"worktree_id,omitempty"`
	Disposition string                        `json:"disposition,omitempty"`
	ReplaySafe  bool                          `json:"replay_safe,omitempty"`
	Resolution  string                        `json:"resolution,omitempty"`

	Blocked bool   `json:"not_dispatched,omitempty"`
	Round   int    `json:"round,omitempty"`
	Reason  string `json:"round_reason,omitempty"`
	Retry   string `json:"retry_reason,omitempty"`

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
type TaskTree struct {
	// Graph/Task identify the creator. These fields track the current lease.
	BoundGraph int                       `json:"bound_graph,omitempty"`
	BoundTask  string                    `json:"bound_task,omitempty"`
	Graph      int                       `json:"graph_id,omitempty"`
	Task       string                    `json:"task_id"`
	Spec       workspace.WorktreeSpec    `json:"spec"`
	Base       string                    `json:"base"`
	Head       string                    `json:"head"`
	Refs       []workspace.CheckpointRef `json:"refs"`
	Active     []string                  `json:"active_chain"`
	Cleaned    bool                      `json:"cleaned,omitempty"`
}
type TaskResult struct {
	Recovery int                `json:"recovered_from,omitempty"`
	Verdict  string             `json:"verdict,omitempty"`
	Version  int                `json:"version,omitempty"`
	Body     *storage.ResultRef `json:"body,omitempty"`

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
type TaskRequest struct {
	RetryOf  int                    `json:"retry_of,omitempty"`
	Mode     workflow.ExecutionMode `json:"mode"`
	Feedback string                 `json:"feedback"`
	Retry    string                 `json:"retry,omitempty"`
}
type CheckRecord struct {
	Category   string `json:"failure_category,omitempty"`
	FailureKey string `json:"failure_fingerprint,omitempty"`
	Action     string `json:"repair_action,omitempty"`

	Revoked bool                            `json:"revoked,omitempty"`
	Graph   int                             `json:"graph_id,omitempty"`
	Scope   string                          `json:"scope_sha256,omitempty"`
	Task    string                          `json:"task_id"`
	ID      string                          `json:"id"`
	Commit  string                          `json:"commit"`
	Reason  string                          `json:"reason"`
	Passed  *bool                           `json:"passed"`
	Report  *workflow.VerificationReportRef `json:"report,omitempty"`
}
type TaskStatus struct {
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

// TimeLimits is pinned once for all graphs, including external plans.
// A nil record retains the policy of Runs created before this feature.
type TimeLimits struct {
	RunMs         int64 `json:"run_ms"`
	BuilderMs     int64 `json:"builder_ms"`
	IdleMs        int64 `json:"idle_ms"`
	IdleOverride  bool  `json:"idle_override,omitempty"`
	ExcludePauses bool  `json:"exclude_pauses,omitempty"`
}

type PlanView struct {
	TimeLimits         *TimeLimits              `json:"time_limits,omitempty"`
	LastDispatchBudget *dispatchbudget.Snapshot `json:"last_dispatch_budget,omitempty"`

	Recoveries   []RecoveryRecord    `json:"recoveries,omitempty"`
	CrashAborted bool                `json:"crash_aborted,omitempty"`
	Error        *workflow.ErrorInfo `json:"error,omitempty"`
	GraphStatus  string              `json:"graph_status,omitempty"`
	Replans      int                 `json:"replans,omitempty"`
	Hold         bool                `json:"hold,omitempty"`

	Versions     map[string][]TaskResult `json:"versions,omitempty"`
	DeliveryMode string                  `json:"delivery_mode,omitempty"`

	RoleVersion   int                         `json:"role_version,omitempty"`
	Contracts     map[string]string           `json:"role_contracts,omitempty"`
	WeakExecutor  string                      `json:"allow_weak_isolation,omitempty"`
	NodeCount     int                         `json:"node_count"`
	ReworkCount   int                         `json:"rework_count"`
	Schedule      []map[string]*TaskStatus    `json:"schedule_history,omitempty"`
	Nodes         map[string]*TaskStatus      `json:"nodes,omitempty"`
	ResumeCount   int                         `json:"resume_count,omitempty"`
	Challenges    []roleadapter.PlanChallenge `json:"challenges,omitempty"`
	RequireLive   bool                        `json:"require_live_verified"`
	Invalidated   []string                    `json:"invalidated,omitempty"`
	ActiveLock    bool                        `json:"active_lock"`
	Usage         workflow.ExecutorTokenTotal `json:"executor_usage"`
	CheckCoverage map[string]Coverage         `json:"coverage,omitempty"`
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
	Bindings   map[string]TaskBinding         `json:"bindings"`
	Attempts   []TaskAttempt                  `json:"attempts"`
	Used       map[string]workflow.TaskBudget `json:"used"`
	Results    map[string]TaskResult          `json:"results"`
	Trees      []TaskTree                     `json:"worktrees"`
	Checks     []CheckRecord                  `json:"checks"`
	Retentions []RetentionRecord              `json:"retentions,omitempty"`
	Events     []string                       `json:"events"`
	Interrupt  *PlanPause                     `json:"interrupt"`
	Delivery   *workflow.DeliverySummary      `json:"delivery,omitempty"`
	Limits     []string                       `json:"limitations"`
}
type TaskBinding struct {
	Plugin          string                 `json:"plugin_version,omitempty"`
	Digest          string                 `json:"config_sha256"`
	Preset          string                 `json:"preset_sha256"`
	Executor        string                 `json:"executor"`
	Instance        string                 `json:"instance,omitempty"`
	Simulated       bool                   `json:"simulated"`
	Resolution      *Resolution            `json:"resolution"`
	Resources       string                 `json:"assembly_digest,omitempty"`
	Skills          []string               `json:"temporary_skills,omitempty"`
	PinnedResources []workflow.ResourceRef `json:"pinned_resources,omitempty"`
	Resume          bool                   `json:"session_resume"`
	CLI             string                 `json:"cli_version"`
}
type PlanState struct {
	Waiting     []PlanPause            `json:"waiting_interrupts,omitempty"`
	Archives    []Archive              `json:"archives,omitempty"`
	Budget      *dispatchbudget.Config `json:"budget,omitempty"`
	BudgetFloor int                    `json:"budget_floor,omitempty"`
	Continued   map[string]int         `json:"continued,omitempty"`

	GlobalPermissions permission.Profile `json:"global_permissions,omitempty"`
	PlanView
	Repo             string
	Plan             workflow.TaskPlan
	Config           workflow.VerifierConfig
	Proxy            *executor.ProxyConfig
	Requests         map[string]workflow.RunRequest
	Sessions         map[string]workflow.SessionRef
	Pending          map[string]TaskRequest
	Consecutive      map[string]int
	Origins          map[string]BuilderOrigin `json:"origins,omitempty"`
	FailedRetentions map[string]bool          `json:"failed_retentions,omitempty"`
	Started          time.Time
	Deadline         time.Time
	PausedAt         time.Time `json:"paused_at,omitzero"`
	Backoff          time.Duration
	InFlight         string
}
type Run struct {
	// Transient gate for explicit verification-only resumes. No executor may launch.
	VerifyOnly   bool
	Store, Tasks *storage.Store
	Dir          string
	DAG          *workflow.TaskGraph
	Record       PlanState
	mu           sync.Mutex
	saveErr      error
	settling     bool
	Prepare      func(context.Context, workflow.RunRequest, string, int, string) (*roleadapter.BuilderExecutorAdapter, error)
	CanContinue  func(context.Context, workflow.RunRequest) bool
}

func Fingerprint(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (s *PlanState) UpdateCounters() {
	if storage.IsStaticSchema(s.Schema) && (s.Revision == 0 || s.Revision > len(s.Archives)) {
		s.GraphStatus = string(s.Status)
		if s.Interrupt != nil && s.Interrupt.Kind == "graph_complete" {
			s.GraphStatus = "completed"
		}
		if s.Interrupt != nil && s.Interrupt.Kind == "graph_stopped" {
			s.GraphStatus = "canceled"
		}
	}
	s.NodeCount = len(s.Plan.Tasks)
	s.ReworkCount = 0
	for _, a := range s.Attempts {
		if !a.Blocked && (a.Mode == "verify_repair" || a.Mode == "review_repair") {
			s.ReworkCount++
		}
	}
}

// The caller owns the Run lock and (while scheduling) the scheduler mutex.
// A failed directory sync may follow a successful rename. Never flush another
// in-memory copy, including one from a sibling that was already executing.
func (r *Run) Save() error {
	return r.persist(true)
}

// Recovery may persist evidence, but must never manufacture a new version
// from an unversioned entry in the cache read from disk.
func (r *Run) persist(publish bool) error {
	if r.saveErr != nil {
		return r.saveErr
	}
	if err := r.save(publish); err != nil {
		h, readErr := r.Store.ReadPlan(r.Record.ID)
		var disk PlanState
		if readErr == nil {
			readErr = json.Unmarshal(h.State, &disk)
		}
		switch {
		case readErr != nil:
			r.saveErr = fmt.Errorf("save failed: %w (read back: %v)", err, readErr)
		case h.Schema != storage.StaticSchema || disk.ID != h.RunID || disk.Schema != h.Schema || disk.Graph != h.Graph || disk.Status != h.Status:
			r.saveErr = fmt.Errorf("save failed: %w (inconsistent persisted header)", err)
		default:
			r.saveErr = fmt.Errorf("save failed: %w (intended state visible: %t)", err, Fingerprint(disk) == Fingerprint(r.Record))
		}
	}
	return r.saveErr
}

// Explicit --timeout deadlines retain their wall-clock semantics.
func (s *PlanState) ResumeClock(now time.Time) {
	if s.TimeLimits != nil && s.TimeLimits.ExcludePauses && !s.PausedAt.IsZero() && !s.Deadline.IsZero() {
		if now.After(s.PausedAt) {
			s.Deadline = s.Deadline.Add(now.Sub(s.PausedAt))
		}
		s.PausedAt = time.Time{}
	}
}

func (r *Run) save(publish bool) error {
	r.Record.UpdateCounters()
	s := &r.Record
	if s.TimeLimits != nil && s.TimeLimits.ExcludePauses && s.Interrupt != nil && s.PausedAt.IsZero() &&
		(s.Status == workflow.StatusInterrupted || s.Status == workflow.StatusPausedLimit) {
		// A parallel sibling may still be consuming execution time.
		waiting := true
		for _, node := range s.Nodes {
			if node != nil && (node.State == "running" || node.State == "verifying") {
				waiting = false
				break
			}
		}
		if waiting {
			s.PausedAt = time.Now().UTC()
		}
	}
	// Revocation outlives the repair request until this exact node has
	// successfully recomputed or revalidated its dependency identities.
	previous := s.Invalidated
	s.Invalidated = nil
	for _, task := range s.Plan.Tasks {
		node := s.Nodes[task.ID]
		invalid := slices.Contains(previous, task.ID) && (node == nil || node.State != "completed")
		for target := range s.Pending {
			if task.ID == target || r.DAG.Ancestors[task.ID][target] {
				invalid = true
				break
			}
		}
		if invalid {
			s.Invalidated = append(s.Invalidated, task.ID)
		}
	}
	if s.Schema != storage.StaticSchema {
		return fmt.Errorf("read-only storage schema %d", s.Schema)
	}
	if s.Versions == nil {
		s.Versions = map[string][]TaskResult{}
	}
	for id, res := range s.Results {
		if !publish || res.Version != 0 || res.Key == "" || res.PendingRevalidation || s.Status == workflow.StatusFailed {
			continue
		}
		res = s.publish(id, res)
		s.Results[id] = res
	}
	h := storage.PlanHeader{RunID: s.ID, Schema: s.Schema, StartedAt: s.Started, Status: s.Status}
	for _, t := range s.Plan.Tasks {
		if req, ok := s.Requests[t.ID]; ok {
			h.Selections = append(h.Selections, req.ExecutorSelection)
		}
	}
	return r.Store.SavePlan(h, s)
}

func (r *Run) Pause(kind, task, reason, commit string) {
	s := &r.Record
	pause := PlanPause{NewID(), kind, task, reason, commit}
	if s.Status == workflow.StatusMaxStepsExceeded {
		return
	}
	if current := s.Interrupt; current != nil && current.Task != task && task != "" && current.Task != "" {
		// A loop requires one graph decision. Keep it last so independent
		// task decisions can be resolved without dispatching any more work.
		last := len(s.Waiting) - 1
		loopQueued := last >= 0 && s.Waiting[last].Kind == "tool_loop"
		if kind == "tool_loop" {
			if current.Kind != "tool_loop" && !loopQueued {
				s.Waiting = append(s.Waiting, pause)
			}
			return
		}
		switch current.Kind {
		case "tool_loop":
			s.Waiting = append(s.Waiting, *current)
		case "plan_challenge", "challenge_evidence_required", "paused_limit", "session_required", "verification_blocked":
			if loopQueued {
				s.Waiting = slices.Insert(s.Waiting, last, pause)
			} else {
				s.Waiting = append(s.Waiting, pause)
			}
			return
		}
	}
	s.showPause(pause)
}

func (s *PlanState) showPause(p PlanPause) {
	s.Status = workflow.StatusInterrupted
	if p.Kind == "paused_limit" {
		s.Status = workflow.StatusPausedLimit
	}
	s.Interrupt = &p
}

// Consume exactly the displayed interrupt. Queued conditions are durable
// but never authorize dispatch until each has its own matching response.
func (s *PlanState) NextPause() bool {
	s.Interrupt = nil
	if len(s.Waiting) == 0 {
		return false
	}
	s.showPause(s.Waiting[0])
	s.Waiting = s.Waiting[1:]
	return true
}

func (r *Run) BranchID(task string, generation int) string {
	return "plan-" + Fingerprint([]string{r.Record.ID, task, fmt.Sprint(generation)})[:24]
}

func (s *PlanState) UsageRecords() []*workflow.TokenUsage {
	records := make([]*workflow.TokenUsage, 0, len(s.Attempts))
	for _, a := range s.Attempts {
		if !a.Blocked {
			records = append(records, a.Usage)
		}
	}
	return records
}

type TaskResources struct {
	Rules           []string               `json:"rules,omitempty"`
	Instructions    bool                   `json:"instructions,omitempty"`
	Skills          []string               `json:"skills,omitempty"`
	MCPServers      []string               `json:"mcp_servers,omitempty"`
	PinnedResources []workflow.ResourceRef `json:"pinned_resources,omitempty"`
}

// Report only pinned, enabled names. Do not expose MCP argv, credentials or skill files.
func (s *PlanState) ResourceSummary() map[string]TaskResources {
	summary := make(map[string]TaskResources)
	for id, binding := range s.Bindings {
		res := s.Requests[id].BuilderResources
		var item TaskResources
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

func NewID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

type PreferenceWarning struct {
	Field     string `json:"field"`
	Source    string `json:"source"`
	Requested string `json:"requested"`
	Reason    string `json:"reason"`
}

type Problem struct {
	Field  string `json:"field"`
	Source string `json:"source,omitempty"`
	Reason string `json:"reason"`
	Hint   string `json:"hint"`
}

type PolicyField struct {
	Value  string `json:"value"`
	Source string `json:"source"`
}
type Resolution struct {
	Permissions   *permission.Snapshot   `json:"effective_permissions,omitempty"`
	PolicyStatus  string                 `json:"policy_status,omitempty"`
	PolicyDigest  string                 `json:"policy_digest,omitempty"`
	Warnings      []PreferenceWarning    `json:"warnings,omitempty"`
	WorkspaceMode workflow.WorkspaceMode `json:"workspace_mode,omitempty"`
	Deferred      []string               `json:"deferred_checks,omitempty"`
	Blocker       *Problem               `json:"blocker,omitempty"`
	Effective     map[string]PolicyField `json:"effective,omitempty"`
	Policy        instance.Policy        `json:"policy"`
	Unchecked     []string               `json:"unchecked"`
}

func (s *PlanState) publish(id string, res TaskResult) TaskResult {
	res.Version = len(s.Versions[id]) + 1
	s.Versions[id] = append(s.Versions[id], res)
	return res
}

func (s *PlanState) round(id, mode string) (int, string) {
	for i := len(s.Attempts) - 1; i >= 0; i-- {
		a := s.Attempts[i]
		if a.Task != id || a.Revision != s.Revision || a.Blocked {
			continue
		}
		if mode == "retry" || mode == "build" {
			return a.Round, a.Reason
		}
		return a.Round + 1, mode
	}
	return 1, mode
}
