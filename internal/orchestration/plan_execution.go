package orchestration

import (
	"context"
	"errors"
	"fmt"
	"github.com/GilbertXD/CSM/internal/execruntime"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"

	"github.com/GilbertXD/CSM/internal/roleadapter"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

func (r *Run) Waves() [][]string {
	names := map[string]string{}
	for id, b := range r.Record.Bindings {
		names[id] = b.Executor
	}
	return PlanWaves(r.Record.Plan, r.DAG, names)
}

func (r *Run) Confirm(ctx context.Context, res TaskResult) error {
	return r.confirmResult(ctx, res, true)
}

// A historical input is a protected Git object. Only active reuse, approval
// and delivery additionally require the live checkout to be at that commit.
func (r *Run) confirmResult(ctx context.Context, res TaskResult, active bool) error {
	if res.Body != nil {
		if _, err := r.Store.LoadResult(r.Record.ID, *res.Body); err != nil {
			return err
		}
		if res.Source == -1 {
			return nil
		}
	}
	if res.Source < 0 || res.Source >= len(r.Record.Trees) {
		return errors.New("missing task checkpoint")
	}
	tree := r.Record.Trees[res.Source]
	if tree.Spec.RepoRoot != r.Record.Repo || !slices.ContainsFunc(tree.Refs, func(ref workspace.CheckpointRef) bool {
		return ref.Ref != "" && ref.CommitSHA == res.Commit
	}) {
		return errors.New("unprotected task checkpoint")
	}
	if active && (tree.Head != res.Commit || tree.Cleaned) {
		return errors.New("stale task checkpoint")
	}
	if err := workspace.VerifyCheckpointRefs(ctx, tree.Spec, tree.Refs); err != nil {
		return err
	}
	if active {
		if err := workspace.VerifyExclusiveState(ctx, tree.Spec, res.Commit, true); err != nil {
			return err
		}
	}
	for _, ref := range res.Reports {
		report, err := r.Store.LoadVerificationReport(r.Record.ID, ref)
		if err != nil {
			return err
		}
		if err := verifier.CheckInputs(report.Commands); err != nil {
			return err
		}
		if !report.Passed || !report.GitCommitBound || report.VerifiedCommit != res.Commit || !report.Integrity.AfterChecked {
			return errors.New("unverified task checkpoint")
		}
	}
	return nil
}

func (r *Run) visit(ctx context.Context, t workflow.PlanTask, node *TaskStatus, generation int) (bool, error) {
	s := &r.Record
	var inputs []TaskResult
	var commits []string
	for _, dep := range t.Depends {
		res, ok := s.Results[dep]
		if !ok {
			return false, fmt.Errorf("dependency %s is not ready", dep)
		}
		inputs = append(inputs, res)
		commits = append(commits, res.Commit)
	}
	key := Fingerprint([]any{t, inputs})
	if t.Kind == "join" {
		key = Fingerprint([]any{t, commits})
	}
	if t.Role == "verifier" {
		key = Fingerprint([]any{t, commits, s.Plan.Verification, s.Config})
	}
	var inputVersions map[string]string
	if t.Role == "builder" {
		var versions any = commits
		if len(t.Inputs) > 0 && len(inputs) > 0 {
			v, err := workspace.ArtifactVersions(ctx, s.Trees[inputs[0].Source].Spec, commits[0], t.Inputs)
			if err != nil {
				return false, err
			}
			inputVersions = v
			versions = v
		}
		key = Fingerprint([]any{t, versions, s.Bindings[t.ID], s.Base})
	}
	old, exists := s.Results[t.ID]
	request, pending := s.Pending[t.ID]
	if exists && !old.PendingRevalidation && old.Key == key && !pending && (t.Role != "reviewer" || old.Approval != "") {
		if err := r.Confirm(ctx, old); err != nil {
			return false, err
		}
		if node != nil {
			node.Reused = true
			node.Disposition = "direct_reuse"
		}
		if t.Role == "builder" && len(commits) > 0 && s.Trees[old.Source].Base != commits[0] {
			if node != nil {
				node.Disposition = "baseline_migrated"
			}
			return false, r.reuseDelta(ctx, t, old, commits[0])
		}
		s.Events = append(s.Events, "reuse "+t.ID+" "+old.Commit)
		return false, nil
	}
	if exists && old.PendingRevalidation && old.Key == key && !pending && t.Role == "builder" && len(commits) > 0 && s.Trees[old.Source].Base == commits[0] {
		failKey := ""
		if rec := r.findRetention(old.RetentionID); rec != nil {
			failKey = candidateFailureKey(t.ID, key, commits[0], rec.OriginBase, rec.OriginCommit)
		}
		if failKey != "" && s.FailedRetentions[failKey] {
			r.RevokePendingRetention(t.ID, "previously_failed_candidate")
			old.PendingRevalidation = false
		} else {
			if err := r.Confirm(ctx, old); err != nil {
				return false, err
			}
			if node != nil {
				node.Disposition = "pending_revalidation"
				node.RetentionID = old.RetentionID
			}
			s.Events = append(s.Events, "resume pending candidate "+t.ID+" "+old.Commit)
			return false, nil
		}
	}
	if t.Plain() {
		if request.Recovery > 0 && (request.Recovery > len(s.Attempts) || s.Attempts[request.Recovery-1].Binding != key) {
			return false, errors.New("changed recovery inputs")
		}
		if request.Mode == "" {
			request.Mode = workflow.ExecutionModeBuild
		}
		return r.buildTask(ctx, t, -1, key, request, node)
	}
	if t.Kind == "join" {
		index, err := r.checkout(ctx, t.ID, commits[0])
		if err != nil {
			return false, err
		}
		tree := &s.Trees[index]
		s.InFlight = "join " + t.ID
		if err = r.Save(); err != nil {
			return false, err
		}
		tree.Head, err = workspace.MergeCommits(ctx, tree.Spec, tree.Head, commits[1:])
		if err == nil || errors.Is(err, workspace.ErrMergeConflict) {
			s.InFlight = ""
		}
		if errors.Is(err, workspace.ErrMergeConflict) {
			r.Pause("merge_conflict", t.ID, err.Error(), tree.Head)
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if err = tree.pin(ctx); err != nil {
			return false, err
		}
		var candidates []string
		for i, input := range inputs {
			depID := t.Depends[i]
			if input.PendingRevalidation && !slices.Contains(candidates, depID) {
				candidates = append(candidates, depID)
			}
			for _, cid := range input.Candidates {
				if !slices.Contains(candidates, cid) {
					candidates = append(candidates, cid)
				}
			}
		}
		s.Results[t.ID] = TaskResult{Source: index, Commit: tree.Head, Key: key, Candidates: candidates}
		s.Events = append(s.Events, fmt.Sprintf("join %s %v -> %s", t.ID, commits, tree.Head))
		return false, r.Save()
	}
	if t.Role == "verifier" {
		return r.verify(ctx, t, inputs[0], key)
	}
	if t.Role == "reviewer" {
		for anc := range r.DAG.Ancestors[t.ID] {
			if s.Results[anc].PendingRevalidation {
				return false, fmt.Errorf("cannot review while candidate %s is pending revalidation", anc)
			}
		}
		res := TaskResult{Source: inputs[0].Source, Commit: inputs[0].Commit, Key: key}
		for _, input := range inputs {
			res.Reports = append(res.Reports, input.Reports...)
		}
		if len(res.Reports) == 0 {
			return false, errors.New("review needs verified results")
		}
		if err := r.Confirm(ctx, res); err != nil {
			return false, err
		}
		s.Results[t.ID] = res
		r.Pause("review_required", t.ID, t.Task, res.Commit)
		return false, nil
	}
	base := s.Base
	if len(t.Imports) > 0 {
		_, git, err := r.Imported(ctx, t)
		if err != nil {
			return false, err
		}
		if git != "" {
			base = git
		}
	}
	if len(commits) > 0 {
		base = commits[0]
	}
	_, hasOrigin := s.Origins[t.ID]
	if !pending && (exists || hasOrigin) && len(commits) > 0 && len(t.RevalidateWith) > 0 {
		retained, paused, fallbackReason, err := r.tryRetainCandidate(ctx, t, base, key, inputVersions, generation)
		if err != nil {
			return false, err
		}
		if retained || paused {
			return false, nil
		}
		if fallbackReason != "" {
			if old.PendingRevalidation {
				r.RevokePendingRetention(t.ID, fallbackReason)
				delete(s.Results, t.ID)
			}
			r.recordFallbackRebuild(t, base, key, fallbackReason, generation)
		}
	}
	idx := old.Source
	if request.Recovery > 0 {
		if request.Recovery > len(s.Attempts) {
			return false, errors.New("invalid recovery source")
		}
		a := &s.Attempts[request.Recovery-1]
		idx = s.treeFor(a)
		if idx < 0 || s.Trees[idx].Base != base || a.Binding != key || a.Task != t.ID {
			return false, errors.New("changed recovery inputs")
		}
	} else if resume, ok := s.Continued[t.ID]; ok && !exists {
		idx = resume
	} else if !exists || s.Trees[idx].Base != base || (!pending && old.PendingRevalidation) {
		var err error
		idx, err = r.checkout(ctx, t.ID, base)
		if err != nil {
			return false, err
		}
		delete(s.Sessions, t.ID)
		if exists && !pending {
			request.Mode = workflow.ExecutionModeReplan
		}
	}
	if request.Mode == "" {
		request.Mode = workflow.ExecutionModeBuild
	}
	return r.buildTask(ctx, t, idx, key, request, node)
}

func (r *Run) checkout(ctx context.Context, task, base string) (int, error) {
	s := &r.Record
	gen := 0
	for _, tree := range s.Trees {
		if tree.Task == task {
			gen++
		}
	}
	dir := filepath.Join(r.Dir, "trees", r.BranchID(task, gen))
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return 0, err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return 0, err
	}
	spec, err := workspace.CreateWorktree(ctx, s.Repo, dir, r.BranchID(task, gen), base)
	if err != nil {
		return 0, err
	}
	s.Trees = append(s.Trees, TaskTree{Graph: s.Revision, Task: task, BoundGraph: s.Revision, BoundTask: task, Spec: spec, Base: base, Head: base})
	return len(s.Trees) - 1, r.Save()
}

func (t *TaskTree) pin(ctx context.Context) error {
	id := fmt.Sprintf("cp-%03d", len(t.Refs)+1)
	ref, err := workspace.CreateCheckpointRef(ctx, t.Spec, id, t.Head)
	if err == nil {
		t.Refs = append(t.Refs, workspace.CheckpointRef{ID: id, Ref: ref, CommitSHA: t.Head})
		t.Active = append(t.Active, id)
	}
	return err
}

func (r *Run) exhausted(reason string) {
	r.Record.Status = workflow.StatusMaxStepsExceeded
	r.Record.Interrupt = nil
	r.Record.Events = append(r.Record.Events, reason)
}

func (r *Run) buildTask(ctx context.Context, t workflow.PlanTask, idx int, key string, request TaskRequest, node *TaskStatus) (bool, error) {
	s := &r.Record
	var tree TaskTree
	req := s.Requests[t.ID]
	if idx >= 0 {
		s.Trees[idx].BoundGraph, s.Trees[idx].BoundTask = s.Revision, t.ID
		tree = s.Trees[idx]
		req.Workspace = tree.Spec.WorktreePath
	} else if t.Workspace != "direct" {
		if !privateScratch(r.Dir, req, true) {
			return false, errors.New("invalid private workspace")
		}
	}
	repairingCandidateID := 0
	if request.Mode == workflow.ExecutionModeVerifyRework && s.Results[t.ID].PendingRevalidation && s.Results[t.ID].RetentionID > 0 {
		repairingCandidateID = s.Results[t.ID].RetentionID
	}
	var before workspace.GitStateSnapshot
	var inVersions map[string]string
	var err error
	if idx >= 0 {
		if request.Scene != "" {
			before, err = workspace.CaptureContinuedState(ctx, tree.Spec, tree.Head)
		} else {
			before, err = workspace.CaptureGitState(ctx, tree.Spec, tree.Head)
		}
		if err != nil {
			return false, err
		}
		if err = workspace.VerifyCheckpointRefs(ctx, tree.Spec, tree.Refs); err != nil {
			return false, err
		}
		inVersions, err = workspace.ArtifactVersions(ctx, tree.Spec, tree.Head, t.Inputs)
		if err != nil {
			return false, err
		}
	}
	if len(s.Attempts) >= s.Plan.Budgets.Run.MaxAttempts {
		r.exhausted("run max_attempts reached before " + t.ID)
		return false, nil
	}
	used, limit := s.Used[t.ID], s.Plan.Budgets.PerTask
	mode := string(request.Mode)
	if request.Recovery > 0 {
		mode = "recovery"
	}
	if request.Retry != "" {
		mode = "retry"
	} else {
		switch request.Mode {
		case workflow.ExecutionModeVerifyRework:
			used.Verify++
			mode = "verify_repair"
		case workflow.ExecutionModeReviewRework:
			used.Review++
			mode = "review_repair"
		}
	}
	if used.Verify > limit.Verify || used.Review > limit.Review || used.Env > limit.Env || used.Protocol > limit.Protocol {
		r.exhausted("task budget exhausted: " + t.ID + " " + mode)
		return false, nil
	}
	session := s.Sessions[t.ID]
	continuation := mode == "verify_repair" && s.Bindings[t.ID].Resume && session.SessionID != "" && s.Consecutive[t.ID] <= s.Plan.Repair.ResumeRounds
	_, cross := s.Continued[t.ID]
	cross = cross || request.Resume
	continuation = continuation || cross
	dir, err := r.Tasks.RunDir(req.RunID)
	if err != nil {
		return false, err
	}
	continuation = continuation && r.CanContinue(ctx, req)
	if continuation {
		if err = session.Validate(); err != nil {
			return false, err
		}
		path := storage.StepPaths(dir, req.ExecutorSelection, len(s.Attempts)+1, session.EnvID).SessionDataDir
		if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
			continuation = false
			s.Events = append(s.Events, "session unavailable before dispatch "+t.ID)
		} else if statErr != nil {
			return false, statErr
		}
	}
	if cross && !continuation {
		return false, errors.New("selected session no longer available")
	}
	if !continuation && t.RequireResume && request.Mode == workflow.ExecutionModeVerifyRework {
		r.Pause("session_required", t.ID, "no compatible session", tree.Head)
		return false, nil
	}
	req.VerifierConfig.VerifyRepairSessionAction = workflow.SessionActionNew
	if continuation {
		req.VerifierConfig.VerifyRepairSessionAction = workflow.SessionActionContinue
	}
	next := len(s.Attempts) + 1
	envID := fmt.Sprintf("env-%03d", next)
	if continuation {
		envID = session.EnvID
	}
	if req.BuilderEnvironment.WeakIsolation && req.ExecutorSelection.Builder != s.WeakExecutor {
		return false, errors.New("weak isolation not authorized for this executor")
	}
	if req.BuilderEnvironment.RequireLiveVerified != s.RequireLive {
		return false, errors.New("inconsistent live verification requirement")
	}
	builder, err := r.Prepare(ctx, req, dir, next, envID)
	if err != nil {
		return false, err
	}
	// Hand off only verified references for direct dependencies. The original
	// evidence stays bound to the upstream commit even during local repairs.
	var upstream []workflow.VerificationReportRef
	for _, id := range t.Depends {
		res := s.Results[id]
		if len(res.Reports) == 0 {
			continue
		}
		if !t.Plain() && res.Commit != tree.Base {
			return false, errors.New("upstream verification does not match Builder base")
		}
		if err := r.Confirm(ctx, res); err != nil {
			return false, err
		}
		upstream = append(upstream, res.Reports...)
	}
	if cross {
		builder.SessionAction = workflow.SessionActionContinue
	}
	var seq int
	// The allocator runs synchronously inside Execute before process launch.
	launchCtx, stop := context.WithCancel(ctx)
	defer stop()
	var watcher func()
	defer func() {
		if watcher != nil {
			watcher()
		}
	}()
	builder.AllowPlanChallenge = true
	builder.AllocateStep = func(_ string, m workflow.ExecutionMode, action workflow.SessionAction, env string) (workflow.StepAllocation, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.saveErr != nil {
			return workflow.StepAllocation{}, r.saveErr
		}
		if node != nil && s.Nodes[t.ID] != node {
			return workflow.StepAllocation{}, errors.New("retired before launch")
		}
		if s.Status != workflow.StatusRunning || len(s.Attempts) >= s.Plan.Budgets.Run.MaxAttempts {
			return workflow.StepAllocation{}, errNoSlot
		}
		if request.Recovery > 0 {
			if err := r.checkRecoveryInput(ctx, t.ID, request); err != nil {
				return workflow.StepAllocation{}, err
			}
		}
		seq = len(s.Attempts) + 1
		allocation := storage.StepPaths(dir, req.ExecutorSelection, seq, env)
		round, reason := s.round(t.ID, mode)
		s.Attempts = append(s.Attempts, TaskAttempt{Disposition: "allocating", GitGuard: before.Evidence(), Step: allocation.StepID, Tree: tree.Spec.RunID, Round: round, Reason: reason, Retry: request.Retry,
			Model: s.Bindings[t.ID].Resolution.Effective["model"].Value, Effort: s.Bindings[t.ID].Resolution.Effective["effort"].Value, Instance: t.Instance,
			ID: seq, Task: t.ID, Executor: req.ExecutorSelection.Builder, Revision: s.Revision,
			Mode: mode, Session: action, Base: tree.Head, Binding: key, Feedback: request.Feedback,
			Inputs: inVersions, UpstreamReports: upstream, Started: time.Now().UTC(),
		})
		// Burn the sequence before creating its private step directory. A
		// crash on either side of mkdir cannot alias the next allocation.
		if err = r.Save(); err != nil {
			seq = 0
			return allocation, err
		}
		allocation, err = r.Tasks.ReserveTaskStep(req, seq, m, action, env)
		a := &s.Attempts[seq-1]
		if err != nil {
			a.Blocked, a.Error, a.Disposition, a.Finished = true, "allocation_failed", "not_started", time.Now().UTC()
			seq = 0
			return allocation, err
		}
		s.Used[t.ID] = used
		a.Disposition = "intent"
		if repairingCandidateID > 0 {
			if rec := r.findRetention(repairingCandidateID); rec != nil {
				rec.RepairAttemptID = seq
				rec.Disposition = "repairing"
				rec.UpdatedAt = time.Now().UTC()
			}
		}
		if err = r.Save(); err != nil {
			a := &s.Attempts[seq-1]
			a.Blocked, a.Error, a.Disposition, a.Finished = true, "intent_not_saved", "not_started", time.Now().UTC()
			seq = 0
			return allocation, err
		}
		watch, finish := watchCancel(launchCtx, r.Dir, seq)
		wake := context.AfterFunc(watch, stop)
		watcher = func() { wake(); finish() }
		return allocation, nil
	}
	var handoff strings.Builder
	fmt.Fprintf(&handoff, "Baseline %s. Do not change Git state.", tree.Head)
	if repairingCandidateID > 0 {
		fmt.Fprintf(&handoff, " Repair the retained candidate outputs in place at checkpoint %s on upstream base %s instead of rewriting from scratch.", activeCheckpointID(tree), tree.Base)
	}
	if len(t.Depends) > 0 {
		fmt.Fprintf(&handoff, " Upstream tasks %q supplied checkout base %s.", t.Depends, tree.Base)
	}
	if len(inVersions) > 0 {
		fmt.Fprintf(&handoff, " Input artifacts and Git IDs: %q.", inVersions)
	}
	if len(t.Outputs) > 0 {
		fmt.Fprintf(&handoff, " Change only these output paths: %q. A trailing slash includes descendants. Each output must exist at handoff.", t.Outputs)
	} else {
		handoff.WriteString(" No separate output path list was supplied. Follow the task description for file ownership. Limit edits to the assigned work within effective permissions.")
	}
	for _, field := range [][2]string{{"Interfaces", t.Interfaces}, {"Local checks", t.SelfCheck}, {"Completion", t.Completion}} {
		if field[1] != "" {
			fmt.Fprintf(&handoff, "\n%s: %s", field[0], field[1])
		}
	}
	input := workflow.BuilderInput{TaskID: t.ID, Requirement: t.Task, ExecutionMode: request.Mode, Session: session, Feedback: request.Feedback, RetryHint: request.Retry,
		Plan: workflow.Plan{Version: s.Revision, Steps: []string{handoff.String()}}}
	for _, c := range s.Plan.Verification.Checks {
		if slices.Contains(c.Targets, t.ID) {
			input.Plan.AcceptanceCriteria = append(input.Plan.AcceptanceCriteria, c.ID)
		}
	}
	if builder.Executor.Capabilities().OutputSchema {
		input.Plan.Steps = append(input.Plan.Steps, "For a contradictory contract only, report blocked with error_type plan_challenge and error_detail containing JSON with task_id, plan_revision, claim, evidence (strings), proposal and impact (task IDs).")
	}
	if continuation && !cross {
		input.Requirement = "Address only this failure. Original goal: " + t.Task
		input.Plan.Summary = "Continue at " + tree.Head
		input.Plan.Steps = input.Plan.Steps[:1]
	}
	for _, ref := range upstream {
		input.Plan.Steps = append(input.Plan.Steps, fmt.Sprintf("Upstream check %s passed on %s (report SHA-256 %s).", ref.VerifyID, ref.VerifiedCommit, ref.ReportSHA256))
	}
	var body executor.AgentOutput
	var prompt strings.Builder
	prompt.WriteString(t.Task)
	if request.Recovery > 0 {
		prompt.WriteString("\n" + request.Feedback)
	}
	imported, _, err := r.Imported(ctx, t)
	if err != nil {
		return false, err
	}
	if imported != "" {
		prompt.WriteString(imported)
		input.Plan.Steps = append(input.Plan.Steps, imported)
	}
	if t.Plain() {
		for _, id := range t.Depends {
			res := s.Results[id]
			if err = r.Confirm(ctx, res); err != nil {
				return false, err
			}
			fmt.Fprintf(&prompt, "\nInput %s v%d commit %s\n", id, res.Version, res.Commit)
			if res.Body != nil {
				b, err := r.Store.LoadResult(s.ID, *res.Body)
				if err != nil {
					return false, err
				}
				prompt.WriteString(b.Text)
				prompt.Write(b.Structured)
			}
		}
	}
	output, buildErr := func() (workflow.BuilderOutput, error) {
		r.mu.Unlock()
		defer r.mu.Lock()
		if t.Plain() {
			var native executor.SessionRef
			if cross {
				native = executor.SessionRef{Executor: session.Executor, SessionID: session.SessionID, EnvID: session.EnvID, Action: executor.SessionActionContinue}
			}
			step := builder.Step(request.Mode, native, prompt.String())
			receipt, err := step.Execute(launchCtx)
			body = receipt.Output
			return workflow.BuilderOutput{Observed: receipt.Observed}, err
		}
		return builder.Build(launchCtx, input)
	}()
	if r.saveErr != nil {
		return false, r.saveErr
	}
	if seq == 0 {
		if errors.Is(buildErr, errNoSlot) && s.Status != workflow.StatusRunning {
			return false, nil
		}
		if errors.Is(buildErr, errNoSlot) {
			r.exhausted("run max_attempts reached before " + t.ID)
			return false, nil
		}
		return false, buildErr
	}
	delete(s.Continued, t.ID)
	a := &s.Attempts[seq-1]
	// We hold the scheduler mutex until a disposition and its evidence
	// are saved together. Any early return, including a Git failure, is
	// non-replayable. A process death before the save leaves an open intent.
	a.Finished, a.Disposition = time.Now().UTC(), "halt"
	var fault *execruntime.Failure
	if errors.As(buildErr, &fault) && fault.FailureDiagnostics() != nil {
		if usage := fault.FailureDiagnostics().Usage; usage.Known || usage.Detail != nil {
			a.Usage = &usage
		}
	}
	if err = r.Tasks.RequireNoResidualProcesses(req.RunID); err != nil {
		return false, err
	}
	if node != nil && s.Nodes[t.ID] != node {
		a.Error = "superseded"
		confirmed := buildErr == nil && output.Observed != nil || fault != nil && fault.ReplaySafe()
		if !confirmed || idx < 0 || before.VerifyUnchanged(ctx, tree.Spec, tree.Head) != nil || workspace.VerifyExclusiveState(ctx, tree.Spec, tree.Head, true) != nil {
			r.Pause("uncertain_effects", t.ID, "superseded attempt has unconfirmed effects", tree.Head)
		} else {
			a.Disposition = "superseded"
		}
		if output.Observed != nil {
			a.Usage = &output.Observed.Usage
		}
		s.Events = append(s.Events, fmt.Sprintf("discard stale receipt %s attempt %d", t.ID, seq))
		return false, r.Save()
	}
	if idx >= 0 {
		if err = before.VerifyUnchanged(ctx, tree.Spec, tree.Head); err != nil {
			return false, err
		}
	}
	if launchCtx.Err() != nil {
		buildErr, fault = launchCtx.Err(), nil
	}
	if buildErr != nil {
		a.Error = execruntime.ErrorCode(buildErr, "execution_error")
		// The same code can come from an executor after it wrote files.
		// A local guard must bind the reservation before every launch.
		if a.Error == string(executor.FailureRequestBudget) && s.Budget != nil && (a.Charge == "" || a.Blocked) {
			a.Blocked, a.Disposition = true, "not_started"
			r.exhausted(buildErr.Error())
			s.Error = &workflow.ErrorInfo{Code: a.Error, Message: buildErr.Error()}
			return false, nil
		}
		if idx >= 0 {
			if err = workspace.VerifyExclusiveState(ctx, tree.Spec, tree.Head, true); err != nil {
				r.Pause("uncertain_effects", t.ID, "failed attempt changed workspace, inspect before proceeding", tree.Head)
				return false, nil
			}
		}
		if fault != nil {
			category := fault.FaultCategory()
			switch category {
			case workflow.FaultPausedLimit:
				a.Disposition = "paused"
				request.Retry = "Provider limit cleared by host. Check prior work before proceeding."
				s.Pending[t.ID] = request
				r.Pause("paused_limit", t.ID, "provider limit; resume when available", tree.Head)
				s.Status = workflow.StatusPausedLimit
				return false, r.Save()
			case workflow.FaultEnvTransient, workflow.FaultProtocol:
				if idx < 0 && category == workflow.FaultEnvTransient {
					// Direct and scratch failures retain their failed Run and
					// can be inspected with runs recover --to-pause.
					return false, buildErr
				}
				if !fault.ReplaySafe() {
					r.Pause("uncertain_effects", t.ID, "execution has no reliable result; check external effects before continuing", tree.Head)
					return false, nil
				}
				if idx < 0 {
					return false, buildErr
				}
				a.ReplaySafe = true
				if category == workflow.FaultProtocol {
					used.Protocol++
				} else {
					used.Env++
				}
			default:
				return false, buildErr
			}
			if used.Env > limit.Env || used.Protocol > limit.Protocol {
				a.Disposition = "exhausted"
				r.exhausted(t.ID + " exhausted retries: " + a.Error)
				return false, nil
			}
			s.Used[t.ID] = used
			a.Disposition = "retry"
			request.Retry = "Previous attempt failed: " + a.Error + ". Inspect the checkpoint first. Do not replay completed operations."
			s.Pending[t.ID] = request
			return true, r.Save()
		}
		return false, buildErr
	}
	if output.Observed == nil {
		return false, errors.New("missing execution receipt")
	}
	if output.Observed.Usage.Known || output.Observed.Usage.Detail != nil {
		a.Usage = &output.Observed.Usage
	}
	a.Boundary = output.Observed.SecurityBoundary
	if idx >= 0 {
		if count, err := workspace.IsolatePythonCache(ctx, tree.Spec, t.Outputs); err != nil {
			return false, err
		} else if count > 0 {
			s.Events = append(s.Events, fmt.Sprintf("isolated %d Python cache files before checkpoint for %s attempt %d", count, t.ID, seq))
		}
		prepared, err := workspace.PrepareCheckpoint(ctx, tree.Spec, tree.Head, fmt.Sprintf("cp-%03d", len(tree.Refs)+1), "CSM "+t.ID+" "+mode)
		if err != nil {
			return false, err
		}
		tree.Head = prepared.Pin.CommitSHA
		if len(t.Outputs) > 0 {
			paths, err := workspace.ChangedPaths(ctx, tree.Spec, a.Base, tree.Head)
			if err != nil {
				return false, err
			}
			for _, path := range paths {
				if !matchesPath(path, t.Outputs) {
					return false, fmt.Errorf("change outside declared outputs: %s", path)
				}
			}
		}
		report := output.Reported
		challengeReported := report != nil && report.ErrorType == "plan_challenge"
		if !challengeReported {
			a.Outputs, err = workspace.ArtifactVersions(ctx, tree.Spec, tree.Head, t.Outputs)
			if err != nil {
				return false, err
			}
		}
		if err = before.VerifyUnchanged(ctx, tree.Spec, a.Base); err != nil {
			return false, err
		}
		a.Prepared = prepared
		if err = r.Save(); err != nil {
			return false, err
		}
		if err = workspace.InstallCheckpoint(ctx, tree.Spec, a.Base, tree.Refs, *prepared); err != nil {
			return false, err
		}
		tree.Refs = append(tree.Refs, prepared.Pin)
		tree.Active = append(tree.Active, prepared.Pin.ID)
		if challengeReported {
			s.Trees[idx] = tree
			a.Commit = tree.Head
			a.Prepared = nil
			a.Disposition = "challenge"
			challenge, parseErr := roleadapter.ParseChallenge([]byte(report.ErrorDetail), t.ID, s.Revision)
			s.Results[t.ID] = TaskResult{Source: idx, Commit: tree.Head}
			delete(s.Pending, t.ID)
			delete(s.Sessions, t.ID)
			if parseErr != nil {
				r.Pause("challenge_evidence_required", t.ID, parseErr.Error(), tree.Head)
			} else {
				r.Challenge(challenge, tree.Head)
			}
			return false, r.Save()
		}
		body.Text = output.Summary
	}
	res := TaskResult{Source: idx, Key: key, Commit: tree.Head, Artifacts: a.Outputs, Recovery: request.Recovery}
	if body.Text != "" || len(body.Structured) > 0 {
		ref, err := r.Store.SaveResult(s.ID, s.Revision, t.ID, len(s.Versions[t.ID])+1, body)
		if err != nil {
			r.saveErr = err
			return false, err
		}
		if _, err = r.Store.LoadResult(s.ID, ref); err != nil {
			r.saveErr = err
			return false, err
		}
		res.Body = &ref
	}
	if idx >= 0 {
		s.Trees[idx] = tree
		a.Commit = tree.Head
		a.Prepared = nil
	}
	delete(s.Sessions, t.ID)
	if output.Observed.Session != nil {
		s.Sessions[t.ID] = *output.Observed.Session
	}
	if repairingCandidateID > 0 {
		if rec := r.findRetention(repairingCandidateID); rec != nil {
			rec.Disposition = "repaired"
			rec.UpdatedAt = time.Now().UTC()
		}
		if node != nil {
			node.Disposition = "repaired"
			node.RetentionID = repairingCandidateID
		}
	}
	if s.Versions == nil {
		s.Versions = map[string][]TaskResult{}
	}
	res = s.publish(t.ID, res)
	a.Version = res.Version
	a.Publication = a.publicationDigest(s.ID, res)
	a.Disposition = "published"
	s.Results[t.ID] = res
	delete(s.Pending, t.ID)
	return false, r.Save()
}

var errNoSlot = errors.New("dispatch budget already reserved")

func matchesPath(path string, patterns []string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { return p == path || strings.HasSuffix(p, "/") && strings.HasPrefix(path, p) })
}

func (r *Run) reuseDelta(ctx context.Context, t workflow.PlanTask, old TaskResult, base string) error {
	s := &r.Record
	previous := s.Trees[old.Source]
	idx, err := r.checkout(ctx, t.ID, base)
	if err != nil {
		return err
	}
	tree := &s.Trees[idx]
	s.InFlight = "replay " + t.ID
	if err = r.Save(); err != nil {
		return err
	}
	tree.Head, err = workspace.ReplayDelta(ctx, tree.Spec, base, previous.Base, previous.Head)
	if err == nil || errors.Is(err, workspace.ErrMergeConflict) {
		s.InFlight = ""
	}
	if errors.Is(err, workspace.ErrMergeConflict) {
		r.Pause("merge_conflict", t.ID, err.Error(), base)
		return nil
	}
	if err != nil {
		return err
	}
	if err = tree.pin(ctx); err != nil {
		return err
	}
	versions, err := workspace.ArtifactVersions(ctx, tree.Spec, tree.Head, t.Outputs)
	if err != nil {
		return err
	}
	if Fingerprint(versions) != Fingerprint(old.Artifacts) {
		return errors.New("retained output changed during integration")
	}
	if old.Body != nil {
		out, err := r.Store.LoadResult(s.ID, *old.Body)
		if err != nil {
			return err
		}
		ref, err := r.Store.SaveResult(s.ID, s.Revision, t.ID, len(s.Versions[t.ID])+1, out)
		if err != nil {
			return err
		}
		old.Body = &ref
	}
	old.Version = 0
	old.Source, old.Commit = idx, tree.Head
	delete(s.Sessions, t.ID)
	s.Results[t.ID] = old
	s.Events = append(s.Events, "reuse outputs "+t.ID+" on "+base)
	return r.Save()
}

func (r *Run) Challenge(c roleadapter.PlanChallenge, head string) {
	s := &r.Record
	for _, id := range c.Impact {
		if _, ok := r.DAG.Tasks[id]; !ok {
			r.Pause("challenge_evidence_required", c.Task, "unknown impact "+id, head)
			return
		}
	}
	for _, prior := range s.Challenges {
		if prior.Task == c.Task && prior.Claim == c.Claim && Fingerprint(prior.Evidence) == Fingerprint(c.Evidence) {
			r.Pause("challenge_evidence_required", c.Task, "duplicate challenge, provide new evidence", head)
			return
		}
	}
	s.Challenges = append(s.Challenges, c)
	r.Pause("plan_challenge", c.Task, c.Claim, head)
}
