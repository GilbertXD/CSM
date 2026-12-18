package orchestration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

// RecoveryEvidence is a live observation. Only the host decision, with its
// observation, is durable. No session data, environment or file bodies here.
type RecoveryEvidence struct {
	Graph         int                      `json:"graph_id"`
	Task          string                   `json:"task_id"`
	Attempt       int                      `json:"attempt_id"`
	Interrupt     string                   `json:"interrupt_id,omitempty"`
	Scene         string                   `json:"scene_sha256"`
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
	Attempts      int                      `json:"reserved_attempts"`
	Limit         int                      `json:"max_attempts"`
	Used          workflow.TaskBudget      `json:"task_used"`
	Ledger        *dispatchbudget.Snapshot `json:"dispatch_budget,omitempty"`
	Session       bool                     `json:"session_available,omitempty"`
	Actions       []string                 `json:"actions"`
	Limits        []string                 `json:"limitations"`
}

type RecoveryRecord struct {
	RecoveryEvidence
	Decision string                   `json:"decision"`
	Summary  string                   `json:"summary"`
	At       time.Time                `json:"decided_at"`
	Pin      *workspace.CheckpointRef `json:"preserved,omitempty"`
	Applied  bool                     `json:"applied"`
}

func (s *PlanState) treeFor(a *TaskAttempt) int {
	return slices.IndexFunc(s.Trees, func(t TaskTree) bool {
		return a.Tree != "" && t.Spec.RunID == a.Tree && !t.Cleaned && t.Spec.RepoRoot == s.Repo && t.BoundGraph == a.Revision && t.BoundTask == a.Task
	})
}

// This also covers a direct or private workspace. Neither permits Git repair.
func (r *Run) inspectWorkspace(ctx context.Context, a *TaskAttempt) (string, []string, error) {
	s := &r.Record
	t := r.DAG.Tasks[a.Task]
	if t.Plain() {
		req := s.Requests[a.Task]
		if t.Workspace != "direct" && !privateScratch(r.Dir, req, false) {
			return "", nil, errors.New("invalid private workspace")
		}
		digest, err := workspace.DirectDigest(ctx, req.Workspace)
		return digest, nil, err
	}
	i := s.treeFor(a)
	if i < 0 || s.Trees[i].Head != a.Base {
		return "", nil, errors.New("no matching active checkpoint")
	}
	tree := s.Trees[i]
	if err := workspace.VerifyCheckpointRefs(ctx, tree.Spec, tree.Refs); err != nil {
		return "", nil, err
	}
	guard, err := workspace.CaptureContinuedState(ctx, tree.Spec, a.Base)
	if err != nil || guard.Evidence() != a.GitGuard && a.Resolution != "rollback" {
		return "", nil, errors.New("Git identity, history or protected refs changed since launch")
	}
	return workspace.InspectEdits(ctx, tree.Spec, a.Base)
}

func (r *Run) InspectRecovery(ctx context.Context) *RecoveryEvidence {
	s := &r.Record
	paused := s.Status == workflow.StatusInterrupted && s.Interrupt != nil && s.Interrupt.Kind == "uncertain_effects"
	if !paused && s.Status != workflow.StatusRunning && s.Status != workflow.StatusFailed {
		return nil
	}
	a := s.Unresolved()
	if a == nil {
		return nil
	}
	e := &RecoveryEvidence{Graph: s.Revision, Task: a.Task, Attempt: a.ID, Base: a.Base, Version: s.Results[a.Task].Version, Error: a.Error, Receipt: "unknown", Disposition: a.Disposition, Attempts: len(s.Attempts), Limit: s.Plan.Budgets.Run.MaxAttempts, Used: s.Used[a.Task], Workspace: "worktree", Actions: []string{"abort"}, Limits: []string{"External effects are unknown. Check them independently. Git recovery affects managed files only."}}
	if paused {
		e.Interrupt = s.Interrupt.ID
	}
	t, exists := r.DAG.Tasks[a.Task]
	req := s.Requests[a.Task]
	if t.Plain() {
		e.Workspace = t.Workspace
		if e.Workspace == "" {
			e.Workspace = "private"
		}
		e.Limits = append(e.Limits, "No managed Git checkpoint. Cannot accept or roll back this workspace.")
	} else if i := s.treeFor(a); i >= 0 {
		req.Workspace = s.Trees[i].Spec.WorktreePath
	}
	for _, node := range s.Plan.Tasks {
		if r.DAG.Ancestors[node.ID][a.Task] {
			e.Downstream = append(e.Downstream, node.ID)
		}
	}
	defer func() {
		if !paused {
			e.Actions = []string{}
			e.Limits = append(e.Limits, "Use runs recover --to-pause and inspect the resulting interrupt before deciding.")
		}
		e.Scene = Fingerprint([]any{s.ID, a, e})
	}()
	block := func(reason string) *RecoveryEvidence { e.Limits = append(e.Limits, reason); return e }
	if !exists || !t.Dispatch() || s.InFlight != "" || a.Error == "superseded" || a.Step == "" {
		return block("No independently recoverable executor intent.")
	}
	var err error
	e.Digest, e.Changed, err = r.inspectWorkspace(ctx, a)
	if err != nil {
		return block(err.Error())
	}
	e.Receipt, e.ReceiptDigest, err = r.Tasks.InspectAttempt(req, a.ID, a.Step, a.Session)
	if err != nil {
		return block(err.Error())
	}
	if err = r.Tasks.RequireNoResidualProcesses(req.RunID); err != nil {
		return block("A task process still holds a lease.")
	}
	room := e.Attempts < e.Limit
	if s.Budget != nil {
		if _, err = os.Stat(s.Budget.LedgerPath); err != nil {
			return block("Bound ledger missing.")
		}
		g, err := dispatchbudget.New(*s.Budget)
		if err != nil || s.CheckReservations(g) != nil {
			return block("Dispatch ledger could not be verified.")
		}
		snap, err := g.Snapshot()
		if err != nil || snap.TotalConsumed < s.BudgetFloor {
			return block("Dispatch count could not be verified.")
		}
		snap.LedgerPath = ""
		e.Ledger = &snap
		n := snap.EffectivePerExec[a.Executor]
		room = room && (snap.EffectiveMaxTurns == 0 || snap.TotalConsumed < snap.EffectiveMaxTurns) && (n == 0 || snap.ConsumedByExecutor[a.Executor] < n)
	}
	if a.ID < 1 || a.ID > len(s.Attempts) || a.Binding == "" || req.ExecutorSelection.Builder != a.Executor || req.TaskID != a.Task || req.BuilderEnvironment.RequireLiveVerified != s.RequireLive || req.BuilderEnvironment.WeakIsolation && a.Executor != s.WeakExecutor {
		return block("Invalid execution binding.")
	}
	if !t.Plain() && len(e.Changed) > 0 {
		e.Actions = append(e.Actions, "rollback")
		if err = checkEdits(t, req, e.Changed); err != nil {
			return block(err.Error())
		}
		e.Actions = append(e.Actions, "accept")
	}
	if !room {
		return block("No remaining dispatch budget.")
	}
	if a.Session == workflow.SessionActionContinue && s.Bindings[a.Task].Resume && t.Workspace != "direct" {
		session := s.Sessions[a.Task]
		dir, err := r.Tasks.RunDir(req.RunID)
		if err == nil && session.SessionID != "" && session.Validate() == nil && session.Executor == a.Executor {
			p := storage.StepPaths(dir, req.ExecutorSelection, len(s.Attempts)+1, session.EnvID)
			info, statErr := os.Lstat(p.SessionDataDir)
			e.Session = statErr == nil && info.Mode() == os.ModeDir|0700
		}
	}
	e.Actions = append(e.Actions, "continue")
	return e
}

func checkEdits(t workflow.PlanTask, req workflow.RunRequest, paths []string) error {
	p := req.BuilderPolicy
	if p.SandboxMode == "read-only" || p.Permissions != nil && p.Permissions.Denied("workspace_write") {
		return errors.New("workspace write not authorized")
	}
	for _, path := range paths {
		if len(t.Outputs) > 0 && !matchesPath(path, t.Outputs) {
			return fmt.Errorf("change outside declared outputs: %s", path)
		}
		if p.Permissions != nil {
			scope := (*p.Permissions)["workspace_write"].Scope
			if len(scope) > 0 && !slices.ContainsFunc(scope, func(name string) bool { return name == "." || path == name || strings.HasPrefix(path, name+"/") }) {
				return errors.New("change outside authorized workspace scope")
			}
		}
	}
	return nil
}

// Resolve uses the existing interrupt and Run lock. Re-read everything after
// authorization checks; never accept a caller-supplied path, SHA or binding.
func (r *Run) Resolve(ctx context.Context, decision, task, token, summary, feedback string, attempt int, resume bool) (bool, error) {
	s := &r.Record
	e := r.InspectRecovery(ctx)
	if e == nil || e.Interrupt == "" || e.Task != task || e.Attempt != attempt || token != e.Scene || summary == "" || !slices.Contains(e.Actions, decision) {
		return false, errors.New("stale or unavailable recovery action; inspect runs recover again")
	}
	if (decision == "continue") != (feedback != "") || resume && (decision != "continue" || !e.Session || !r.CanContinue(ctx, s.Requests[task])) {
		return false, errors.New("continue requires remaining work in --feedback and an available session if requested")
	}
	a := s.Unresolved()
	rec := RecoveryRecord{RecoveryEvidence: *e, Decision: decision, Summary: summary, At: time.Now().UTC()}
	if decision == "abort" {
		a.Resolution = decision
		rec.Applied = true
		s.Recoveries = append(s.Recoveries, rec)
		s.Status, s.Interrupt = workflow.StatusAborted, nil
		return false, r.Save()
	}
	if err := r.ValidateImports(ctx); err != nil {
		return false, err
	}
	if decision == "continue" {
		if !resume {
			delete(s.Sessions, task)
		}
		hint := fmt.Sprintf("Attempt %d interrupted (%s, receipt %s). Inspect the existing workspace first. Changed paths: %q. Do not repeat completed or external operations. Host assessment: %s. Remaining work: %s", a.ID, a.Error, e.Receipt, e.Changed, summary, feedback)
		s.Pending[task] = TaskRequest{Mode: workflow.ExecutionModeBuild, Feedback: hint, Recovery: a.ID, Scene: e.Digest, Resume: resume}
	} else {
		i := s.treeFor(a)
		if i < 0 {
			return false, errors.New("no managed recovery checkout")
		}
		tree := s.Trees[i]
		sha, err := workspace.PrepareRecovery(ctx, tree.Spec, a.Base, e.Digest)
		if err != nil {
			return false, err
		}
		if decision == "accept" {
			paths, err := workspace.ChangedPaths(ctx, tree.Spec, a.Base, sha)
			if err != nil {
				return false, err
			}
			if err = checkEdits(r.DAG.Tasks[task], s.Requests[task], paths); err != nil {
				return false, err
			}
			if _, err = workspace.ArtifactVersions(ctx, tree.Spec, sha, r.DAG.Tasks[task].Outputs); err != nil {
				return false, err
			}
		}
		id := fmt.Sprintf("cp-%03d", len(tree.Refs)+1)
		ref, err := workspace.CheckpointRefName(tree.Spec.RunID, id)
		if err != nil {
			return false, err
		}
		rec.Pin = &workspace.CheckpointRef{ID: id, Ref: ref, CommitSHA: sha}
		s.InFlight = fmt.Sprintf("resolve %d", attempt)
		s.Status, s.Interrupt = workflow.StatusRunning, nil
	}
	s.Recoveries = append(s.Recoveries, rec)
	if rec.Pin != nil {
		if err := r.Save(); err != nil {
			return false, err
		}
	}
	if err := r.finishResolution(ctx); err != nil {
		return false, err
	}
	return s.Interrupt.Kind == "recovered" && s.pendingRollback() == nil, nil
}

// A later decision for a sibling cannot authorize the restart of a rolled
// back task. Only live requests matter: old recoveries survive publication.
func (s *PlanState) pendingRollback() *TaskAttempt {
	for _, t := range s.Plan.Tasks {
		n := s.Pending[t.ID].Recovery
		if n > 0 && n <= len(s.Attempts) {
			a := &s.Attempts[n-1]
			if a.Revision == s.Revision && a.Task == t.ID && a.Resolution == "rollback" {
				return a
			}
		}
	}
	return nil
}

func (r *Run) finishResolution(ctx context.Context) error {
	s := &r.Record
	if len(s.Recoveries) == 0 {
		return errors.New("missing recovery intent")
	}
	rec := &s.Recoveries[len(s.Recoveries)-1]
	a := s.Unresolved()
	if rec.Applied || a == nil || a.ID != rec.Attempt || a.Task != rec.Task || rec.Graph != s.Revision || rec.Base != a.Base {
		return errors.New("stale recovery intent")
	}
	id := a.Task
	if rec.Pin != nil {
		i := s.treeFor(a)
		if i < 0 || s.InFlight != fmt.Sprintf("resolve %d", a.ID) {
			return errors.New("invalid recovery binding")
		}
		tree := &s.Trees[i]
		// A second process may be finishing this authorization. The
		// original receipt and launch reservation must still exist.
		req := s.Requests[id]
		req.Workspace = tree.Spec.WorktreePath
		_, receipt, err := r.Tasks.InspectAttempt(req, a.ID, a.Step, a.Session)
		if err != nil || receipt != rec.ReceiptDigest || r.Tasks.CheckTaskResources(req) != nil {
			return errors.New("recovery inputs or receipt changed; preserve worktree")
		}
		if s.Budget != nil {
			guard, err := dispatchbudget.New(*s.Budget)
			if err != nil || s.CheckReservations(guard) != nil {
				return errors.New("recovery reservation cannot be verified")
			}
		}
		if err := workspace.ApplyRecovery(ctx, tree.Spec, a.Base, rec.Digest, tree.Refs, *rec.Pin, rec.Decision == "rollback"); err != nil {
			r.Pause("uncertain_effects", a.Task, "resolution stopped; inspect the preserved scene before aborting: "+err.Error(), a.Base)
			return r.Save()
		}
		tree.Refs = append(tree.Refs, *rec.Pin)
		delete(s.Sessions, id)
		if rec.Decision == "rollback" {
			s.Pending[id] = TaskRequest{Mode: workflow.ExecutionModeBuild, Recovery: a.ID, Feedback: "Site preserved separately. Restart from the confirmed checkpoint. Check external effects before proceeding. " + rec.Summary}
		} else {
			tree.Head = rec.Pin.CommitSHA
			tree.Active = append(tree.Active, rec.Pin.ID)
			outputs, err := workspace.ArtifactVersions(ctx, tree.Spec, tree.Head, r.DAG.Tasks[id].Outputs)
			if err != nil {
				return err
			}
			s.Results[id] = TaskResult{Source: i, Key: a.Binding, Commit: tree.Head, Artifacts: outputs, Recovery: a.ID}
			delete(s.Pending, id)
		}
	}
	delete(s.Continued, id)
	r.RevokePendingRetention(id, "host_recovery")
	delete(s.Origins, id)
	for _, dep := range rec.Downstream {
		t := r.DAG.Tasks[dep]
		// Keep eligible inputs for normal key comparison and candidate revalidation.
		// A reviewer must always see the recovered candidate under a new interrupt.
		if t.Role == "reviewer" || t.Role == "verifier" || s.Results[dep].PendingRevalidation {
			r.RevokePendingRetention(dep, "upstream_recovery")
			delete(s.Results, dep)
			delete(s.CheckCoverage, dep)
		}
		s.Invalidated = append(s.Invalidated, dep)
		if n := s.Nodes[dep]; n != nil {
			n.State = "waiting"
			n.Wait = "upstream_recovery"
		}
	}
	s.Delivery = nil
	s.InFlight = ""
	s.Error = nil
	rec.Applied = true
	a.Resolution = rec.Decision
	s.Events = append(s.Events, fmt.Sprintf("recovery %s %s attempt %d", rec.Decision, id, a.ID))
	if next := s.Unresolved(); next != nil {
		r.Pause("uncertain_effects", next.Task, "inspect the next unresolved attempt", next.Base)
	} else if pending := s.pendingRollback(); pending != nil {
		r.Pause("recovered", pending.Task, "rollback saved; check external effects and authorize pending work with --resume-build", pending.Base)
	} else {
		r.Pause("recovered", id, "host decision saved; check external effects before --resume-build", a.Base)
	}
	return r.Save()
}

func (r *Run) RecordAbort(ctx context.Context, reason string) {
	if e := r.InspectRecovery(ctx); e != nil {
		r.Record.Unresolved().Resolution = "abort"
		r.Record.Recoveries = append(r.Record.Recoveries, RecoveryRecord{RecoveryEvidence: *e, Decision: "abort", Summary: reason, At: time.Now().UTC(), Applied: true})
	}
}

func (r *Run) CheckRecoveryInputs(ctx context.Context) error {
	for id, req := range r.Record.Pending {
		if req.Recovery > 0 {
			if err := r.checkRecoveryInput(ctx, id, req); err != nil {
				return err
			}
		}
	}
	return nil
}
func (r *Run) checkRecoveryInput(ctx context.Context, id string, req TaskRequest) error {
	s := &r.Record
	if req.Recovery < 1 || req.Recovery > len(s.Attempts) {
		return errors.New("no recovery source")
	}
	a := &s.Attempts[req.Recovery-1]
	if a.Task != id || a.Revision != s.Revision || a.Resolution != "continue" && a.Resolution != "rollback" {
		return errors.New("invalid continuation")
	}
	digest, paths, err := r.inspectWorkspace(ctx, a)
	if err != nil {
		return err
	}
	if req.Scene != "" && req.Scene != digest || req.Scene == "" && len(paths) > 0 {
		return errors.New("workspace changed after recovery decision")
	}
	return nil
}
