package executor

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
)

func ValidatePolicy(caps Capabilities, policy Policy) error {
	switch {
	case policy.RequireNativeSandbox && !caps.NativeSandbox:
		return unsupportedPolicy("executor does not support a native sandbox")
	case policy.RequireNetworkIsolation && !caps.NetworkIsolation:
		return unsupportedPolicy("executor does not support network isolation")
	}
	return validateRuntimeLimits(policy)
}

func validateRuntimeLimits(policy Policy) error {
	if policy.Timeout < 0 || policy.IdleTimeout < 0 {
		return environmentError("execution timeouts must be non-negative")
	}
	if policy.MaxStderrBytes < 0 || policy.MaxStdoutLineBytes < 0 || policy.MaxStdoutLineBytes > math.MaxInt-2 {
		return environmentError("invalid subprocess output limits")
	}
	return nil
}

func ValidateSessionRequest(caps Capabilities, session SessionRef) error {
	switch session.Action {
	case "", SessionActionNew:
		return nil
	case SessionActionContinue:
		if !caps.SessionResume {
			return unsupportedPolicy("executor does not support session continuation")
		}
		if strings.TrimSpace(session.SessionID) == "" {
			return unsupportedPolicy("session continuation requires a session ID")
		}
	case SessionActionRecoverTurn:
		if !caps.InterruptedTurnRecovery {
			return unsupportedPolicy("executor does not support interrupted-turn recovery")
		}
		if strings.TrimSpace(session.SessionID) == "" || strings.TrimSpace(session.RecoveryKey) == "" {
			return unsupportedPolicy("interrupted-turn recovery requires a session ID and recovery key")
		}
	default:
		return unsupportedPolicy("unsupported session action")
	}
	return nil
}

func unsupportedPolicy(message string) *ExecutionError {
	return &ExecutionError{Outcome: OutcomePolicyUnsupported, Kind: FailurePolicyUnsupported, Message: message}
}

func environmentError(message string) *ExecutionError {
	return &ExecutionError{Outcome: OutcomeFailed, Kind: FailureEnvError, Message: message}
}

func ValidateWorkspace(workspace string) error {
	if strings.TrimSpace(workspace) == "" {
		return environmentError("workspace directory is required")
	}
	info, err := os.Stat(workspace)
	if err != nil {
		return environmentError(fmt.Sprintf("inspect workspace: %v", err))
	}
	if !info.IsDir() {
		return environmentError("workspace must be a directory")
	}
	return nil
}

// ValidateExecutionDirs checks the workspace and directory layout without
// creating anything. The runtime can create a missing final artifact directory.
func ValidateExecutionDirs(workspace string, dirs ExecutionDirs) error {
	if err := ValidateWorkspace(workspace); err != nil {
		return err
	}
	if strings.TrimSpace(dirs.StepArtifactDir) == "" {
		return environmentError("step artifact directory is required")
	}
	info, err := os.Lstat(dirs.StepArtifactDir)
	switch {
	case err == nil && (!info.IsDir() || info.Mode().Perm() != 0o700):
		return environmentError("step artifact directory must be a private 0700 directory")
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return environmentError(fmt.Sprintf("inspect step artifact directory: %v", err))
	}
	workspacePath, err := resolveDirectory(workspace)
	if err != nil {
		return environmentError(fmt.Sprintf("resolve workspace: %v", err))
	}
	artifactPath, err := resolveDirectory(dirs.StepArtifactDir)
	if err != nil {
		return environmentError(fmt.Sprintf("resolve step artifact directory: %v", err))
	}
	if containsPath(artifactPath, workspacePath) {
		return environmentError("step artifact directory must not contain the workspace")
	}

	paths := []string{artifactPath}
	for _, dir := range []string{dirs.InstanceConfigDir, dirs.SessionDataDir} {
		if dir == "" {
			continue
		}
		resolved, err := resolveDirectory(dir)
		if err != nil {
			return environmentError(fmt.Sprintf("resolve executor directory: %v", err))
		}
		for _, path := range paths {
			if containsPath(path, resolved) || containsPath(resolved, path) {
				return environmentError("executor configuration, session and artifact directories must be separate")
			}
		}
		paths = append(paths, resolved)
	}
	return nil
}

func resolveDirectory(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := resolveExistingDirectory(path)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	// A dangling symlink is distinct from a missing directory.
	if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
		return "", err
	}
	// Only the final path component may be missing.
	parent, err := resolveExistingDirectory(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

func resolveExistingDirectory(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q must be a directory", path)
	}
	return resolved, nil
}

func containsPath(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	// SameFile also recognizes aliases on case-insensitive filesystems.
	dirInfo, err := os.Stat(dir)
	if err != nil {
		return false
	}
	for {
		if info, err := os.Stat(path); err == nil && os.SameFile(dirInfo, info) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}
