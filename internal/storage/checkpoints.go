package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/GilbertXD/CSM/internal/workflow"
)

const codeCheckpointsFile = "checkpoints.json"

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
