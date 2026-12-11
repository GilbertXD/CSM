package executor_test

import (
	"errors"
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
	"os"
	"path/filepath"
	"testing"
)

func TestIsolatedExecutionDirsAndPolicy(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	workspace := filepath.Join(base, "workspace")
	for _, path := range []string{home, workspace} {
		if err := isolation.EnsurePrivateDir(path); err != nil {
			t.Fatal(err)
		}
	}
	dirs := executor.ExecutionDirs{
		InstanceConfigDir: filepath.Join(base, "config"),
		SessionDataDir:    filepath.Join(base, "session"),
		StepArtifactDir:   filepath.Join(base, "step"),
	}
	if err := executor.ValidateExecutionDirsWithProtectedPaths(workspace, dirs, home, []string{"~/.adapter"}); err != nil {
		t.Fatal(err)
	}
	public := filepath.Join(base, "public")
	if err := os.Mkdir(public, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(public, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []executor.ExecutionDirs{
		{StepArtifactDir: dirs.StepArtifactDir, InstanceConfigDir: home},
		{StepArtifactDir: dirs.StepArtifactDir, SessionDataDir: filepath.Join(home, ".adapter")},
		{StepArtifactDir: filepath.Join(workspace, "step")},
		{StepArtifactDir: dirs.StepArtifactDir, SessionDataDir: workspace},
		{StepArtifactDir: dirs.StepArtifactDir, SessionDataDir: public},
		{StepArtifactDir: dirs.StepArtifactDir, SessionDataDir: dirs.InstanceConfigDir, InstanceConfigDir: dirs.InstanceConfigDir},
	} {
		err := executor.ValidateExecutionDirsWithProtectedPaths(workspace, invalid, home, []string{"~/.adapter"})
		var executionErr *executor.ExecutionError
		if !errors.As(err, &executionErr) || executionErr.Kind != executor.FailureEnvError {
			t.Errorf("invalid execution dirs %+v = %v", invalid, err)
		}
	}

	for _, req := range []executor.ExecuteRequest{
		{SystemInstruction: "instruction"},
		{Resources: executor.ManagedResources{InstructionsFile: "instructions.md"}},
		{Resources: executor.ManagedResources{InstructionsDigest: "digest"}},
		{Resources: executor.ManagedResources{RulesDir: "rules"}},
		{Resources: executor.ManagedResources{RuleDigests: map[string]string{"rule.md": "digest"}}},
		{Resources: executor.ManagedResources{SkillsDir: "skills"}},
		{Resources: executor.ManagedResources{MCPFile: "mcp.json"}},
	} {
		err := executor.ValidateExecutionPolicy(executor.Capabilities{}, req)
		var executionErr *executor.ExecutionError
		if !errors.As(err, &executionErr) || executionErr.Kind != executor.FailurePolicyUnsupported {
			t.Errorf("unsupported execution request %+v = %v", req, err)
		}
		caps := executor.Capabilities{SystemInstruction: true, ManagedRules: true, ManagedSkills: true, ManagedMCP: true}
		if err := executor.ValidateExecutionPolicy(caps, req); err != nil {
			t.Errorf("supported execution request %+v rejected: %v", req, err)
		}
	}
}
