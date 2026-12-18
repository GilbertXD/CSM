package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
)

const worktreeIsolationNote = "A Git worktree has a separate checkout and shares the repository's Git data. It provides no OS sandbox. Executors with host access can read and write the main checkout and other files outside the worktree."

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
