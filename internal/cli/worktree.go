package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/verifier"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

const worktreeIsolationNote = "A Git worktree has a separate checkout and shares the repository's Git data. It provides no OS sandbox. Executors with host access can read and write the main checkout and other files outside the worktree."

func (app application) resolveWorkspace(ctx context.Context, req *workflow.RunRequest) (workspace.RepoInfo, error) {
	if req.RoleModes.Builder == workflow.RoleModeMock || req.WorkspaceMode == workflow.WorkspaceModeDirect {
		req.WorkspaceMode = workflow.WorkspaceModeDirect
		return workspace.RepoInfo{}, nil
	}
	reg, err := app.selectedRegistration(req.ExecutorSelection.Builder)
	if err != nil {
		return workspace.RepoInfo{}, err
	}
	if reg.Simulated && req.WorkspaceMode == "" {
		req.WorkspaceMode = workflow.WorkspaceModeDirect
		return workspace.RepoInfo{}, nil
	}
	info, err := workspace.InspectRepo(ctx, req.Workspace)
	if err != nil {
		return workspace.RepoInfo{}, fmt.Errorf("inspect Git workspace: %w", err)
	}
	if !info.IsGitRepo {
		if req.WorkspaceMode == "" {
			return workspace.RepoInfo{}, errors.New("real executors require Git in automatic workspace mode. Use --workspace-mode direct to use this directory")
		}
		return workspace.RepoInfo{}, errors.New("--workspace-mode worktree requires a Git repository with a committed HEAD")
	}
	req.WorkspaceMode = workflow.WorkspaceModeWorktree
	return info, nil
}

type worktreeCodeManager struct {
	store        *storage.Store
	spec         workspace.WorktreeSpec
	snapshot     workflow.WorkspaceSnapshot
	manifest     workflow.CodeCheckpointManifest
	manifestSHA  string
	beforeBuild  workspace.GitStateSnapshot
	beforeVerify workspace.VerificationSnapshot
}

var _ workflow.CodeManager = (*worktreeCodeManager)(nil)
var _ workflow.VerificationWorktree = (*worktreeCodeManager)(nil)

// createManagedWorktree is called under the run lock, before the first run.json
// is published. The Builder receives its execution path from the snapshot.
func createManagedWorktree(ctx context.Context, store *storage.Store, runID string, repo workspace.RepoInfo) (*worktreeCodeManager, error) {
	runDir, err := store.RunDir(runID)
	if err != nil {
		return nil, err
	}
	spec, err := workspace.CreateWorktree(ctx, repo.RepoRoot, runDir, runID, repo.BaseCommit)
	if err != nil {
		return nil, err
	}
	snapshot := workflow.WorkspaceSnapshot{
		Mode: workflow.WorkspaceModeWorktree, RepoRoot: repo.RepoRoot, BaseBranch: repo.BaseBranch, BaseCommit: repo.BaseCommit,
		WorktreePath: spec.WorktreePath, WorktreeGitDir: spec.WorktreeGitDir, Branch: spec.Branch,
		MainRepoDirtyAtStart: repo.MainRepoDirtyAtStart, MainRepoDirtyCount: repo.MainRepoDirtyCount, IsolationNote: worktreeIsolationNote,
	}
	manifest := workflow.CodeCheckpointManifest{
		RunID: runID, BaseCommit: repo.BaseCommit, ActiveHead: repo.BaseCommit,
		Checkpoints: []workflow.CodeCheckpoint{}, Rollbacks: []workflow.CodeRollback{},
	}
	sha, err := store.CommitCodeCheckpoints(runID, manifest)
	if err != nil {
		return nil, err
	}
	return &worktreeCodeManager{store: store, spec: spec, snapshot: snapshot, manifest: manifest, manifestSHA: sha}, nil
}

func savedWorktreeSpec(store *storage.Store, meta storage.RunMetadata) (workspace.WorktreeSpec, error) {
	runDir, err := store.RunDir(meta.RunID)
	if err != nil {
		return workspace.WorktreeSpec{}, err
	}
	runDir, err = filepath.EvalSymlinks(runDir)
	if err != nil {
		return workspace.WorktreeSpec{}, fmt.Errorf("resolve run directory: %w", err)
	}
	snapshot := meta.WorkspaceSpec
	return workspace.WorktreeSpec{
		RunID: meta.RunID, RunDir: runDir, RepoRoot: snapshot.RepoRoot,
		WorktreePath: snapshot.WorktreePath, WorktreeGitDir: snapshot.WorktreeGitDir, Branch: snapshot.Branch,
	}, nil
}

func checkpointRefExpectations(manifest workflow.CodeCheckpointManifest) []workspace.CheckpointRef {
	refs := make([]workspace.CheckpointRef, len(manifest.Checkpoints))
	for i, cp := range manifest.Checkpoints {
		refs[i] = workspace.CheckpointRef{ID: cp.ID, Ref: cp.GitRef, CommitSHA: cp.CommitSHA}
	}
	return refs
}

func verifySavedWorktree(ctx context.Context, spec workspace.WorktreeSpec, meta storage.RunMetadata, manifest workflow.CodeCheckpointManifest, allowCleaned bool) error {
	if meta.WorktreeCleanedAt.IsZero() {
		if err := workspace.VerifyExclusiveState(ctx, spec, meta.ExpectedWorktreeHEAD, true); err != nil {
			return err
		}
	} else {
		if !allowCleaned {
			return errors.New("the managed worktree was already cleaned")
		}
		if _, err := os.Lstat(spec.WorktreePath); !errors.Is(err, os.ErrNotExist) {
			return &workspace.GitStateViolationError{Reason: fmt.Sprintf("the cleaned worktree path %q must be absent", spec.WorktreePath)}
		}
	}
	return workspace.VerifyCheckpointRefs(ctx, spec, checkpointRefExpectations(manifest))
}

func (m *worktreeCodeManager) checkPersistedState() error {
	_, err := m.loadPersistedState()
	return err
}

func (m *worktreeCodeManager) loadPersistedState() (storage.RunMetadata, error) {
	saved, err := m.store.LoadStatus(m.spec.RunID)
	if err != nil {
		return storage.RunMetadata{}, err
	}
	meta := saved.Metadata
	if !saved.ActiveLock || meta.Status != workflow.StatusRunning || !meta.WorktreeCleanedAt.IsZero() ||
		meta.WorkspaceSpec != m.snapshot || meta.CodeCheckpointsSHA256 != m.manifestSHA {
		return storage.RunMetadata{}, errors.New("saved run no longer matches the locked code checkpoint state")
	}
	return meta, nil
}

func (m *worktreeCodeManager) BeforeBuild(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.checkPersistedState(); err != nil {
		return err
	}
	if err := workspace.VerifyCheckpointRefs(ctx, m.spec, checkpointRefExpectations(m.manifest)); err != nil {
		return err
	}
	before, err := workspace.CaptureGitState(ctx, m.spec, m.manifest.ActiveHead)
	if err != nil {
		return err
	}
	m.beforeBuild = before
	return nil
}

type directFailedBuildHandler struct {
	store *storage.Store
	runID string
}

func (h directFailedBuildHandler) HandleFailedBuild(_ context.Context, opts workflow.FailedBuildRequest) (*workflow.FailedAttemptRecord, error) {
	if err := h.store.RequireNoResidualProcesses(h.runID); err != nil {
		return nil, err
	}
	record := opts.Record
	record.PatchStatus = "capture_failed"
	return persistFailedAttempt(h.store, h.runID, record, nil)
}

func (m *worktreeCodeManager) HandleFailedBuild(ctx context.Context, opts workflow.FailedBuildRequest) (*workflow.FailedAttemptRecord, error) {
	if err := m.store.RequireNoResidualProcesses(m.spec.RunID); err != nil {
		return nil, err
	}
	if err := m.CheckFailedBuild(ctx); err != nil {
		return nil, err
	}
	meta, err := m.loadPersistedState()
	if err != nil {
		return nil, err
	}
	evidenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	record, captureErr := captureFailedAttempt(evidenceCtx, m.store, m.spec, meta, opts.Record)
	if record == nil {
		return nil, captureErr
	}
	if !opts.Rollback {
		return record, nil
	}
	if captureErr != nil {
		return record, &worktreeVerificationError{code: "failed_attempt_capture_failed", err: captureErr}
	}
	if err := ctx.Err(); err != nil {
		return record, err
	}
	if err := m.store.RequireNoResidualProcesses(m.spec.RunID); err != nil {
		return record, err
	}
	if err := m.verifyBuilderState(evidenceCtx); err != nil {
		return record, err
	}
	if record.WorktreeDirty {
		if err := workspace.Rollback(evidenceCtx, m.spec, meta.ExpectedWorktreeHEAD, meta.ExpectedWorktreeHEAD); err != nil {
			return record, err
		}
	}
	if err := workspace.VerifyCheckpointRefs(evidenceCtx, m.spec, checkpointRefExpectations(m.manifest)); err != nil {
		return record, err
	}
	record.WorktreeRolledBack = true
	return record, m.store.RecordFailedAttempt(m.spec.RunID, *record)
}

func captureFailedAttempt(ctx context.Context, store *storage.Store, spec workspace.WorktreeSpec, meta storage.RunMetadata, record workflow.FailedAttemptRecord) (*workflow.FailedAttemptRecord, error) {
	record.BaseCheckpointID = meta.LastCodeCheckpointID
	record.BaseCommit = meta.ExpectedWorktreeHEAD
	patch, captureErr := workspace.CaptureDirtyPatch(ctx, spec, meta.ExpectedWorktreeHEAD, workspace.MaxDirtyPatchBytes)
	var violation *workspace.GitStateViolationError
	if errors.As(captureErr, &violation) {
		return nil, captureErr
	}
	record.WorktreeDirty, record.PatchStatus = patch.Dirty, patch.PatchStatus
	if captureErr != nil {
		record.PatchStatus = "capture_failed"
	}
	record.PatchTruncated = record.PatchStatus == "truncated"
	record.ChangedFiles, record.DiffStat = patch.DiffStat.Files, workflow.DiffStat(patch.DiffStat)
	saved, err := persistFailedAttempt(store, spec.RunID, record, patch.Patch)
	if err != nil {
		return nil, err
	}
	return saved, captureErr
}

func persistFailedAttempt(store *storage.Store, runID string, record workflow.FailedAttemptRecord, patch []byte) (*workflow.FailedAttemptRecord, error) {
	record.CreatedAt = time.Now().UTC()
	if err := store.SaveFailedAttemptPatch(runID, &record, patch); err != nil {
		return nil, err
	}
	if err := store.RecordFailedAttempt(runID, record); err != nil {
		return nil, err
	}
	return &record, nil
}

func (m *worktreeCodeManager) CheckFailedBuild(ctx context.Context) error {
	return m.verifyBuilderState(ctx)
}

func (m *worktreeCodeManager) verifyBuilderState(ctx context.Context) error {
	// A timeout or cancellation of the Builder must still allow a Git check.
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return m.beforeBuild.VerifyUnchanged(checkCtx, m.spec, m.manifest.ActiveHead)
}

func (m *worktreeCodeManager) AfterBuild(ctx context.Context, planVersion int, mode workflow.ExecutionMode, stepID string) (*workflow.CodeCheckpoint, error) {
	if err := m.store.RequireNoResidualProcesses(m.spec.RunID); err != nil {
		return nil, err
	}
	if err := m.verifyBuilderState(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := m.checkPersistedState(); err != nil {
		return nil, err
	}
	checkpoint := workflow.CodeCheckpoint{
		ID: fmt.Sprintf("cp-%03d", len(m.manifest.Checkpoints)+1), Status: workflow.CodeCheckpointActive,
		Kind: workflow.CodeCheckpointPostBuild, PlanVersion: planVersion, ExecutionMode: mode,
		StepID: stepID, CreatedAt: time.Now().UTC(),
	}
	switch mode {
	case workflow.ExecutionModeVerifyRework:
		checkpoint.Kind = workflow.CodeCheckpointPostVerifyRepair
	case workflow.ExecutionModeReviewRework:
		checkpoint.Kind = workflow.CodeCheckpointPostReviewRepair
	}
	message := fmt.Sprintf("CSM %s %s (plan %d)", checkpoint.ID, checkpoint.Kind, planVersion)
	result, err := workspace.CommitCheckpoint(ctx, m.spec, m.manifest.ActiveHead, message)
	if err != nil {
		return nil, err
	}
	// Pin every checkpoint (including empty-diff checkpoints) in a private
	// create-only Git ref before persisting checkpoints.json and run.json.
	ref, err := workspace.CreateCheckpointRef(ctx, m.spec, checkpoint.ID, result.CommitSHA)
	if err != nil {
		return nil, err
	}
	checkpoint.CommitSHA, checkpoint.ParentSHA, checkpoint.GitRef = result.CommitSHA, result.ParentSHA, ref
	checkpoint.EmptyDiff, checkpoint.DiffStat = result.EmptyDiff, workflow.DiffStat(result.DiffStat)
	next := m.manifest
	next.ActiveHead = result.CommitSHA
	next.Checkpoints = append(slices.Clone(next.Checkpoints), checkpoint)
	if err := m.publish(next, checkpoint.ID); err != nil {
		return nil, err
	}
	return &checkpoint, nil
}

func (m *worktreeCodeManager) Rollback(ctx context.Context, target string, planVersion int) (*workflow.CodeCheckpoint, error) {
	if err := m.checkPersistedState(); err != nil {
		return nil, err
	}
	index, targetSHA, err := rollbackTarget(m.manifest, target)
	if err != nil {
		return nil, err
	}
	if err := workspace.VerifyExclusiveState(ctx, m.spec, m.manifest.ActiveHead, true); err != nil {
		return nil, err
	}
	if err := workspace.VerifyCheckpointRefs(ctx, m.spec, checkpointRefExpectations(m.manifest)); err != nil {
		return nil, err
	}
	if err := workspace.Rollback(ctx, m.spec, targetSHA, m.manifest.ActiveHead); err != nil {
		return nil, err
	}
	if err := workspace.VerifyCheckpointRefs(ctx, m.spec, checkpointRefExpectations(m.manifest)); err != nil {
		return nil, err
	}
	record := workflow.CodeRollback{
		TargetID: target, FromHead: m.manifest.ActiveHead, ToHead: targetSHA,
		PlanVersion: planVersion, RolledBackIDs: []string{}, CreatedAt: time.Now().UTC(),
	}
	next := m.manifest
	next.ActiveHead = targetSHA
	next.Checkpoints = slices.Clone(next.Checkpoints)
	for i := index + 1; i < len(next.Checkpoints); i++ {
		checkpoint := &next.Checkpoints[i]
		if checkpoint.Status == workflow.CodeCheckpointActive {
			checkpoint.Status = workflow.CodeCheckpointRolledBack
			record.RolledBackIDs = append(record.RolledBackIDs, checkpoint.ID)
		}
	}
	next.Rollbacks = append(slices.Clone(next.Rollbacks), record)
	lastID := ""
	checkpoint := next.LastActiveCheckpoint()
	if checkpoint != nil {
		lastID = checkpoint.ID
	}
	if err := m.publish(next, lastID); err != nil {
		return nil, err
	}
	return checkpoint, nil
}

func rollbackTarget(manifest workflow.CodeCheckpointManifest, target string) (int, string, error) {
	if target == "base" {
		return -1, manifest.BaseCommit, nil
	}
	for i, checkpoint := range manifest.Checkpoints {
		if checkpoint.ID == target && checkpoint.Status == workflow.CodeCheckpointActive {
			return i, checkpoint.CommitSHA, nil
		}
	}
	return 0, "", fmt.Errorf("rollback target %q is not an active code checkpoint", target)
}

// publish runs after Git has advanced to the next code state.
func (m *worktreeCodeManager) publish(next workflow.CodeCheckpointManifest, lastID string) error {
	sha, err := m.store.CommitCodeCheckpoints(m.spec.RunID, next)
	if err != nil {
		return err
	}
	if err := m.store.UpdateCodeCheckpointCommit(m.spec.RunID, sha, lastID, next.ActiveHead); err != nil {
		return err
	}
	m.manifest, m.manifestSHA = next, sha
	return nil
}

type worktreeVerificationError struct {
	code string
	err  error
}

func (e *worktreeVerificationError) Error() string     { return e.err.Error() }
func (e *worktreeVerificationError) ErrorCode() string { return e.code }
func (e *worktreeVerificationError) Unwrap() error     { return e.err }

func (m *worktreeCodeManager) BeforeVerify(ctx context.Context, checkpoint *workflow.CodeCheckpoint) error {
	if err := m.checkPersistedState(); err != nil {
		return err
	}
	active := m.manifest.LastActiveCheckpoint()
	if active == nil || checkpoint == nil || active.ID != checkpoint.ID ||
		active.CommitSHA != checkpoint.CommitSHA || checkpoint.CommitSHA != m.manifest.ActiveHead ||
		active.PlanVersion != checkpoint.PlanVersion {
		return errors.New("verification checkpoint does not match the active worktree HEAD")
	}
	if err := workspace.VerifyCheckpointRefs(ctx, m.spec, checkpointRefExpectations(m.manifest)); err != nil {
		return err
	}
	before, err := workspace.CaptureVerificationState(ctx, m.spec, m.manifest.ActiveHead)
	if err == nil {
		m.beforeVerify = before
	}
	return err
}

func (m *worktreeCodeManager) AfterVerify(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := m.beforeVerify.VerifyUnchanged(checkCtx, m.spec, m.manifest.ActiveHead); err != nil {
		if checkCtx.Err() != nil {
			return &worktreeVerificationError{code: "verification_integrity_error", err: errors.Join(err, checkCtx.Err())}
		}
		return &worktreeVerificationError{code: "verification_worktree_mutated", err: err}
	}
	if err := workspace.VerifyCheckpointRefs(checkCtx, m.spec, checkpointRefExpectations(m.manifest)); err != nil {
		return &worktreeVerificationError{code: "verification_worktree_mutated", err: err}
	}
	return m.checkPersistedState()
}

func (m *worktreeCodeManager) FinalizeDelivery(ctx context.Context, state workflow.State) (*workflow.DeliverySummary, error) {
	meta, err := m.loadPersistedState()
	if err != nil {
		return nil, err
	}
	var ref *workflow.VerificationReportRef
	if meta.RoleModes.Verifier == workflow.RoleModeCommand {
		ref = meta.LastVerification
		if err := m.verifyDelivery(state, meta.VerifierConfig, ref); err != nil {
			return nil, err
		}
	}
	if err := workspace.VerifyExclusiveState(ctx, m.spec, m.manifest.ActiveHead, true); err != nil {
		return nil, err
	}
	if err := workspace.VerifyCheckpointRefs(ctx, m.spec, checkpointRefExpectations(m.manifest)); err != nil {
		return nil, err
	}
	stat, err := workspace.DiffStatBetween(ctx, m.spec, m.manifest.BaseCommit, m.manifest.ActiveHead)
	if err != nil {
		return nil, err
	}
	delivery := &workflow.DeliverySummary{
		Branch: m.spec.Branch, FinalCommit: m.manifest.ActiveHead, WorktreeClean: true, DiffStat: workflow.DiffStat(stat),
		VerificationMode: workflow.RoleModeMock, CodeVerified: false,
		VerificationNote:     "The Mock Verifier simulates verification. Real code verification was not performed.",
		MainRepoDirtyAtStart: m.snapshot.MainRepoDirtyAtStart, MainRepoDirtyCount: m.snapshot.MainRepoDirtyCount,
		Limitations: []string{
			worktreeIsolationNote,
			"Code checkpoints track committed Git content. Rollback cleans untracked files using the target ignore rules and can replace ignored paths that obstruct tracked files.",
			"Code checkpoints store submodule commit references. Rollback and delivery do not restore or verify submodule contents.",
			"Code rollback affects only the managed worktree. Files written outside it remain outside the checkpoint history.",
		},
	}
	if ref != nil {
		delivery.VerificationMode = workflow.RoleModeCommand
		delivery.CodeVerified, delivery.GitCommitBound = true, true
		delivery.VerifiedCommit = ref.VerifiedCommit
		delivery.VerificationReportID, delivery.VerificationReportSHA256 = ref.VerifyID, ref.ReportSHA256
		delivery.VerificationNote = "Command verification passed on the delivered Git commit."
		delivery.Limitations = append(delivery.Limitations, verifier.Limitations()...)
	}
	return delivery, nil
}

func (m *worktreeCodeManager) verifyDelivery(state workflow.State, config workflow.VerifierConfig, ref *workflow.VerificationReportRef) error {
	unverified := func(message string) error {
		return &worktreeVerificationError{code: "unverified_delivery", err: errors.New(message)}
	}
	if ref == nil || state.Plan == nil || state.VerifyResult == nil || state.VerifyResult.Report == nil {
		return unverified("delivery requires persisted command verification for the active checkpoint")
	}
	report, err := m.store.LoadVerificationReport(m.spec.RunID, *ref)
	if err != nil {
		return &worktreeVerificationError{code: "verification_integrity_error", err: err}
	}
	if err := verifier.CheckInputs(report.Commands); err != nil {
		return &worktreeVerificationError{code: "verification_integrity_error", err: err}
	}
	if err := verifier.ValidateReportInvariants(report); err != nil {
		return &worktreeVerificationError{code: "verification_integrity_error", err: err}
	}
	_, digest, err := verifier.MergeCommands(config.Commands, state.Plan.VerificationCommands)
	checkpoint := m.manifest.LastActiveCheckpoint()
	result := state.VerifyResult
	if err != nil || checkpoint == nil || state.CodeCheckpoint == nil ||
		!report.Passed || report.Simulated || report.Integrity.WorktreeMutated || !report.GitCommitBound ||
		report.PlanVersion != state.PlanVersion || report.CommandSetSHA256 != digest ||
		report.CheckpointID != checkpoint.ID || report.VerifiedCommit != m.manifest.ActiveHead ||
		state.CodeCheckpoint.ID != checkpoint.ID || state.CodeCheckpoint.CommitSHA != m.manifest.ActiveHead ||
		checkpoint.PlanVersion != state.PlanVersion || state.CodeCheckpoint.PlanVersion != state.PlanVersion ||
		result.PlanVersion != state.PlanVersion || result.Simulated || !result.Passed || result.Report.VerifyID != ref.VerifyID || result.ReportSHA256 != ref.ReportSHA256 {
		return unverified("persisted command verification does not match the plan and final Git commit")
	}
	return nil
}
