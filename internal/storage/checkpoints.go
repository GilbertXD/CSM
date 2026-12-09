package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/GilbertXD/CSM/internal/workflow"
)

const codeCheckpointsFile = "checkpoints.json"

// CommitCodeCheckpoints publishes a manifest under the held run lock. The caller
// publishes the returned digest in run.json after the manifest is durable.
func (s *Store) CommitCodeCheckpoints(runID string, manifest workflow.CodeCheckpointManifest) (string, error) {
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return "", err
	}
	if err := manifest.Validate(runID); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode checkpoints.json: %w", err)
	}
	data = append(data, '\n')
	if err := writeAtomic(dir, codeCheckpointsFile, data); err != nil {
		return "", fmt.Errorf("commit checkpoints.json: %w", err)
	}
	return digest(data), nil
}

func (s *Store) LoadCodeCheckpoints(runID, expectedSHA256 string) (workflow.CodeCheckpointManifest, error) {
	dir, err := s.existingRunPath(runID)
	if err != nil {
		return workflow.CodeCheckpointManifest{}, err
	}
	return loadCodeCheckpoints(dir, runID, expectedSHA256)
}

func loadCodeCheckpoints(dir, runID, expectedSHA256 string) (workflow.CodeCheckpointManifest, error) {
	var manifest workflow.CodeCheckpointManifest
	data, err := readRegularFile(filepath.Join(dir, codeCheckpointsFile))
	if err != nil {
		return manifest, fmt.Errorf("read checkpoints.json: %w", err)
	}
	if digest(data) != expectedSHA256 {
		return manifest, errors.New("checkpoints.json SHA-256 mismatch")
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("parse checkpoints.json: %w", err)
	}
	if err := manifest.Validate(runID); err != nil {
		return manifest, fmt.Errorf("validate checkpoints.json: %w", err)
	}
	return manifest, nil
}

func loadRunCodeCheckpoints(dir string, run RunMetadata) (*workflow.CodeCheckpointManifest, error) {
	if run.WorkspaceSpec.Mode != workflow.WorkspaceModeWorktree {
		if run.CodeCheckpointsSHA256 != "" || run.LastCodeCheckpointID != "" ||
			run.ExpectedWorktreeHEAD != "" || !run.WorktreeCleanedAt.IsZero() {
			return nil, errors.New("code checkpoint metadata requires worktree mode")
		}
		return nil, nil
	}
	runDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve run directory: %w", err)
	}
	if run.WorkspaceSpec.WorktreePath != filepath.Join(runDir, "worktree") ||
		run.Workspace != run.WorkspaceSpec.WorktreePath {
		return nil, errors.New("run.json workspace is not the managed worktree path")
	}
	manifest, err := loadCodeCheckpoints(dir, run.RunID, run.CodeCheckpointsSHA256)
	if err != nil {
		return nil, err
	}
	if manifest.BaseCommit != run.WorkspaceSpec.BaseCommit {
		return nil, errors.New("checkpoints.json base commit disagrees with run.json")
	}
	if manifest.ActiveHead != run.ExpectedWorktreeHEAD {
		return nil, errors.New("checkpoints.json active head disagrees with run.json expected_worktree_head")
	}
	lastID := ""
	if checkpoint := manifest.LastActiveCheckpoint(); checkpoint != nil {
		lastID = checkpoint.ID
	}
	if lastID != run.LastCodeCheckpointID {
		return nil, errors.New("checkpoints.json active checkpoint disagrees with run.json last_code_checkpoint_id")
	}
	if !run.WorktreeCleanedAt.IsZero() && !run.Status.AllowsWorktreeCleanup() {
		return nil, errors.New("worktree cleanup metadata requires a terminal run status")
	}
	return &manifest, nil
}

// UpdateCodeCheckpointCommit atomically publishes the new code checkpoint
// pointers while leaving the workflow checkpoint, trace, and cursors intact.
// The caller holds the run lock and has already committed checkpoints.json.
func (s *Store) UpdateCodeCheckpointCommit(runID, sha256, lastID, headSHA string) error {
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
	if run.Status != workflow.StatusRunning || run.WorkspaceSpec.Mode != workflow.WorkspaceModeWorktree ||
		!run.WorktreeCleanedAt.IsZero() {
		return errors.New("updating code checkpoints requires a running managed worktree")
	}
	run.CodeCheckpointsSHA256, run.LastCodeCheckpointID, run.ExpectedWorktreeHEAD = sha256, lastID, headSHA
	if _, err := loadRunCodeCheckpoints(dir, run); err != nil {
		return err
	}
	return writeMetadataUpdate(dir, run)
}

// MarkWorktreeCleaned records cleanup after Git has removed the worktree. The
// caller holds the run lock and must verify worktree identity before removal.
func (s *Store) MarkWorktreeCleaned(runID string) error {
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
	if !run.Status.AllowsWorktreeCleanup() || run.WorkspaceSpec.Mode != workflow.WorkspaceModeWorktree {
		return errors.New("recording cleanup requires a terminal managed worktree run")
	}
	if _, err := loadRunCodeCheckpoints(dir, run); err != nil {
		return err
	}
	if _, err := os.Lstat(run.WorkspaceSpec.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return fmt.Errorf("inspect managed worktree path: %w", err)
		}
		return errors.New("managed worktree directory still exists")
	}
	if !run.WorktreeCleanedAt.IsZero() {
		return nil
	}
	run.WorktreeCleanedAt = time.Now().UTC()
	return writeMetadataUpdate(dir, run)
}

func writeMetadataUpdate(dir string, run RunMetadata) error {
	run.UpdatedAt = time.Now().UTC()
	data, err := encodeMetadata(run)
	if err != nil {
		return err
	}
	if err := writeAtomic(dir, metadataFile, data); err != nil {
		return fmt.Errorf("commit run.json: %w", err)
	}
	return nil
}
