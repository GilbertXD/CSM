// Package storage persists CSM workflow runs in local files.
package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/GilbertXD/CSM/internal/mockagent"
	"github.com/GilbertXD/CSM/internal/workflow"
)

const (
	StorageSchemaVersion = 1
	metadataFile         = "run.json"
	traceFile            = "trace.jsonl"
	checkpointFile       = "checkpoint.bin"
)

var ErrRunExists = errors.New("run already exists")

type RunMetadata struct {
	StorageSchemaVersion int                        `json:"storage_schema_version"`
	GraphVersion         string                     `json:"graph_version"`
	RunID                string                     `json:"run_id"`
	TaskID               string                     `json:"task_id"`
	Requirement          string                     `json:"requirement"`
	Status               workflow.Status            `json:"status"`
	Limits               workflow.RunLimits         `json:"limits"`
	RoleModes            workflow.RoleModes         `json:"role_modes"`
	ExecutorMode         string                     `json:"executor_mode"`
	Simulated            bool                       `json:"simulated"`
	Disclaimer           string                     `json:"disclaimer"`
	MockConfig           mockagent.Config           `json:"mock_config"`
	MockCursors          mockagent.Cursors          `json:"mock_cursors"`
	CompletedSteps       int                        `json:"completed_steps"`
	ResumeCount          int                        `json:"resume_count"`
	PendingInterrupt     *workflow.PendingInterrupt `json:"pending_interrupt"`
	StateSnapshot        workflow.State             `json:"state_snapshot"`
	Error                *workflow.ErrorInfo        `json:"error"`
	CheckpointSHA256     string                     `json:"checkpoint_sha256"`
	TraceSHA256          string                     `json:"trace_sha256"`
	TraceEventCount      int                        `json:"trace_event_count"`
	TraceLastSequence    int                        `json:"trace_last_sequence"`
	StartedAt            time.Time                  `json:"started_at"`
	FinishedAt           time.Time                  `json:"finished_at"`
	UpdatedAt            time.Time                  `json:"updated_at"`
}

type RunSnapshot struct {
	Metadata   RunMetadata
	Trace      workflow.ExecutionTrace
	ActiveLock bool
}

type Store struct {
	root         string
	graphVersion string
}

func New(stateDir, graphVersion string) (*Store, error) {
	if stateDir == "" || graphVersion == "" {
		return nil, errors.New("state directory and graph version are required")
	}
	root, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, fmt.Errorf("resolve state directory: %w", err)
	}
	return &Store{root: root, graphVersion: graphVersion}, nil
}

// CreateRun reserves a new run directory and returns its held lock.
func (s *Store) CreateRun(runID string) (*RunLock, error) {
	dir, err := s.runPath(runID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	if err := os.Mkdir(dir, 0o700); errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("%w: %q", ErrRunExists, runID)
	} else if err != nil {
		return nil, fmt.Errorf("create run directory: %w", err)
	}
	if err := syncDirectory(s.root); err != nil {
		return nil, fmt.Errorf("sync state directory: %w", err)
	}
	return createRunLock(dir, runID)
}

// LockRun acquires the existing run lock without waiting or creating files.
func (s *Store) LockRun(runID string) (*RunLock, error) {
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return nil, err
	}
	return openRunLock(dir, runID)
}

// Commit publishes a snapshot while the caller holds the run lock. The
// checkpoint, when present, has already been written by BlobStore.Set.
func (s *Store) Commit(run RunMetadata, trace workflow.ExecutionTrace) error {
	dir, err := s.existingRunPath(run.RunID)
	if err != nil {
		return err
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

	if run.Status == workflow.StatusInterrupted {
		if err := validatePause(run, trace.Events); err != nil {
			return err
		}
	}
	checkpoint, err := readRegularFile(filepath.Join(dir, checkpointFile))
	if err != nil && (!errors.Is(err, os.ErrNotExist) || run.Status == workflow.StatusInterrupted) {
		return fmt.Errorf("read checkpoint.bin: %w", err)
	}
	if err == nil && len(checkpoint) == 0 {
		return errors.New("checkpoint.bin is empty")
	}

	if err := writeAtomic(dir, traceFile, traceData.Bytes()); err != nil {
		return fmt.Errorf("write trace.jsonl: %w", err)
	}
	run.StorageSchemaVersion = StorageSchemaVersion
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

// LoadStatus checks the committed snapshot and probes the run lock without
// writing to disk. A running graph may be publishing a new checkpoint.
func (s *Store) LoadStatus(runID string) (RunSnapshot, error) {
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return RunSnapshot{}, err
	}
	snapshot, err := loadSnapshot(dir, runID, s.graphVersion)
	if err != nil {
		return RunSnapshot{}, err
	}
	run := snapshot.Metadata
	if run.Status == workflow.StatusInterrupted {
		if err := validatePause(run, snapshot.Trace.Events); err != nil {
			return RunSnapshot{}, err
		}
	}
	if run.Status != workflow.StatusRunning {
		if err := verifyCheckpoint(dir, run); err != nil {
			return RunSnapshot{}, err
		}
	}

	lock, err := openRunLock(dir, runID)
	var contention *ErrRunLocked
	switch {
	case err == nil:
		if err := lock.Close(); err != nil {
			return RunSnapshot{}, err
		}
	case errors.As(err, &contention):
		snapshot.ActiveLock = true
	default:
		return RunSnapshot{}, err
	}
	return snapshot, nil
}

// ValidateForResume checks the trace, metadata, and checkpoint before any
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
	if err := validatePause(snapshot.Metadata, snapshot.Trace.Events); err != nil {
		return RunSnapshot{}, err
	}
	if err := verifyCheckpoint(dir, snapshot.Metadata); err != nil {
		return RunSnapshot{}, err
	}
	return snapshot, nil
}

// MarkRunning publishes the resume transition before graph execution. The
// caller must first validate the snapshot and payload under the held run lock.
func (s *Store) MarkRunning(runID string) error {
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return err
	}
	run, err := loadMetadata(dir, runID, s.graphVersion)
	if err != nil {
		return err
	}
	if run.Status != workflow.StatusInterrupted {
		return fmt.Errorf("cannot resume run %q with status %q", runID, run.Status)
	}
	run.Status = workflow.StatusRunning
	run.UpdatedAt = time.Now().UTC()
	metadata, err := encodeMetadata(run)
	if err != nil {
		return err
	}
	if err := writeAtomic(dir, metadataFile, metadata); err != nil {
		return fmt.Errorf("mark run running: %w", err)
	}
	return nil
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

func (s *Store) runPath(runID string) (string, error) {
	if err := workflow.ValidateRunID(runID); err != nil {
		return "", err
	}
	path := filepath.Join(s.root, runID)
	relative, err := filepath.Rel(s.root, path)
	if err != nil || relative != runID {
		return "", fmt.Errorf("run path must be a direct child of the state directory")
	}
	return path, nil
}

func (s *Store) existingRunPath(runID string) (string, error) {
	path, err := s.runPath(runID)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("open run directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("run path %q must be a directory", path)
	}
	return path, nil
}

func loadMetadata(dir, runID, graphVersion string) (RunMetadata, error) {
	data, err := readRegularFile(filepath.Join(dir, metadataFile))
	if err != nil {
		return RunMetadata{}, fmt.Errorf("read run.json: %w", err)
	}
	var run RunMetadata
	if err := json.Unmarshal(data, &run); err != nil {
		return RunMetadata{}, fmt.Errorf("parse run.json: %w", err)
	}
	if run.StorageSchemaVersion != StorageSchemaVersion {
		return RunMetadata{}, fmt.Errorf("incompatible storage schema version %d (expected %d)", run.StorageSchemaVersion, StorageSchemaVersion)
	}
	if graphVersion == "" || run.GraphVersion != graphVersion {
		return RunMetadata{}, fmt.Errorf("incompatible graph version %q (expected %q)", run.GraphVersion, graphVersion)
	}
	if run.RunID != runID {
		return RunMetadata{}, fmt.Errorf("run.json run ID %q does not match %q", run.RunID, runID)
	}
	switch run.Status {
	case workflow.StatusRunning, workflow.StatusInterrupted, workflow.StatusCompleted, workflow.StatusAborted,
		workflow.StatusFailed, workflow.StatusTimedOut, workflow.StatusCanceled, workflow.StatusMaxStepsExceeded,
		workflow.StatusVerifyReworkBudgetExhausted, workflow.StatusReviewReworkBudgetExhausted,
		workflow.StatusReplanBudgetExhausted:
	default:
		return RunMetadata{}, fmt.Errorf("unsupported persisted run status %q", run.Status)
	}
	if run.ResumeCount < 0 {
		return RunMetadata{}, errors.New("run.json resume count must be non-negative")
	}
	return run, nil
}

func loadSnapshot(dir, runID, graphVersion string) (RunSnapshot, error) {
	run, err := loadMetadata(dir, runID, graphVersion)
	if err != nil {
		return RunSnapshot{}, err
	}
	data, err := readRegularFile(filepath.Join(dir, traceFile))
	if err != nil {
		return RunSnapshot{}, fmt.Errorf("read trace.jsonl: %w", err)
	}
	if digest(data) != run.TraceSHA256 {
		return RunSnapshot{}, errors.New("trace.jsonl SHA-256 mismatch")
	}

	trace := workflow.ExecutionTrace{
		NodeSequence: []string{}, Events: []workflow.TraceEvent{},
		StartedAt: run.StartedAt, FinishedAt: run.FinishedAt,
	}
	for len(data) > 0 {
		line, remaining, _ := bytes.Cut(data, []byte{'\n'})
		data = remaining
		sequence := len(trace.Events) + 1
		var event workflow.TraceEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return RunSnapshot{}, fmt.Errorf("parse trace.jsonl line %d: %w", sequence, err)
		}
		if event.Sequence != sequence {
			return RunSnapshot{}, fmt.Errorf("trace.jsonl line %d has sequence %d", sequence, event.Sequence)
		}
		trace.Events = append(trace.Events, event)
		switch event.Type {
		case workflow.TraceNodeStarted:
			trace.NodeSequence = append(trace.NodeSequence, event.Node)
			trace.StepsExecuted++
		case workflow.TraceNodeFinished:
			trace.CompletedSteps++
		case workflow.TraceRunFinished:
			trace.DurationMs = event.DurationMs
		}
	}
	if count := len(trace.Events); count != run.TraceEventCount || count != run.TraceLastSequence {
		return RunSnapshot{}, errors.New("trace.jsonl event count or last sequence does not match run.json")
	}
	if trace.CompletedSteps != run.CompletedSteps {
		return RunSnapshot{}, errors.New("trace.jsonl completed step count does not match run.json")
	}
	return RunSnapshot{Metadata: run, Trace: trace}, nil
}

func validatePause(run RunMetadata, events []workflow.TraceEvent) error {
	if run.Status != workflow.StatusInterrupted {
		return fmt.Errorf("cannot resume run %q with status %q", run.RunID, run.Status)
	}
	if run.PendingInterrupt == nil || run.PendingInterrupt.InterruptID == "" {
		return errors.New("interrupted run is missing a pending interrupt ID")
	}
	if run.Error != nil || run.StateSnapshot.Error != nil {
		return errors.New("interrupted run cannot have a workflow error")
	}
	if len(events) == 0 {
		return errors.New("interrupted run is missing its interrupt trace event")
	}
	last := events[len(events)-1]
	if last.Type != workflow.TraceInterrupted || last.InterruptID != run.PendingInterrupt.InterruptID {
		return errors.New("last trace event does not match the pending interrupt")
	}
	return nil
}

func verifyCheckpoint(dir string, run RunMetadata) error {
	if run.CheckpointSHA256 == "" {
		if run.Status == workflow.StatusInterrupted {
			return errors.New("interrupted run is missing its checkpoint SHA-256")
		}
		return nil
	}
	checkpoint, err := readRegularFile(filepath.Join(dir, checkpointFile))
	if err != nil {
		return fmt.Errorf("read checkpoint.bin: %w", err)
	}
	if len(checkpoint) == 0 {
		return errors.New("checkpoint.bin is empty")
	}
	if digest(checkpoint) != run.CheckpointSHA256 {
		return errors.New("checkpoint.bin SHA-256 mismatch")
	}
	return nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func encodeMetadata(run RunMetadata) ([]byte, error) {
	data, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode run.json: %w", err)
	}
	return append(data, '\n'), nil
}

func writeAtomic(dir, name string, data []byte) error {
	file, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
