package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/GilbertXD/CSM/internal/workflow"
)

func TestCEPPTransportResume(t *testing.T) {
	binary := buildCSM(t)
	source := buildCEPPPackage(t)
	t.Setenv("HOME", t.TempDir())
	useEmptyCLIConfig(t)
	t.Setenv("CSM_PLUGINS_DIR", filepath.Join(t.TempDir(), "plugins"))
	var installed pluginInfo
	runProcessDiscovery(t, binary, 0, &installed, "plugins", "install", "--from", source)
	marker := filepath.Join(filepath.Dir(installed.EntryPath), ".fixture-launched")

	for _, action := range []string{"approve", "abort"} {
		t.Run(action, func(t *testing.T) {
			run := newProcessRun(t, binary)
			first, code := run.run(t, "--builder-executor", installed.Name, "--workspace", t.TempDir(), "--workspace-mode=direct", "--reviewer-mode=external")
			assertProcessPause(t, first, code, workflow.InterruptReviewRequired, 1, 0)
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			if action == "approve" {
				last, code := run.resume(t, first.Interrupt.InterruptID, "--decision=approve", "--summary=ready")
				assertProcessTerminal(t, last, code, 0, workflow.StatusCompleted)
			} else {
				last, code := run.resume(t, first.Interrupt.InterruptID, "--abort")
				assertProcessTerminal(t, last, code, 2, workflow.StatusAborted)
			}
			assertWorktreeFixtureAbsent(t, marker)
		})
	}

	t.Run("two pauses, revise and replan", func(t *testing.T) {
		run := newProcessRun(t, binary)
		t.Setenv("ALL_PROXY", "http://ambient.invalid")
		t.Setenv("CSM_CONFIG", writeResponseFile(t, `{"default_model":"baseline","default_effort":"high","proxy":{"https_proxy":"http://127.0.0.1:11223","no_proxy":"localhost"}}`))
		first := run.pauseAtPlanner(t, "--builder-executor", installed.Name, "--workspace", t.TempDir(), "--workspace-mode=direct", "--reviewer-mode=external", `--executor-config={"scenario":"transport_pause_twice"}`)
		t.Setenv("CSM_CONFIG", writeResponseFile(t, `{"default_model":"changed","default_effort":"low","proxy":{"https_proxy":"http://changed.invalid"}}`))
		prior := first.Interrupt.InterruptID
		args := []string{"--plan-json", externalPlanJSON}
		for turn := 1; turn <= 2; turn++ {
			paused, code := run.resume(t, prior, args...)
			if code != 10 || paused.Status != workflow.StatusPausedLimit || paused.Interrupt == nil || paused.Interrupt.InterruptID == prior || paused.ResumeCount != turn {
				t.Fatalf("pause %d, exit=%d status=%s err=%v", turn, code, paused.Status, paused.Error)
			}
			before := run.files(t)
			rejected, code := run.resume(t, prior, args...)
			assertRejectedRun(t, rejected, code, "invalid_resume")
			run.checkFiles(t, before)
			prior = paused.Interrupt.InterruptID
			args = []string{"--resume-build"}
		}
		review, code := run.resume(t, prior, args...)
		assertProcessPause(t, review, code, workflow.InterruptReviewRequired, 1, 3)
		if got := review.State.BuilderSession; got == nil || got.EnvID != "env-003" {
			t.Fatalf("missing fresh session: %+v", got)
		}
		revised, code := run.resume(t, review.Interrupt.InterruptID, "--decision=revise", "--summary=revise", "--feedback=follow up")
		assertProcessPause(t, revised, code, workflow.InterruptReviewRequired, 1, 4)
		replan, code := run.resume(t, revised.Interrupt.InterruptID, "--decision=replan", "--summary=replan", "--feedback=follow up")
		assertProcessPause(t, replan, code, workflow.InterruptPlanRequired, 2, 5)
		final, code := run.resume(t, replan.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
		assertProcessPause(t, final, code, workflow.InterruptReviewRequired, 2, 6)
		status, code := run.status(t)
		if code != 0 || status.NextStepSeq != 6 || status.TokenUsage == nil || len(status.TokenUsage.Steps) != 5 {
			t.Fatalf("usage/cursors mismatch after repeated pause, revise and replan: %+v", status)
		}
	})
}

func TestResumeRefusalPreservesCheckpoint(t *testing.T) {
	run := newVersionFixtureRun(t)
	reg := newTestCLIRegistry(t)
	binary := filepath.Join(t.TempDir(), "stub")
	writeVersionFixture(t, binary, "stub 1.0.0", 0, successfulStubVersionFixtureBuild)
	first, code := runWithTestRegistry(t, reg, "run", "--run-id", run.id, "--task", "fixture", "--builder-executor=stub", "--auth-mode=env_var", "--auth-env-var=STUB_API_KEY", stubRunConfigArg(t, binary), "--workspace", t.TempDir(), "--workspace-mode=direct", "--planner-mode=external")
	assertProcessPause(t, first, code, workflow.InterruptPlanRequired, 1, 0)
	before := run.files(t)
	reject := func(want string, extra ...string) {
		t.Helper()
		args := run.resumeArgs(first.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
		failed, code := runWithTestRegistry(t, reg, append(args, extra...)...)
		assertRejectedRun(t, failed, code, want)
		run.checkFiles(t, before)
		assertWorktreeFixtureAbsent(t, binary+".builders")
	}
	reject("invalid_arguments", "--confirm-transport-from", writeResponseFile(t, `{}`))
	reject("invalid_resume", "--builder-session-action=continue")
	t.Setenv("STUB_API_KEY", "")
	reject("auth_error")
	t.Setenv("STUB_API_KEY", "rotated-credential")
	envDir := filepath.Join(run.stateDir, run.id, "executors", "stub", "sessions", "env-001")
	if err := os.MkdirAll(envDir, 0700); err != nil {
		t.Fatal(err)
	}
	reject("invalid_run_state")
	if err := os.Remove(envDir); err != nil {
		t.Fatal(err)
	}
	result, code := runWithTestRegistry(t, reg, run.resumeArgs(first.Interrupt.InterruptID, "--plan-json", externalPlanJSON)...)
	assertProcessTerminal(t, result, code, 0, workflow.StatusCompleted)
}
