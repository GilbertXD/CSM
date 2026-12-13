package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/internal/workspace"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

type problem struct {
	Field  string `json:"field"`
	Source string `json:"source,omitempty"`
	Reason string `json:"reason"`
	Hint   string `json:"hint"`
}

type preview struct {
	Executor string `json:"executor,omitempty"`
	*resolution
	Mode  string              `json:"mode"`
	OK    bool                `json:"ok"`
	Error *workflow.ErrorInfo `json:"error,omitempty"`
}

func (app application) planLayout(ctx context.Context, store *storage.Store, req workflow.RunRequest, repo workspace.RepoInfo) error {
	dir, err := store.CandidateRunDir(req.RunID)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: %q", storage.ErrRunExists, req.RunID)
	}
	if req.RoleModes.Builder != workflow.RoleModeExecutor {
		return nil
	}
	reg, err := app.selectedRegistration(req.ExecutorSelection.Builder)
	if err != nil {
		return err
	}
	if req.WorkspaceMode == workflow.WorkspaceModeWorktree {
		plan, err := workspace.PlanWorktree(ctx, repo.RepoRoot, dir, req.RunID, repo.BaseCommit)
		if err != nil {
			return executorVersionError{"workspace_setup", err.Error()}
		}
		req.Workspace = plan.WorktreePath
	}
	if err := validateLayout(reg, req, dir, 1, "env-001"); err != nil {
		app.resolved.Blocker = &problem{Field: "state_dir", Reason: "path_overlap", Hint: err.Error()}
		return err
	}
	return nil
}

// Validate the final checkout, not its parent. In worktree mode the checkout
// and executor state are siblings. Check declared and resolved ancestors.
func validateLayout(reg registry.Registration, req workflow.RunRequest, runDir string, stepSeq int, envID string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	protected := reg.EnvironmentContract.ProtectedHostPaths
	paths := storage.StepPaths(runDir, req.ExecutorSelection, stepSeq, envID)
	if req.WorkspaceMode == workflow.WorkspaceModeDirect {
		if err := isolation.ValidateNonOverlappingDirs(req.Workspace, runDir); err != nil {
			return executorVersionError{"env_error", "path_overlap: workspace and run directory must be disjoint. Choose --state-dir outside the direct workspace."}
		}
	}
	if err := isolation.ValidateIsolatedPath(runDir, home, protected); err != nil {
		return executorVersionError{"env_error", "Unsafe run directory or protected path overlap. Choose another --state-dir."}
	}
	if err := isolation.ValidateIsolatedPath(req.Workspace, home, protected); err != nil {
		return executorVersionError{"env_error", "Unsafe workspace or protected path overlap. Select an isolated workspace."}
	}
	if err := isolation.ValidateNonOverlappingDirs(req.Workspace, paths.InstanceConfigDir, paths.SessionDataDir, paths.StepArtifactDir); err != nil {
		return executorVersionError{"env_error", "path_overlap: workspace, config, session and artifact directories must be disjoint. Check --state-dir and symlinks."}
	}
	for _, path := range []string{paths.InstanceConfigDir, paths.SessionDataDir, paths.StepArtifactDir} {
		if err := isolation.ValidateIsolatedPath(path, home, protected, req.BuilderAuth.AuthHome); err != nil {
			return executorVersionError{"env_error", "Protected or authentication path overlaps execution directories. Check --state-dir."}
		}
	}
	if err := req.BuilderAuth.ValidateAgainst(reg.AuthContract, home, reg.EnvironmentContract, req.Workspace, runDir); err != nil {
		return executorVersionError{"env_error", "Authentication selection must remain isolated from the workspace and run directory."}
	}
	return nil
}

func (app application) validateCandidate(ctx context.Context, store *storage.Store, req workflow.RunRequest, repo workspace.RepoInfo, generate bool) (bool, error) {
	err := app.planLayout(ctx, store, req, repo)
	if generate && errors.Is(err, storage.ErrRunExists) {
		return true, nil
	}
	if err == nil && req.RoleModes.Builder == workflow.RoleModeExecutor {
		err = app.verifyBuilderEnvironment(ctx, req)
	}
	return false, err
}
