package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/workflow"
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
	ActiveLock                 bool                          `json:"active_lock"`
	CheckedWorktrees           int                           `json:"checked_worktrees"`
	Boundary                   PreResumeBoundary             `json:"pre_resume_boundary,omitzero"`
	NextStepSeq                int                           `json:"next_step_seq,omitempty"`
	NextSessionEnvSeq          int                           `json:"next_session_env_seq,omitempty"`
	NextVerifySeq              int                           `json:"next_verify_seq,omitempty"`
	ResidualProcessActive      bool                          `json:"residual_process_active"`
	ResidualProcessSteps       []string                      `json:"residual_process_steps"`
	ProcessDetectionScope      string                        `json:"process_detection_scope"`
	ProcessDetectionLimitation string                        `json:"process_detection_limitation"`
	CheckpointIntact           bool                          `json:"checkpoint_intact"`
	TraceIntact                bool                          `json:"trace_intact,omitempty"`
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
