// Package storage persists CSM workflow runs in local files.
package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/workflow"
)

// Legacy writers exist only in storage tests to construct and damage historical fixtures.
// Commit publishes a snapshot while the caller holds the run lock. The
// checkpoint, when present, has already been written by BlobStore.Set.
func (s *Store) Commit(run RunMetadata, trace workflow.ExecutionTrace) error {
	if run.StorageSchemaVersion == 0 {
		run.StorageSchemaVersion = StorageSchemaVersion
		if run.RoleModes.Builder == workflow.RoleModeExecutor && run.BuilderTransport == nil {
			run.BuilderTransport = &executor.ProxyConfig{}
		}
	}
	fingerprint, err := builderSnapshotDigest(run)
	if err != nil {
		return err
	}
	run.BuilderSnapshotSHA256 = fingerprint
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	dir, err := s.existingRunPath(run.RunID)
	if err != nil {
		return err
	}
	// The graph may have allocated steps since the caller took its metadata
	// snapshot. Preserve the allocation cursor from the durable record.
	previous, err := loadMetadata(dir, run.RunID, s.graphVersion)
	switch {
	case err == nil:
		if previous.BuilderSnapshotSHA256 != run.BuilderSnapshotSHA256 {
			return errors.New("committed builder snapshot cannot be changed")
		}
		run.FailedAttempts = previous.FailedAttempts
		run.NextStepSeq, run.LastStepID = previous.NextStepSeq, previous.LastStepID
		run.NextSessionEnvSeq = previous.NextSessionEnvSeq
		run.NextVerifySeq, run.LastVerification, run.VerificationHistory = previous.NextVerifySeq, previous.LastVerification, previous.VerificationHistory
		// Code updates are published while the graph is running. A workflow
		// snapshot must preserve the latest independently committed Git state.
		run.CodeCheckpointsSHA256 = previous.CodeCheckpointsSHA256
		run.LastCodeCheckpointID = previous.LastCodeCheckpointID
		run.ExpectedWorktreeHEAD = previous.ExpectedWorktreeHEAD
		run.WorktreeCleanedAt = previous.WorktreeCleanedAt
		if run.BuilderSession == nil {
			run.BuilderSession = previous.BuilderSession
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if err := verifyRunResources(dir, run); err != nil {
		return err
	}
	if _, err := loadRunCodeCheckpoints(dir, run); err != nil {
		return err
	}
	run.PreResumeBoundary = PreResumeBoundary{}
	run.RecoveryTracePending = nil
	run.Delivery = run.StateSnapshot.Delivery
	if run.StateSnapshot.BuilderSession != nil ||
		(run.StateSnapshot.BuildResult != nil && run.StateSnapshot.BuildResult.Observed != nil) {
		run.BuilderSession = run.StateSnapshot.BuilderSession
	}
	if run.RoleModes.Builder == workflow.RoleModeExecutor && run.NextStepSeq == 0 {
		run.NextStepSeq = 1
		run.NextSessionEnvSeq = 1
	}
	if err := validateSessionMetadata(run); err != nil {
		return err
	}
	if run.RoleModes.Verifier == workflow.RoleModeCommand && run.NextVerifySeq == 0 {
		run.NextVerifySeq = 1
	}
	if err := validateVerificationMetadata(run); err != nil {
		return verificationIntegrity(err)
	}
	var traceData bytes.Buffer
	encoder := json.NewEncoder(&traceData)
	completedSteps := 0
	for index, event := range trace.Events {
		if event.Sequence != index+1 {
			return fmt.Errorf("trace event %d has sequence %d", index+1, event.Sequence)
		}
		if err := encoder.Encode(event); err != nil {
			return fmt.Errorf("encode trace event %d: %w", event.Sequence, err)
		}
		if event.Type == workflow.TraceNodeFinished {
			completedSteps++
		}
	}
	if trace.CompletedSteps != completedSteps {
		return errors.New("trace completed step count does not match node finish events")
	}

	if run.Status.IsResumablePause() {
		if err := validatePause(run, trace.Events); err != nil {
			return err
		}
	}
	checkpoint, err := readRegularFile(filepath.Join(dir, checkpointFile))
	if err != nil && (!errors.Is(err, os.ErrNotExist) || run.Status.IsResumablePause()) {
		return fmt.Errorf("read checkpoint.bin: %w", err)
	}
	if err == nil && len(checkpoint) == 0 {
		return errors.New("checkpoint.bin is empty")
	}

	if err := writeAtomic(dir, traceFile, traceData.Bytes()); err != nil {
		return fmt.Errorf("write trace.jsonl: %w", err)
	}
	run.GraphVersion = s.graphVersion
	run.CompletedSteps = completedSteps
	run.CheckpointSHA256 = ""
	if len(checkpoint) > 0 {
		run.CheckpointSHA256 = digest(checkpoint)
	}
	run.TraceSHA256 = digest(traceData.Bytes())
	run.TraceEventCount = len(trace.Events)
	run.TraceLastSequence = len(trace.Events)
	run.StartedAt = trace.StartedAt
	run.FinishedAt = trace.FinishedAt
	run.UpdatedAt = time.Now().UTC()
	metadata, err := encodeMetadata(run)
	if err != nil {
		return err
	}
	if err := writeAtomic(dir, metadataFile, metadata); err != nil {
		return fmt.Errorf("commit run.json: %w", err)
	}
	return nil
}

// ValidateForResume checks the trace, metadata, checkpoint, and resources before any
// mutation. The caller holds the run lock through validation and resume.
func (s *Store) ValidateForResume(runID, expectedGraphVersion string) (RunSnapshot, error) {
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return RunSnapshot{}, err
	}
	snapshot, err := loadSnapshot(dir, runID, expectedGraphVersion)
	if err != nil {
		return RunSnapshot{}, err
	}
	if err := validateLastVerification(dir, snapshot.Metadata); err != nil {
		return RunSnapshot{}, err
	}
	if err := validatePause(snapshot.Metadata, snapshot.Trace.Events); err != nil {
		return RunSnapshot{}, err
	}
	if err := verifyCheckpoint(dir, snapshot.Metadata); err != nil {
		return RunSnapshot{}, err
	}
	if err := verifyRunResources(dir, snapshot.Metadata); err != nil {
		return RunSnapshot{}, err
	}
	snapshot.CodeCheckpoints, err = loadRunCodeCheckpoints(dir, snapshot.Metadata)
	if err != nil {
		return RunSnapshot{}, err
	}
	return snapshot, nil
}

// ValidateResumeAllocation rejects leftover allocations before the engine
// consumes a Builder interrupt. Reuse the crash-recovery cursor checks.
func (s *Store) ValidateResumeAllocation(run RunMetadata) error {
	dir, err := s.existingRunPath(run.RunID)
	if err != nil {
		return err
	}
	if entry, err := postBoundarySessionEnv(dir, run, run.NextSessionEnvSeq); err != nil || entry != "" {
		return errors.New("session directories do not match the saved allocation cursor")
	}
	if extra, _, err := s.HasPostBoundaryArtifacts(run.RunID, run.NextStepSeq, run.NextVerifySeq); err != nil || extra {
		return errors.New("artifact directories do not match the saved allocation cursors")
	}
	return nil
}

// MarkRunning publishes the resume transition before graph execution. The
// caller must first validate the snapshot and payload under the held run lock.
func (s *Store) MarkRunning(runID string) error {
	return s.MarkRunningWithTransport(runID, nil)
}

// MarkRunningWithTransport upgrades a schema 12 executor pause only when
// explicitly confirmed. The upgrade and the crash boundary share one rename.
func (s *Store) MarkRunningWithTransport(runID string, confirmed *executor.ProxyConfig) error {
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
	if err := validateLastVerification(dir, run); err != nil {
		return err
	}
	if !run.Status.IsResumablePause() {
		return fmt.Errorf("cannot resume run %q with status %q", runID, run.Status)
	}
	if _, err := loadRunCodeCheckpoints(dir, run); err != nil {
		return err
	}
	if confirmed != nil {
		if run.StorageSchemaVersion != LegacyStorageSchemaVersion || run.RoleModes.Builder != workflow.RoleModeExecutor {
			return errors.New("transport confirmation requires a legacy executor pause")
		}
		run.StorageSchemaVersion, run.BuilderTransport = StorageSchemaVersion, confirmed
		run.BuilderSnapshotSHA256, err = builderSnapshotDigest(run)
		if err != nil {
			return err
		}
	}
	if err := flushRecoveryTrace(dir, &run); err != nil {
		return err
	}
	now := time.Now().UTC()
	fingerprint, err := pauseBoundaryDigest(run)
	if err != nil {
		return err
	}
	usageSHA256, err := s.recoveryUsageDigest(run)
	if err != nil {
		return err
	}
	run.PreResumeBoundary = PreResumeBoundary{
		Active: true, PriorPauseStatus: run.Status, UsageSHA256: usageSHA256, BoundaryStepSeq: run.NextStepSeq, BoundarySessionEnvSeq: run.NextSessionEnvSeq,
		BoundaryVerifySeq: run.NextVerifySeq, BoundaryCheckpointID: run.LastCodeCheckpointID,
		BoundaryHead: run.ExpectedWorktreeHEAD, StartedAt: now, PauseSHA256: fingerprint,
	}
	run.Status = workflow.StatusRunning
	run.UpdatedAt = now
	metadata, err := encodeMetadata(run)
	if err != nil {
		return err
	}
	if err := writeAtomic(dir, metadataFile, metadata); err != nil {
		return fmt.Errorf("mark run running: %w", err)
	}
	return nil
}

// AllocateStep reserves a step under the caller's held run lock.
func (s *Store) AllocateStep(runID, executorName string, mode workflow.ExecutionMode) (StepAllocation, error) {
	return s.AllocateStepForSession(runID, executorName, mode, "", "")
}

// AllocateStepForSession records the session action selected for this invocation.
// The caller holds the run lock until execution and its final Commit complete.
func (s *Store) AllocateStepForSession(runID, executorName string, mode workflow.ExecutionMode, action workflow.SessionAction, targetEnvID string) (_ StepAllocation, allocErr error) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if !registry.ValidName(executorName) {
		return StepAllocation{}, errors.New("executor name must be a safe directory name")
	}
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return StepAllocation{}, err
	}
	run, err := loadMetadata(dir, runID, s.graphVersion)
	if err != nil {
		return StepAllocation{}, err
	}
	if run.Status != workflow.StatusRunning || run.RoleModes.Builder != workflow.RoleModeExecutor ||
		run.ExecutorSelection.Builder != executorName || run.Workspace == "" {
		return StepAllocation{}, errors.New("step allocation requires a running workflow with the selected executor and workspace")
	}
	if action == "" {
		action = run.BuilderPolicy.SessionAction
	}
	if action == "" {
		action = workflow.SessionActionNew
	}
	switch action {
	case workflow.SessionActionNew, workflow.SessionActionContinue, workflow.SessionActionRecoverTurn:
	default:
		return StepAllocation{}, errors.New("invalid step session action")
	}
	if !validExecutionMode(mode) {
		return StepAllocation{}, errors.New("invalid builder execution mode")
	}
	if run.NextStepSeq < 1 || run.NextStepSeq == math.MaxInt {
		return StepAllocation{}, errors.New("step sequence is out of range")
	}
	if err := verifyRunResources(dir, run); err != nil {
		return StepAllocation{}, err
	}

	if run.NextSessionEnvSeq < 1 || run.NextSessionEnvSeq == math.MaxInt {
		return StepAllocation{}, errors.New("session environment sequence is out of range")
	}
	newSession := action == workflow.SessionActionNew
	envID := targetEnvID
	if newSession {
		if envID != "" {
			return StepAllocation{}, errors.New("new session cannot reuse a target environment")
		}
		envID = fmt.Sprintf("env-%03d", run.NextSessionEnvSeq)
	} else {
		seq, valid := workflow.ParseSessionEnvID(envID)
		if !valid || seq >= run.NextSessionEnvSeq {
			return StepAllocation{}, errors.New("continuation requires an allocated session environment ID")
		}
	}

	allocation, err := reserveStep(dir, run, mode, action, envID)
	if err != nil {
		return StepAllocation{}, err
	}
	stepID, now, newSession := allocation.StepID, time.Now().UTC(), action == workflow.SessionActionNew
	defer func() {
		if allocErr != nil {
			if current, e := readMetadata(dir); e == nil && current.LastStepID != stepID {
				os.RemoveAll(allocation.StepArtifactDir)
				if newSession {
					os.RemoveAll(allocation.SessionDataDir)
				}
			}
		}
	}()
	run.NextStepSeq++
	if newSession {
		run.NextSessionEnvSeq++
	}
	run.LastStepID, run.UpdatedAt = stepID, now
	data, err := encodeMetadata(run)
	if err != nil {
		return StepAllocation{}, err
	}
	if err := writeAtomic(dir, metadataFile, data); err != nil {
		// A directory sync can fail after atomic publication. Preserve the
		// reservation when metadata is visible or its state is uncertain.
		return StepAllocation{}, fmt.Errorf("publish step reservation: %w", err)
	}
	return allocation, nil
}

// BlobStore reads and writes raw checkpoints addressed by run ID.
type BlobStore struct{ store *Store }

func (s *Store) BlobStore() BlobStore { return BlobStore{store: s} }

func (blobs BlobStore) Get(ctx context.Context, id string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	dir, err := blobs.store.existingRunPath(id)
	if err == nil {
		data, err := readRegularFile(filepath.Join(dir, checkpointFile))
		if err == nil {
			if len(data) == 0 {
				return nil, false, errors.New("checkpoint.bin is empty")
			}
			return data, true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("read checkpoint.bin: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	return nil, false, nil
}

// Set writes the checkpoint while the caller holds the run lock.
func (blobs BlobStore) Set(ctx context.Context, id string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(data) == 0 {
		return errors.New("checkpoint must be non-empty")
	}
	dir, err := blobs.store.existingRunPath(id)
	if err != nil {
		return err
	}
	if err := writeAtomic(dir, checkpointFile, data); err != nil {
		return fmt.Errorf("write checkpoint.bin: %w", err)
	}
	return nil
}

func encodeMetadata(run RunMetadata) ([]byte, error) {
	data, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode run.json: %w", err)
	}
	return append(data, '\n'), nil
}
