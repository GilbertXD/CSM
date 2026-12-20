// Package storage persists CSM workflow runs in local files.
package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

const (
	LegacyGraph                = "csm-m01.4-v1"
	StorageSchemaVersion       = 13
	LegacyStorageSchemaVersion = 12
	metadataFile               = "run.json"
	traceFile                  = "trace.jsonl"
	checkpointFile             = "checkpoint.bin"
)

var ErrRunExists = errors.New("run already exists")

// HasActiveLockedRunForExecutor is used under the exclusive plugin store lock.
func (s *Store) HasActiveLockedRunForExecutor(name string) (string, bool, error) {
	if !registry.ValidName(name) {
		return "", false, errors.New("invalid executor name")
	}
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || workflow.ValidateRunID(entry.Name()) != nil {
			continue
		}
		runID := entry.Name()
		dir := filepath.Join(s.root, runID)
		meta, metadataErr := readMetadata(dir)
		if errors.Is(metadataErr, os.ErrNotExist) || metadataErr == nil && meta.ExecutorSelection.Builder != name && !meta.usesTaskSelection(name, "") {
			continue
		}
		// A usage-limit checkpoint still pins the plugin. Replacing it
		// while the account resets would strand the next resume.
		if metadataErr == nil && meta.RunID == runID && meta.Status == workflow.StatusPausedLimit && (!meta.BuilderPlugin.IsZero() || meta.usesTaskSelection(name, "")) {
			return runID, true, nil
		}
		active, err := probeRunLock(dir, runID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
		if active {
			if metadataErr != nil || meta.RunID != runID {
				return "", false, fmt.Errorf("cannot determine executor for locked run %q", runID)
			}
			return runID, true, nil
		}
	}
	return "", false, nil
}

func (*ErrRunLocked) ErrorCode() string { return "lock_conflict" }

type RunMetadata struct {
	TaskSelections       []workflow.ExecutorSelection   `json:"task_selections,omitempty"`
	PreResumeBoundary    PreResumeBoundary              `json:"pre_resume_boundary,omitzero"`
	FailedAttempts       []workflow.FailedAttemptRecord `json:"failed_attempts,omitempty"`
	RecoveryTracePending []byte                         `json:"recovery_trace_pending,omitempty"`
	CrashAborted         bool                           `json:"crash_aborted,omitempty"`

	StorageSchemaVersion  int                              `json:"storage_schema_version"`
	GraphVersion          string                           `json:"graph_version"`
	RunID                 string                           `json:"run_id"`
	TaskID                string                           `json:"task_id"`
	Requirement           string                           `json:"requirement"`
	Status                workflow.Status                  `json:"status"`
	Limits                workflow.RunLimits               `json:"limits"`
	RoleModes             workflow.RoleModes               `json:"role_modes"`
	ExecutorSelection     workflow.ExecutorSelection       `json:"executor_selection,omitzero"`
	Workspace             string                           `json:"workspace,omitempty"`
	WorkspaceSpec         workflow.WorkspaceSnapshot       `json:"workspace_spec,omitzero"`
	CodeCheckpointsSHA256 string                           `json:"code_checkpoints_sha256,omitempty"`
	LastCodeCheckpointID  string                           `json:"last_code_checkpoint_id,omitempty"`
	ExpectedWorktreeHEAD  string                           `json:"expected_worktree_head,omitempty"`
	Delivery              *workflow.DeliverySummary        `json:"delivery,omitempty"`
	WorktreeCleanedAt     time.Time                        `json:"worktree_cleaned_at,omitzero"`
	BuilderPolicy         workflow.BuilderPolicy           `json:"builder_policy,omitzero"`
	BuilderConfig         json.RawMessage                  `json:"builder_config,omitempty"`
	BuilderCLIVersion     workflow.CLIVersionSnapshot      `json:"builder_cli_version,omitzero"`
	BuilderPlugin         workflow.PluginSnapshot          `json:"builder_plugin,omitzero"`
	BuilderEnvironment    workflow.EnvironmentVerification `json:"builder_environment,omitzero"`
	BuilderAuth           workflow.AuthSelector            `json:"builder_auth,omitzero"`
	BuilderResources      workflow.ResourceSnapshot        `json:"builder_resources,omitzero"`
	BuilderTransport      *executor.ProxyConfig            `json:"builder_transport,omitempty"`
	BuilderSnapshotSHA256 string                           `json:"builder_snapshot_sha256,omitempty"`
	NextSessionEnvSeq     int                              `json:"next_session_env_seq,omitempty"`
	NextStepSeq           int                              `json:"next_step_seq,omitempty"`
	BuilderSession        *workflow.SessionRef             `json:"builder_session,omitempty"`
	LastStepID            string                           `json:"last_step_id,omitempty"`
	ExecutorMode          string                           `json:"executor_mode"`
	Simulated             bool                             `json:"simulated"`
	Disclaimer            string                           `json:"disclaimer"`
	MockConfig            LegacyConfig                     `json:"mock_config"`
	MockCursors           LegacyCursors                    `json:"mock_cursors"`
	CompletedSteps        int                              `json:"completed_steps"`
	ResumeCount           int                              `json:"resume_count"`
	PendingInterrupt      *workflow.PendingInterrupt       `json:"pending_interrupt"`
	StateSnapshot         workflow.State                   `json:"state_snapshot"`
	Error                 *workflow.ErrorInfo              `json:"error"`
	CheckpointSHA256      string                           `json:"checkpoint_sha256"`
	TraceSHA256           string                           `json:"trace_sha256"`
	TraceEventCount       int                              `json:"trace_event_count"`
	TraceLastSequence     int                              `json:"trace_last_sequence"`
	StartedAt             time.Time                        `json:"started_at"`
	FinishedAt            time.Time                        `json:"finished_at"`
	UpdatedAt             time.Time                        `json:"updated_at"`

	VerifierConfig      workflow.VerifierConfig          `json:"verifier_config,omitzero"`
	NextVerifySeq       int                              `json:"next_verify_seq,omitempty"`
	LastVerification    *workflow.VerificationReportRef  `json:"last_verification,omitempty"`
	VerificationHistory []workflow.VerificationReportRef `json:"verification_history,omitempty"`

	WorktreeInspectionSHA256 string `json:"worktree_inspection_sha256,omitempty"`
	WorktreeReftableSHA256   string `json:"worktree_reftable_sha256,omitempty"`
}

type RunSnapshot struct {
	Metadata        RunMetadata
	Trace           workflow.ExecutionTrace
	ActiveLock      bool
	CodeCheckpoints *workflow.CodeCheckpointManifest
}

type Store struct {
	root         string
	graphVersion string
	metadataMu   sync.Mutex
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
	if err := hostfs.MkdirAll(s.root, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	if err := hostfs.Mkdir(dir, 0o700); errors.Is(err, os.ErrExist) {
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
	if err := validateStatusSnapshot(dir, &snapshot); err != nil {
		return RunSnapshot{}, err
	}
	snapshot.ActiveLock, err = probeRunLock(dir, runID)
	if err != nil {
		return RunSnapshot{}, err
	}
	return snapshot, nil
}

func validateStatusSnapshot(dir string, snapshot *RunSnapshot) error {
	run := snapshot.Metadata
	if err := validateLastVerification(dir, run); err != nil {
		return err
	}
	if err := verifyRunResources(dir, run); err != nil {
		return err
	}
	manifest, err := loadRunCodeCheckpoints(dir, run)
	if err != nil {
		return err
	}
	snapshot.CodeCheckpoints = manifest
	if run.Status.IsResumablePause() {
		if err := validatePause(run, snapshot.Trace.Events); err != nil {
			return err
		}
	}
	if run.Status != workflow.StatusRunning {
		return verifyCheckpoint(dir, run)
	}
	return nil
}

func probeRunLock(dir, runID string) (bool, error) {
	lock, err := openRunLock(dir, runID)
	var contention *ErrRunLocked
	switch {
	case err == nil:
		return false, lock.Close()
	case errors.As(err, &contention):
		return true, nil
	default:
		return false, err
	}
}

type StepAllocation = workflow.StepAllocation

type stepIntent struct {
	RunID         string                 `json:"run_id"`
	StepID        string                 `json:"step_id"`
	StepSeq       int                    `json:"step_seq"`
	Executor      string                 `json:"executor"`
	Workspace     string                 `json:"workspace"`
	ExecutionMode workflow.ExecutionMode `json:"execution_mode"`
	SessionAction workflow.SessionAction `json:"session_action"`
	SessionEnvID  string                 `json:"session_env_id"`
	CreatedAt     time.Time              `json:"created_at"`
}

// PrepareInstanceSnapshotDir prepares the destination for run-local resources.
// The caller holds the run lock.
func (s *Store) PrepareInstanceSnapshotDir(runID, instanceName string) (string, error) {
	if !registry.ValidName(instanceName) {
		return "", errors.New("invalid executor instance directory name")
	}
	runDir, err := s.existingRunPath(runID)
	if err != nil {
		return "", err
	}
	configDir := executorConfigDir(runDir, instanceName)
	if err := ensureExecutorConfigDir(configDir); err != nil {
		return "", err
	}
	for dir := filepath.Dir(configDir); ; dir = filepath.Dir(dir) {
		if err := syncDirectory(dir); err != nil {
			return "", err
		}
		if dir == runDir {
			break
		}
	}
	return configDir, nil
}

func executorConfigDir(runDir, instanceName string) string {
	return filepath.Join(runDir, "executors", instanceName, "config")
}

func ensureExecutorConfigDir(configDir string) error {
	instanceDir := filepath.Dir(configDir)
	for _, dir := range []string{filepath.Dir(instanceDir), instanceDir, configDir} {
		if err := ensurePrivateDir(dir); err != nil {
			return err
		}
	}
	return nil
}

func executorScope(selection workflow.ExecutorSelection) string {
	if selection.BuilderInstance != "" {
		return selection.BuilderInstance
	}
	return selection.Builder
}

func verifyRunResources(runDir string, run RunMetadata) error {
	if run.RoleModes.Builder != workflow.RoleModeExecutor {
		return nil
	}
	configDir := executorConfigDir(runDir, executorScope(run.ExecutorSelection))
	instanceDir := filepath.Dir(configDir)
	for _, dir := range []string{filepath.Dir(instanceDir), instanceDir, configDir} {
		if err := checkPrivateDir(dir); err != nil {
			if errors.Is(err, os.ErrNotExist) && run.BuilderResources.IsZero() && run.ExecutorSelection.BuilderInstance == "" {
				return nil
			}
			return fmt.Errorf("inspect executor snapshot: %w", err)
		}
	}
	return instance.VerifySnapshot(configDir, instance.ResourceSnapshot(run.BuilderResources))
}

func reserveStep(dir string, run RunMetadata, mode workflow.ExecutionMode, action workflow.SessionAction, envID string) (_ StepAllocation, allocErr error) {
	executorName, runID := run.ExecutorSelection.Builder, run.RunID
	newSession := action == workflow.SessionActionNew
	allocation := StepPaths(dir, run.ExecutorSelection, run.NextStepSeq, envID)
	artifactRoot := filepath.Dir(allocation.StepArtifactDir)
	configDir, stepID := allocation.InstanceConfigDir, allocation.StepID
	instanceDir := filepath.Dir(configDir)
	sessionsRoot := filepath.Dir(allocation.SessionDataDir)
	if err := ensureExecutorConfigDir(configDir); err != nil {
		return StepAllocation{}, err
	}
	if err := ensurePrivateDir(artifactRoot); err != nil {
		return StepAllocation{}, err
	}
	if newSession {
		if err := ensurePrivateDir(sessionsRoot); err != nil {
			return StepAllocation{}, err
		}
	} else {
		for _, path := range []string{sessionsRoot, allocation.SessionDataDir} {
			if err := checkPrivateDir(path); err != nil {
				return StepAllocation{}, fmt.Errorf("inspect bound session environment: %w", err)
			}
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return StepAllocation{}, err
	}
	if err := executor.ValidateExecutionDirsWithProtectedPaths(run.Workspace, executor.ExecutionDirs{
		InstanceConfigDir: configDir, SessionDataDir: allocation.SessionDataDir, StepArtifactDir: allocation.StepArtifactDir,
	}, home, nil); err != nil {
		return StepAllocation{}, err
	}

	var created []string
	defer func() {
		if allocErr != nil {
			for index := len(created) - 1; index >= 0; index-- {
				allocErr = errors.Join(allocErr, os.RemoveAll(created[index]), syncDirectory(filepath.Dir(created[index])))
			}
		}
	}()
	if err := hostfs.Mkdir(allocation.StepArtifactDir, 0o700); err != nil {
		return StepAllocation{}, fmt.Errorf("reserve step artifact directory: %w", err)
	}
	created = append(created, allocation.StepArtifactDir)
	if newSession {
		if err := hostfs.Mkdir(allocation.SessionDataDir, 0o700); err != nil {
			return StepAllocation{}, fmt.Errorf("reserve session environment: %w", err)
		}
		created = append(created, allocation.SessionDataDir)
	}
	if err := hostfs.Mkdir(filepath.Join(allocation.StepArtifactDir, "tmp"), 0o700); err != nil {
		return StepAllocation{}, err
	}
	now := time.Now().UTC()
	intent, err := json.Marshal(stepIntent{
		RunID: runID, StepID: stepID, StepSeq: run.NextStepSeq, Executor: executorName,
		Workspace: run.Workspace, ExecutionMode: mode, SessionAction: action, SessionEnvID: envID, CreatedAt: now,
	})
	if err != nil {
		return StepAllocation{}, err
	}
	if err := writeAtomic(allocation.StepArtifactDir, "intent.json", append(intent, '\n')); err != nil {
		return StepAllocation{}, fmt.Errorf("persist step intent: %w", err)
	}
	for _, path := range []string{artifactRoot, sessionsRoot, instanceDir, filepath.Dir(instanceDir)} {
		if err := syncDirectory(path); err != nil {
			return StepAllocation{}, fmt.Errorf("sync executor directories: %w", err)
		}
	}
	return allocation, nil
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

// RunDir returns the private, existing run directory.
func (s *Store) RunDir(runID string) (string, error) {
	path, err := s.runPath(runID)
	if err != nil {
		return "", err
	}
	if err := checkPrivateDir(path); err != nil {
		return "", err
	}
	return path, nil
}

func (s *Store) existingRunPath(runID string) (string, error) {
	return s.RunDir(runID)
}

func ensurePrivateDir(path string) error {
	if err := hostfs.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create private directory: %w", err)
	}
	return checkPrivateDir(path)
}

func checkPrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect private directory: %w", err)
	}
	if !hostfs.PrivateDir(path, info) {
		return fmt.Errorf("%q must be a private 0700 directory", path)
	}
	return nil
}

func loadMetadata(dir, runID, graphVersion string) (RunMetadata, error) {
	run, err := readMetadata(dir)
	if err != nil {
		return RunMetadata{}, err
	}
	if err := validateMetadataVersion(run, graphVersion); err != nil {
		return RunMetadata{}, err
	}
	if err := validateMetadata(run, runID); err != nil {
		return RunMetadata{}, err
	}
	return run, nil
}

func readMetadata(dir string) (RunMetadata, error) {
	run, _, err := readMetadataFile(dir)
	return run, err
}

// Keep the bytes for callers that also need the plan in this exact snapshot.
func readMetadataFile(dir string) (RunMetadata, []byte, error) {
	data, err := readRegularFile(filepath.Join(dir, metadataFile))
	if err != nil {
		return RunMetadata{}, nil, fmt.Errorf("read run.json: %w", err)
	}
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte{'{'}) {
		return RunMetadata{}, nil, errors.New("run.json must contain a JSON object")
	}
	var run RunMetadata
	var raw struct {
		*RunMetadata
		Transport json.RawMessage `json:"builder_transport"`
	}
	raw.RunMetadata = &run
	if err := json.Unmarshal(data, &raw); err != nil {
		return run, nil, fmt.Errorf("parse run.json: %w", err)
	}
	if len(raw.Transport) != 0 {
		run.BuilderTransport = &executor.ProxyConfig{}
		if err := registry.DecodeConfig(raw.Transport, run.BuilderTransport); err != nil {
			return run, nil, errors.New("invalid builder transport in run.json")
		}
	}
	return run, data, nil
}

func validateMetadataVersion(run RunMetadata, graphVersion string) error {
	if run.StorageSchemaVersion != StorageSchemaVersion && run.StorageSchemaVersion != LegacyStorageSchemaVersion {
		return fmt.Errorf("incompatible storage schema version %d (expected 12 or %d)", run.StorageSchemaVersion, StorageSchemaVersion)
	}
	if graphVersion == "" || run.GraphVersion != graphVersion {
		return fmt.Errorf("incompatible graph version %q (expected %q)", run.GraphVersion, graphVersion)
	}
	switch run.GraphVersion {
	case "csm-p2-v1", "csm-p3-v1", "csm-p4-v1", "csm-p5-v1", "csm-p6-v1", "csm-p7a-v1", "csm-p7b-v1", "csm-p7c-v1", "csm-m01-v1", "csm-m01.2-v1", "csm-m01.3-v1":
		return fmt.Errorf("incompatible legacy graph version %q", run.GraphVersion)
	}
	return nil
}

func validateMetadata(run RunMetadata, runID string) error {
	if run.RunID != runID {
		return fmt.Errorf("run.json run ID %q does not match %q", run.RunID, runID)
	}
	switch run.Status {
	case workflow.StatusRunning, workflow.StatusInterrupted, workflow.StatusCompleted, workflow.StatusAborted,
		workflow.StatusFailed, workflow.StatusTimedOut, workflow.StatusCanceled, workflow.StatusPausedLimit, workflow.StatusMaxStepsExceeded,
		workflow.StatusVerifyReworkBudgetExhausted, workflow.StatusReviewReworkBudgetExhausted,
		workflow.StatusReplanBudgetExhausted, workflow.StatusEnvRetryBudgetExhausted, workflow.StatusProtocolRetryBudgetExhausted:
	default:
		return fmt.Errorf("unsupported persisted run status %q", run.Status)
	}
	fingerprint, err := builderSnapshotDigest(run)
	if err != nil {
		return fmt.Errorf("invalid persisted builder snapshot: %w", err)
	}
	if fingerprint != run.BuilderSnapshotSHA256 {
		return errors.New("builder snapshot SHA-256 mismatch")
	}
	if err := validateVerificationMetadata(run); err != nil {
		return verificationIntegrity(err)
	}
	if run.ResumeCount < 0 {
		return errors.New("run.json resume count must be non-negative")
	}
	return validateSessionMetadata(run)
}

func validateSessionMetadata(run RunMetadata) error {
	if run.RoleModes.Builder != workflow.RoleModeExecutor {
		if run.NextSessionEnvSeq != 0 || run.BuilderSession != nil {
			return errors.New("session allocation requires executor mode")
		}
		return nil
	}
	if run.NextSessionEnvSeq < 1 || run.NextSessionEnvSeq > run.NextStepSeq {
		return errors.New("invalid session environment cursor")
	}
	if ref := run.BuilderSession; ref != nil {
		if err := ref.Validate(); err != nil {
			return err
		}
		seq, _ := workflow.ParseSessionEnvID(ref.EnvID)
		if seq >= run.NextSessionEnvSeq || ref.Executor != run.ExecutorSelection.Builder {
			return errors.New("builder session is outside its allocated executor scope")
		}
	}
	return nil
}

func builderSnapshotDigest(run RunMetadata) (string, error) {
	if err := validateTransport(run); err != nil {
		return "", err
	}
	if err := run.RoleModes.Validate(); err != nil {
		return "", err
	}
	if err := run.VerifierConfig.Validate(run.RoleModes.WithDefaults().Verifier); err != nil {
		return "", err
	}
	if err := run.WorkspaceSpec.Validate(run.RunID); err != nil {
		return "", err
	}
	if err := run.BuilderEnvironment.Validate(run.RoleModes.Builder); err != nil {
		return "", err
	}
	if run.RoleModes.Builder != workflow.RoleModeExecutor {
		if run.ExecutorSelection != (workflow.ExecutorSelection{}) || len(run.BuilderConfig) != 0 || !run.BuilderCLIVersion.IsZero() || !run.BuilderPlugin.IsZero() ||
			run.BuilderAuth != (workflow.AuthSelector{}) || !run.BuilderResources.IsZero() ||
			run.WorkspaceSpec.Mode == workflow.WorkspaceModeWorktree {
			return "", errors.New("builder snapshot requires executor mode")
		}
		data, err := json.Marshal(struct {
			Workspace     string
			WorkspaceSpec workflow.WorkspaceSnapshot
			Verifier      workflow.RoleMode
			Config        workflow.VerifierConfig
		}{run.Workspace, run.WorkspaceSpec, run.RoleModes.WithDefaults().Verifier, run.VerifierConfig})
		if err != nil {
			return "", err
		}
		return digest(data), nil
	}
	if err := run.ExecutorSelection.Validate(); err != nil {
		return "", err
	}
	if run.ExecutorSelection.Builder == "" {
		return "", errors.New("builder executor selection is required")
	}
	if err := run.BuilderPolicy.Validate(); err != nil {
		return "", err
	}
	if err := workflow.ValidateBuilderConfig(run.BuilderConfig); err != nil {
		return "", err
	}
	if !run.BuilderCLIVersion.IsZero() {
		if err := run.BuilderCLIVersion.Validate(); err != nil {
			return "", err
		}
	}
	if !run.BuilderPlugin.IsZero() {
		if err := run.BuilderPlugin.Validate(); err != nil {
			return "", err
		}
		if run.BuilderPlugin.Name != run.ExecutorSelection.Builder || run.BuilderCLIVersion.BinarySHA256 == "" {
			return "", errors.New("builder plugin requires a matching executor and pinned target CLI SHA-256")
		}
	}
	if err := run.BuilderAuth.Validate(); err != nil {
		return "", err
	}
	if err := workflow.ValidateResourceSnapshot(run.BuilderResources); err != nil {
		return "", err
	}
	data, err := json.Marshal(struct {
		Verifier       workflow.RoleMode
		VerifierConfig workflow.VerifierConfig
		Selection      workflow.ExecutorSelection
		Workspace      string
		WorkspaceSpec  workflow.WorkspaceSnapshot
		Policy         workflow.BuilderPolicy
		Config         json.RawMessage
		Auth           workflow.AuthSelector
		Resources      workflow.ResourceSnapshot
		CLIVersion     workflow.CLIVersionSnapshot      `json:",omitzero"`
		Plugin         workflow.PluginSnapshot          `json:",omitzero"`
		Environment    workflow.EnvironmentVerification `json:",omitzero"`
		Transport      *executor.ProxyConfig            `json:",omitempty"` // absent in schema 12
	}{
		Verifier: run.RoleModes.WithDefaults().Verifier, VerifierConfig: run.VerifierConfig,
		Selection: run.ExecutorSelection, Workspace: run.Workspace, WorkspaceSpec: run.WorkspaceSpec, Policy: run.BuilderPolicy,
		Config: run.BuilderConfig, Auth: run.BuilderAuth, Resources: run.BuilderResources, CLIVersion: run.BuilderCLIVersion, Plugin: run.BuilderPlugin, Environment: run.BuilderEnvironment, Transport: run.BuilderTransport,
	})
	if err != nil {
		return "", err
	}
	return digest(data), nil
}

func loadSnapshot(dir, runID, graphVersion string) (RunSnapshot, error) {
	run, err := loadMetadata(dir, runID, graphVersion)
	if err != nil {
		return RunSnapshot{}, err
	}
	return loadTrace(dir, run)
}

func readCommittedTrace(dir string, run RunMetadata) ([]byte, error) {
	if len(run.RecoveryTracePending) != 0 {
		if digest(run.RecoveryTracePending) != run.TraceSHA256 {
			return nil, errors.New("pending recovery trace SHA-256 mismatch")
		}
		return run.RecoveryTracePending, nil
	}
	data, err := readRegularFile(filepath.Join(dir, traceFile))
	if err != nil {
		return nil, fmt.Errorf("read trace.jsonl: %w", err)
	}
	if digest(data) != run.TraceSHA256 {
		return nil, errors.New("trace.jsonl SHA-256 mismatch")
	}
	return data, nil
}

func loadTrace(dir string, run RunMetadata) (RunSnapshot, error) {
	data, err := readCommittedTrace(dir, run)
	if err != nil {
		return RunSnapshot{}, err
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

func validExecutionMode(mode workflow.ExecutionMode) bool {
	switch mode {
	case workflow.ExecutionModeBuild, workflow.ExecutionModeVerifyRework, workflow.ExecutionModeReviewRework, workflow.ExecutionModeReplan:
		return true
	default:
		return false
	}
}

func validatePause(run RunMetadata, events []workflow.TraceEvent) error {
	if !run.Status.IsResumablePause() {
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
	if last.Type == workflow.TraceCrashRecovered && len(events) > 1 && last.Status == run.Status &&
		last.InterruptID == run.PendingInterrupt.InterruptID {
		for i := len(events) - 2; i >= 0; i-- {
			last = events[i]
			if last.Type != workflow.TraceCrashRecovered {
				break
			}
		}
	}
	if run.Status == workflow.StatusPausedLimit && run.PendingInterrupt.PausedLimit == nil {
		return errors.New("the Builder pause is missing its usage-limit information")
	}
	if (run.Status == workflow.StatusPausedLimit) != (run.PendingInterrupt.Kind == workflow.InterruptBuilderPausedLimit) ||
		last.Type != workflow.TraceInterrupted || last.InterruptID != run.PendingInterrupt.InterruptID {
		return errors.New("last trace event does not match the pending interrupt")
	}
	return nil
}

func verifyCheckpoint(dir string, run RunMetadata) error {
	if run.CheckpointSHA256 == "" {
		if run.Status.IsResumablePause() {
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

func writeAtomic(dir, name string, data []byte) error {
	// CreateTemp exclusively opens the temporary file with mode 0600.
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
	return hostfs.SyncDir(dir)
}
