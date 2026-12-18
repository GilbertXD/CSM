package execruntime_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/execruntime"
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/fake"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type brokenAdapter struct{ executor.Executor }

func (brokenAdapter) Preflight(context.Context, executor.PreflightRequest) error {
	panic("private launch value")
}

func TestPreflightPanicDoesNotAllocateOrExposeLaunch(t *testing.T) {
	step := execruntime.Request{Executor: brokenAdapter{fake.New(fake.Config{})}, Workspace: t.TempDir(), Prompt: "read",
		AllocateStep: func(string, workflow.ExecutionMode, workflow.SessionAction, string) (workflow.StepAllocation, error) {
			t.Error("allocated after failed preflight")
			return workflow.StepAllocation{}, errors.New("unexpected allocation")
		}}
	out, err := step.Execute(t.Context())
	if execruntime.ErrorCode(err, "") != "executor_panic" || strings.Contains(err.Error(), "private launch value") || out.Observed != nil {
		t.Fatal(out, err)
	}
}
