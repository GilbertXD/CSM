package storage

import (
	"fmt"
	"path/filepath"

	"github.com/GilbertXD/CSM/internal/workflow"
)

// CandidateRunDir validates an ID and computes its location without reserving it.
func (s *Store) CandidateRunDir(runID string) (string, error) {
	return s.runPath(runID)
}

// StepPaths is shared by read-only planning and the locked allocator. Callers
// supply the new or previously bound environment ID after validating it.
func StepPaths(runDir string, selection workflow.ExecutorSelection, stepSeq int, envID string) workflow.StepAllocation {
	configDir := executorConfigDir(runDir, executorScope(selection))
	stepID := fmt.Sprintf("step-%03d-%s", stepSeq, selection.Builder)
	return workflow.StepAllocation{
		StepSeq: stepSeq, StepID: stepID, SessionEnvID: envID,
		StepArtifactDir:   filepath.Join(runDir, "artifacts", stepID),
		InstanceConfigDir: configDir,
		SessionDataDir:    filepath.Join(filepath.Dir(configDir), "sessions", envID),
	}
}
