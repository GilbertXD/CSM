package cli

import (
	"os"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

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
