package pluginhost

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GilbertXD/CSM/internal/dispatchbudget"
	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func TestPluginExecuteEnforcesSharedDispatchBudgetBeforeStart(t *testing.T) {
	tmp := t.TempDir()
	counterFile := filepath.Join(tmp, "spawn-counter.log")

	makePlugin := func(name string) (registry.Registration, cepp.PluginMetadata) {
		meta := hostFixtureMetadata()
		meta.Name = name
		meta.AuthContract = cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthNone}, DefaultMode: cepp.AuthNone}
		meta.EnvironmentContract.SandboxOwner = cepp.SandboxConfiguration
		meta.SecurityDefaults = cepp.SecurityBoundary{SandboxMode: "workspace-write", ApprovalMode: "never"}
		meta.VersionSupport = cepp.VersionSupport{VerifiedVersions: []string{"1.0.0"}, MinVersion: "1.0.0"}

		local := cepp.InspectLocalResult{
			EffectiveConfig:   meta.DefaultConfig,
			Binary:            cepp.BinaryInfo{Available: true, ResolvedPath: "/bin/echo", Source: "PATH"},
			AuthPrerequisites: hostFixturePrerequisites(cepp.AuthNone, true),
		}
		execReply := cepp.ExecuteRunResult{
			OK:          new(true),
			ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeCompleted, FailureKind: cepp.FailureNone},
			Output:      &cepp.AgentOutput{Text: "ok"},
			Reported:    &cepp.ExecutionReport{SecurityBoundary: meta.SecurityDefaults},
		}
		sideEffect := "echo " + shellQuote(name) + " >> " + shellQuote(counterFile) + "\n"
		body := hostFixtureReply(t, cepp.MethodInspectLocal, local, "") +
			hostFixtureReply(t, cepp.MethodExecuteRun, execReply, sideEffect)
		reg, _ := installHostFixture(t, meta, body)
		return reg, meta
	}

	regA, metaA := makePlugin("alpha-exec")
	regB, metaB := makePlugin("beta-exec")

	ledger := filepath.Join(tmp, "shared-plugin-ledger.json")
	guard, err := dispatchbudget.New(dispatchbudget.Config{
		LedgerPath: ledger,
		MaxTurns:   1,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := dispatchbudget.WithGuard(t.Context(), guard)

	execA, err := regA.Build(metaA.DefaultConfig, registry.BuildOptions{Auth: registry.AuthSelector{Mode: registry.AuthNone}})
	if err != nil {
		t.Fatal(err)
	}
	execB, err := regB.Build(metaB.DefaultConfig, registry.BuildOptions{Auth: registry.AuthSelector{Mode: registry.AuthNone}})
	if err != nil {
		t.Fatal(err)
	}

	runStep := func(ex executor.Executor, stepID string) (executor.ExecuteResult, error) {
		ws := filepath.Join(tmp, "ws-"+stepID)
		sess := filepath.Join(tmp, "sess-"+stepID)
		art := filepath.Join(tmp, "art-"+stepID)
		for _, d := range []string{ws, sess, art} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return ex.Execute(ctx, executor.ExecuteRequest{
			StepID:    stepID,
			Workspace: ws,
			Prompt:    "hi",
			Dirs:      executor.ExecutionDirs{SessionDataDir: sess, StepArtifactDir: art},
			Policy:    executor.Policy{SandboxMode: "workspace-write", ApprovalMode: "never"},
			Session:   executor.SessionRef{Executor: ex.Name(), Action: executor.SessionActionNew},
		})
	}

	// First dispatch (alpha-exec) succeeds and consumes 1/1.
	resA, err := runStep(execA, "step-a")
	if err != nil || !resA.OK {
		t.Fatalf("expected alpha-exec to succeed: res=%+v err=%v", resA, err)
	}

	// Second dispatch (beta-exec, different plugin sharing the same guard/ledger) MUST fail closed BEFORE cmd.Start().
	resB, err := runStep(execB, "step-b")
	if err == nil {
		t.Fatalf("expected beta-exec to be blocked by shared dispatch budget, got %+v", resB)
	}
	var ee *executor.ExecutionError
	if !errors.As(err, &ee) || ee.Kind != executor.FailureRequestBudget || ee.Retryable || resB.Observed.ExitCode != -1 {
		t.Fatalf("expected non-retryable FailureRequestBudget with exitCode=-1, got res=%+v err=%v", resB, err)
	}

	if !ee.ReplaySafe {
		t.Fatal("lost host observation that the process never started")
	}

	// Verify counterFile ONLY contains alpha-exec (beta-exec process was NEVER launched!).
	data, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counterFile: %v", err)
	}
	if string(data) != "alpha-exec\n" {
		t.Fatalf("expected only alpha-exec to have launched, got %q", string(data))
	}
}
