package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

type PreResumeBoundary struct {
	Active                bool            `json:"active"`
	PriorPauseStatus      workflow.Status `json:"prior_pause_status"`
	BoundaryStepSeq       int             `json:"boundary_step_seq"`
	BoundarySessionEnvSeq int             `json:"boundary_session_env_seq"`
	BoundaryVerifySeq     int             `json:"boundary_verify_seq"`
	BoundaryCheckpointID  string          `json:"boundary_checkpoint_id,omitempty"`
	BoundaryHead          string          `json:"boundary_head,omitempty"`
	StartedAt             time.Time       `json:"started_at"`
	UsageSHA256           string          `json:"usage_sha256"`
	PauseSHA256           string          `json:"pause_sha256"`
}

type RecoveryAssessment struct {
	RunID                      string                        `json:"run_id"`
	Status                     workflow.Status               `json:"status"`
	Boundary                   PreResumeBoundary             `json:"pre_resume_boundary"`
	NextStepSeq                int                           `json:"next_step_seq"`
	NextSessionEnvSeq          int                           `json:"next_session_env_seq"`
	NextVerifySeq              int                           `json:"next_verify_seq"`
	ResidualProcessActive      bool                          `json:"residual_process_active"`
	ResidualProcessSteps       []string                      `json:"residual_process_steps"`
	ProcessDetectionScope      string                        `json:"process_detection_scope"`
	ProcessDetectionLimitation string                        `json:"process_detection_limitation"`
	CheckpointIntact           bool                          `json:"checkpoint_intact"`
	TraceIntact                bool                          `json:"trace_intact"`
	WorktreeOwnershipIntact    bool                          `json:"worktree_ownership_intact"`
	WorktreeClean              bool                          `json:"worktree_clean"`
	CheckpointRefsIntact       bool                          `json:"checkpoint_refs_intact"`
	CanRecoverToPause          bool                          `json:"can_recover_to_pause"`
	CanAbort                   bool                          `json:"can_abort"`
	BlockingDetails            map[string]string             `json:"blocking_details,omitempty"`
	BlockingReasons            []string                      `json:"blocking_reasons"`
	CrashAborted               bool                          `json:"crash_aborted,omitempty"`
	FailedAttempt              *workflow.FailedAttemptRecord `json:"failed_attempt,omitempty"`
	Error                      *workflow.ErrorInfo           `json:"error,omitempty"`
}

type RecoveryError struct {
	Code    string
	Message string
}

func (e *RecoveryError) Error() string     { return e.Message }
func (e *RecoveryError) ErrorCode() string { return e.Code }

func pauseBoundaryDigest(run RunMetadata) (string, error) {
	run.Status = run.StateSnapshot.Status
	run.PreResumeBoundary = PreResumeBoundary{}
	run.UpdatedAt = time.Time{}
	data, err := encodeMetadata(run)
	return digest(data), err
}

func (s *Store) recoveryUsageDigest(run RunMetadata) (string, error) {
	data, err := json.Marshal(s.SummarizeRunUsage(run.RunID, run))
	return digest(data), err
}

// SaveFailedAttemptPatch persists the exact evidence bytes before the record is
// published. Callers must hold the run lock.
func (s *Store) SaveFailedAttemptPatch(runID string, record *workflow.FailedAttemptRecord, patch []byte) error {
	dir, err := s.failedAttemptDir(runID, *record, true)
	if err != nil {
		return err
	}
	if len(patch) > workspace.MaxDirtyPatchBytes {
		return errors.New("failed attempt patch exceeds the storage limit")
	}
	record.PatchPath = filepath.Join(dir, "failed.patch")
	record.PatchSHA256 = digest(patch)
	return writeAtomic(dir, "failed.patch", patch)
}

// RecordFailedAttempt publishes or updates the record for one failed step.
// A rollback may only follow successful publication of the patch and record.
func (s *Store) RecordFailedAttempt(runID string, record workflow.FailedAttemptRecord) error {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return err
	}
	run, err := loadMetadata(dir, runID, s.graphVersion)
	if err != nil {
		return err
	}
	if run.Status != workflow.StatusRunning {
		return errors.New("failed attempts require a running workflow")
	}
	artifact, err := s.failedAttemptDir(runID, record, false)
	if err != nil {
		return err
	}
	if err := verifyFailedPatch(artifact, record); err != nil {
		return err
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomic(artifact, "failed-attempt.json", append(data, '\n')); err != nil {
		return err
	}
	for i, old := range run.FailedAttempts {
		if old.StepID == record.StepID && old.PatchPath == record.PatchPath {
			run.FailedAttempts[i] = record
			return writeMetadataUpdate(dir, run)
		}
	}
	run.FailedAttempts = append(run.FailedAttempts, record)
	return writeMetadataUpdate(dir, run)
}

func verifyFailedPatch(dir string, record workflow.FailedAttemptRecord) error {
	path := filepath.Join(dir, "failed.patch")
	if record.PatchPath != path {
		return errors.New("failed attempt patch path does not match its private directory")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() > workspace.MaxDirtyPatchBytes {
		return errors.New("failed attempt patch is not a private bounded file")
	}
	switch record.PatchStatus {
	case "complete", "truncated":
		if info.Size() == 0 || record.PatchTruncated != (record.PatchStatus == "truncated") {
			return errors.New("failed attempt patch status disagrees with saved bytes")
		}
	case "capture_failed", "empty":
		if info.Size() != 0 || record.PatchTruncated {
			return errors.New("empty or failed capture must have an empty patch")
		}
	default:
		return errors.New("invalid failed attempt patch status")
	}
	patch, err := readRegularFile(path)
	if err != nil {
		return err
	}
	if digest(patch) != record.PatchSHA256 {
		return errors.New("failed attempt patch SHA-256 mismatch")
	}
	return nil
}

func (s *Store) failedAttemptDir(runID string, record workflow.FailedAttemptRecord, create bool) (string, error) {
	runDir, err := s.existingRunPath(runID)
	if err != nil {
		return "", err
	}
	root := filepath.Join(runDir, "artifacts")
	if record.FailureCode == "crash_aborted" {
		dir := filepath.Join(root, "crash")
		if create {
			if err := ensurePrivateDir(root); err != nil {
				return "", err
			}
			return dir, ensurePrivateDir(dir)
		}
		if err := checkPrivateDir(root); err != nil {
			return "", err
		}
		return dir, checkPrivateDir(dir)
	}
	if err := checkPrivateDir(root); err != nil {
		return "", err
	}
	if !validStepID(record.StepID) {
		return "", errors.New("invalid failed Builder step ID")
	}
	dir := filepath.Join(root, record.StepID)
	intent, err := loadStepIntent(dir, runID)
	if err != nil {
		return "", err
	}
	if intent.StepID != record.StepID || intent.ExecutionMode != record.ExecutionMode {
		return "", errors.New("failed attempt does not match its allocated Builder step")
	}
	return dir, nil
}

func (s *Store) recoveryArtifacts(runID string) (string, []os.DirEntry, error) {
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return "", nil, err
	}
	dir = filepath.Join(dir, "artifacts")
	if err := checkPrivateDir(dir); errors.Is(err, os.ErrNotExist) {
		return dir, nil, nil
	} else if err != nil {
		return "", nil, err
	}
	entries, err := os.ReadDir(dir)
	return dir, entries, err
}

func (s *Store) ProbeResidualProcesses(runID string) ([]string, error) {
	dir, entries, err := s.recoveryArtifacts(runID)
	if err != nil {
		return nil, err
	}
	active := []string{}
	var probeErr error
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "step-") {
			continue
		}
		held, err := executor.ProbeStepProcessLock(filepath.Join(dir, entry.Name()))
		if err != nil {
			probeErr = errors.Join(probeErr, fmt.Errorf("%s: %w", entry.Name(), err))
		}
		if held {
			active = append(active, entry.Name())
		}
	}
	return active, probeErr
}

func (s *Store) RequireNoResidualProcesses(runID string) error {
	active, err := s.ProbeResidualProcesses(runID)
	if len(active) != 0 {
		return &RecoveryError{"residual_process_running", "inherited exec.lock held by " + strings.Join(active, ", ")}
	}
	if err != nil {
		return &RecoveryError{"residual_process_probe_failed", err.Error()}
	}
	return nil
}

func (s *Store) HasPostBoundaryArtifacts(runID string, stepSeq, verifySeq int) (bool, string, error) {
	_, entries, err := s.recoveryArtifacts(runID)
	if err != nil {
		return false, "", err
	}
	for _, entry := range entries {
		name := entry.Name()
		if digits, ok := strings.CutPrefix(name, "step-"); ok {
			digits, _, separated := strings.Cut(digits, "-")
			seq, err := strconv.Atoi(digits)
			if !entry.IsDir() || !separated || err != nil || seq < 1 || fmt.Sprintf("%03d", seq) != digits || seq >= stepSeq {
				return true, name, nil
			}
		}
		if strings.HasPrefix(name, "verify-") {
			if seq := verificationSeq(name); !entry.IsDir() || seq == 0 || seq >= verifySeq {
				return true, name, nil
			}
		}
	}
	return false, "", nil
}

func postBoundarySessionEnv(runDir string, run RunMetadata, boundary int) (string, error) {
	if run.RoleModes.Builder != workflow.RoleModeExecutor {
		return "", nil
	}
	executors := filepath.Join(runDir, "executors")
	scope := filepath.Join(executors, executorScope(run.ExecutorSelection))
	sessions := filepath.Join(scope, "sessions")
	for _, dir := range []string{executors, scope, sessions} {
		if err := checkPrivateDir(dir); errors.Is(err, os.ErrNotExist) {
			if run.BuilderSession == nil {
				return "", nil
			}
			return "", errors.New("the paused Builder session environment is missing")
		} else if err != nil {
			return "", err
		}
	}
	entries, err := os.ReadDir(sessions)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		seq, valid := workflow.ParseSessionEnvID(entry.Name())
		if !valid || !entry.IsDir() || seq >= boundary {
			return entry.Name(), nil
		}
		if err := checkPrivateDir(filepath.Join(sessions, entry.Name())); err != nil {
			return "", err
		}
	}
	if run.BuilderSession != nil {
		if err := checkPrivateDir(filepath.Join(sessions, run.BuilderSession.EnvID)); err != nil {
			return "", err
		}
	}
	return "", nil
}

// AssessRecovery reads the abandoned run under the caller's run lock.
func (s *Store) AssessRecovery(ctx context.Context, runID string) (RunMetadata, RecoveryAssessment, error) {
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return RunMetadata{}, RecoveryAssessment{}, err
	}
	run, err := loadMetadata(dir, runID, s.graphVersion)
	if err != nil {
		return run, RecoveryAssessment{}, err
	}
	if run.Status != workflow.StatusRunning {
		return run, RecoveryAssessment{}, &RecoveryError{"run_not_running", fmt.Sprintf("cannot recover run %q with status %q", runID, run.Status)}
	}
	b := run.PreResumeBoundary
	a := RecoveryAssessment{
		RunID: runID, Status: run.Status, Boundary: b, NextStepSeq: run.NextStepSeq, NextVerifySeq: run.NextVerifySeq,
		NextSessionEnvSeq:          run.NextSessionEnvSeq,
		ProcessDetectionScope:      "inherited_exec_lock",
		ProcessDetectionLimitation: "A detached descendant that closes inherited descriptors (including FD_CLOEXEC across exec) and leaves the process group via setsid can survive undetected. Absence requires OS-level containment.",
		BlockingReasons:            []string{},
	}
	block := func(reason string) { a.BlockingReasons = append(a.BlockingReasons, reason) }
	blockWithError := func(reason string, err error) {
		block(reason)
		if a.BlockingDetails == nil {
			a.BlockingDetails = make(map[string]string)
		}
		a.BlockingDetails[reason] = err.Error()
	}
	active, probeErr := s.ProbeResidualProcesses(runID)
	a.ResidualProcessSteps, a.ResidualProcessActive = active, len(active) != 0
	a.CanAbort = probeErr == nil && !a.ResidualProcessActive
	if a.ResidualProcessActive {
		block("residual_process_running")
	}
	if probeErr != nil {
		blockWithError("residual_process_probe_failed", probeErr)
	}
	if !b.Active || !b.PriorPauseStatus.IsResumablePause() {
		block("no_pre_resume_boundary")
	}
	if b.Active {
		if b.BoundaryStepSeq != run.NextStepSeq {
			block("step_cursor_changed")
		}
		if b.BoundarySessionEnvSeq != run.NextSessionEnvSeq {
			block("session_environment_cursor_changed")
		}
		if name, err := postBoundarySessionEnv(dir, run, b.BoundarySessionEnvSeq); err != nil {
			blockWithError("session_environment_scan_failed", err)
		} else if name != "" {
			block("post_boundary_session_environment:" + name)
		}
		if b.BoundaryVerifySeq != run.NextVerifySeq {
			block("verification_cursor_changed")
		}
		if post, name, err := s.HasPostBoundaryArtifacts(runID, b.BoundaryStepSeq, b.BoundaryVerifySeq); err != nil {
			blockWithError("artifact_scan_failed", err)
		} else if post {
			block("post_boundary_artifact:" + name)
		}
		if b.BoundaryHead != run.ExpectedWorktreeHEAD || b.BoundaryCheckpointID != run.LastCodeCheckpointID {
			block("code_checkpoint_boundary_changed")
		}
		if hash, err := pauseBoundaryDigest(run); err != nil || hash != b.PauseSHA256 || run.StateSnapshot.Status != b.PriorPauseStatus {
			block("pause_metadata_changed")
		}
		if hash, err := s.recoveryUsageDigest(run); err != nil || hash != b.UsageSHA256 {
			block("step_usage_changed")
		}
	}
	if run.WorkspaceSpec.Mode != workflow.WorkspaceModeWorktree {
		block("worktree_required")
	} else {
		m, manifestErr := loadRunCodeCheckpoints(dir, run)
		spec := workspace.WorktreeSpec{
			RunID: runID, RunDir: filepath.Dir(run.WorkspaceSpec.WorktreePath),
			RepoRoot: run.WorkspaceSpec.RepoRoot, WorktreePath: run.WorkspaceSpec.WorktreePath,
			WorktreeGitDir: run.WorkspaceSpec.WorktreeGitDir, Branch: run.WorkspaceSpec.Branch,
		}
		canonical, ownershipErr := filepath.EvalSymlinks(dir)
		if ownershipErr == nil && (spec.RunDir != canonical || run.Workspace != spec.WorktreePath || !run.WorktreeCleanedAt.IsZero()) {
			ownershipErr = errors.New("saved worktree identity is outside the active run checkout")
		}
		if ownershipErr == nil {
			ownershipErr = workspace.VerifyExclusiveState(ctx, spec, run.ExpectedWorktreeHEAD, false)
		}
		if ownershipErr != nil {
			blockWithError("worktree_ownership_invalid", ownershipErr)
		} else {
			a.WorktreeOwnershipIntact = true
			if err := workspace.VerifyExclusiveState(ctx, spec, run.ExpectedWorktreeHEAD, true); err != nil {
				blockWithError("worktree_dirty", err)
			} else {
				a.WorktreeClean = true
			}
		}
		if manifestErr != nil {
			blockWithError("code_checkpoint_manifest_invalid", manifestErr)
		} else {
			refs := make([]workspace.CheckpointRef, 0, len(m.Checkpoints))
			for _, cp := range m.Checkpoints {
				refs = append(refs, workspace.CheckpointRef{ID: cp.ID, Ref: cp.GitRef, CommitSHA: cp.CommitSHA})
			}
			if err := workspace.VerifyCheckpointRefs(ctx, spec, refs); err != nil {
				blockWithError("checkpoint_refs_invalid", err)
			} else {
				a.CheckpointRefsIntact = true
			}
		}
	}
	snapshot, traceErr := loadTrace(dir, run)
	a.TraceIntact = traceErr == nil
	if !a.TraceIntact {
		blockWithError("trace_integrity_failed", traceErr)
	}
	paused := run
	paused.Status = b.PriorPauseStatus
	checkpointErr := verifyCheckpoint(dir, paused)
	if checkpointErr == nil && run.CheckpointSHA256 == "" {
		checkpointErr = errors.New("no committed checkpoint SHA-256")
	}
	a.CheckpointIntact = checkpointErr == nil
	if !a.CheckpointIntact {
		blockWithError("checkpoint_integrity_failed", checkpointErr)
	}
	if a.TraceIntact && b.Active {
		if err := validatePause(paused, snapshot.Trace.Events); err != nil {
			blockWithError("pending_interrupt_invalid", err)
		}
	}
	if err := validateLastVerification(dir, paused); err != nil {
		blockWithError("last_verification_invalid", err)
	}
	if err := verifyRunResources(dir, run); err != nil {
		blockWithError("run_resources_invalid", err)
	}
	a.CanRecoverToPause = len(a.BlockingReasons) == 0
	return run, a, nil
}

// RecoverToPause rechecks the boundary and appends recovery evidence under the
// caller's run lock. It does not read Eino state or write its checkpoint.
func (s *Store) RecoverToPause(runID, reason, inspectionSHA256 string) (RunMetadata, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	run, a, err := s.AssessRecovery(ctx, runID)
	if err != nil {
		return run, err
	}
	if err := s.RequireNoResidualProcesses(runID); err != nil {
		return run, err
	}
	if !a.CanRecoverToPause {
		return run, &RecoveryError{"recovery_unsafe", strings.Join(a.BlockingReasons, ", ")}
	}
	checkout, err := workspace.InspectionDigest(ctx, run.WorkspaceSpec.WorktreePath)
	if err != nil {
		return run, err
	}
	if inspectionSHA256 != "" && inspectionSHA256 != checkout {
		return run, &RecoveryError{"recovery_unsafe", "worktree inspection digest changed during recovery"}
	}
	refs, err := workspace.InspectionReftableDigest(ctx, run.WorkspaceSpec.WorktreeGitDir)
	if err != nil {
		return run, err
	}
	run.WorktreeInspectionSHA256, run.WorktreeReftableSHA256 = checkout, refs
	return s.publishRecovery(run, run.PreResumeBoundary.PriorPauseStatus, reason)
}

// RecoverAbort preserves the checkpoint and closes the abandoned run under the
// caller's run lock. The supplied evidence, if any, must already be durable.
func (s *Store) RecoverAbort(runID, reason string, attempt *workflow.FailedAttemptRecord) (RunMetadata, error) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return RunMetadata{}, err
	}
	run, err := loadMetadata(dir, runID, s.graphVersion)
	if err != nil {
		return run, err
	}
	if run.Status != workflow.StatusRunning {
		return run, &RecoveryError{"run_not_running", "only an abandoned running run can be aborted"}
	}
	if err := s.RequireNoResidualProcesses(runID); err != nil {
		return run, err
	}
	if attempt != nil {
		found := false
		for _, saved := range run.FailedAttempts {
			if saved.PatchPath == attempt.PatchPath && saved.PatchSHA256 == attempt.PatchSHA256 {
				found = true
				break
			}
		}
		if !found {
			return run, errors.New("crash evidence must be recorded before abort")
		}
	}
	return s.publishRecovery(run, workflow.StatusAborted, reason)
}

func (s *Store) publishRecovery(run RunMetadata, status workflow.Status, reason string) (RunMetadata, error) {
	dir, err := s.existingRunPath(run.RunID)
	if err != nil {
		return run, err
	}
	var trace bytes.Buffer
	snapshot, traceErr := loadTrace(dir, run)
	if traceErr == nil {
		data, err := readCommittedTrace(dir, run)
		if err != nil {
			return run, errors.New("trace changed during recovery")
		}
		trace.Write(data)
		if len(data) > 0 && data[len(data)-1] != '\n' {
			trace.WriteByte('\n')
		}
	} else if status == workflow.StatusAborted {
		data, readErr := readRegularFile(filepath.Join(dir, traceFile))
		if readErr == nil {
			if err := writeAtomic(dir, "crash-trace-"+digest(data)+".jsonl", data); err != nil {
				return run, err
			}
		}
		run.CompletedSteps, run.TraceEventCount, run.TraceLastSequence = 0, 0, 0
	} else {
		return run, traceErr
	}
	now := time.Now().UTC()
	run.Status, run.StateSnapshot.Status, run.UpdatedAt = status, status, now
	run.PreResumeBoundary = PreResumeBoundary{}
	event := workflow.TraceEvent{
		Sequence: len(snapshot.Trace.Events) + 1, Timestamp: now, Type: workflow.TraceCrashRecovered,
		Status: status, Summary: reason, Segment: run.ResumeCount, PlanVersion: run.StateSnapshot.PlanVersion,
	}
	if run.PendingInterrupt != nil {
		event.InterruptID = run.PendingInterrupt.InterruptID
	}
	if traceErr != nil {
		event.Details = map[string]any{"prior_trace_error": traceErr.Error()}
	}
	encoder := json.NewEncoder(&trace)
	if err := encoder.Encode(event); err != nil {
		return run, err
	}
	if status == workflow.StatusAborted {
		run.PendingInterrupt = nil
		run.CrashAborted, run.FinishedAt = true, now
		run.Error = &workflow.ErrorInfo{Code: "crash_aborted", Message: reason}
		run.StateSnapshot.Error = run.Error
		event.Sequence++
		event.Type, event.InterruptID, event.Error = workflow.TraceRunFinished, "", run.Error
		event.DurationMs = now.Sub(run.StartedAt).Milliseconds()
		if err := encoder.Encode(event); err != nil {
			return run, err
		}
	} else {
		run.StateSnapshot.ForceNewBuilderSession = true
	}
	run.TraceEventCount, run.TraceLastSequence = event.Sequence, event.Sequence
	run.TraceSHA256 = digest(trace.Bytes())
	// Publish the state and its complete trace atomically in run.json. A
	// second crash before trace.jsonl is materialized leaves a readable state.
	run.RecoveryTracePending = trace.Bytes()
	if err := writeMetadataUpdate(dir, run); err != nil {
		return run, err
	}
	if err := flushRecoveryTrace(dir, &run); err != nil {
		return run, err
	}
	return run, writeMetadataUpdate(dir, run)
}

func flushRecoveryTrace(dir string, run *RunMetadata) error {
	if len(run.RecoveryTracePending) == 0 {
		return nil
	}
	data, err := readCommittedTrace(dir, *run)
	if err != nil {
		return err
	}
	if err := writeAtomic(dir, traceFile, data); err != nil {
		return err
	}
	run.RecoveryTracePending = nil
	return nil
}
