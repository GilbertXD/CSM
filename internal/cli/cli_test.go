package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/workflow"
)

const pingJSON = "{\"status\":\"ok\",\"name\":\"CSM\"}\n"

func TestConnectivity(t *testing.T) {
	for _, args := range [][]string{nil, {"ping"}} {
		var stdout, stderr bytes.Buffer
		if code := Run(t.Context(), args, &stdout, &stderr); code != 0 || stdout.String() != pingJSON || stderr.Len() != 0 {
			t.Fatalf("args %v: exit %d, stdout %q, stderr %q", args, code, &stdout, &stderr)
		}
	}
}

func TestRunExitCodesAndStreams(t *testing.T) {
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	for _, tc := range []struct {
		name   string
		flags  []string
		cancel bool
		code   int
		status workflow.Status
		err    string
	}{
		{"completed", nil, false, 0, workflow.StatusCompleted, ""},
		{"node_error", []string{"--mock-scenario", "builder_error"}, false, 1, workflow.StatusFailed, "node_error"},
		{"verify_budget", []string{"--mock-scenario", "verify_budget_exhausted", "--max-verify-reworks", "0"}, false, 2, workflow.StatusVerifyReworkBudgetExhausted, "verify_rework_budget_exhausted"},
		{"review_budget", []string{"--mock-scenario", "review_budget_exhausted", "--max-review-reworks", "0"}, false, 2, workflow.StatusReviewReworkBudgetExhausted, "review_rework_budget_exhausted"},
		{"replan_budget", []string{"--mock-scenario", "replan_budget_exhausted", "--max-replans", "0"}, false, 2, workflow.StatusReplanBudgetExhausted, "replan_budget_exhausted"},
		{"max_steps", []string{"--max-steps", "1"}, false, 2, workflow.StatusMaxStepsExceeded, "max_steps_exceeded"},
		{"timeout", []string{"--mock-scenario", "slow", "--timeout", "30ms"}, false, 124, workflow.StatusTimedOut, "timed_out"},
		{"canceled", nil, true, 130, workflow.StatusCanceled, "canceled"},
		{"unknown_flag", []string{"--unknown"}, false, 1, workflow.StatusFailed, "invalid_arguments"},
		{"positional_argument", []string{"unexpected"}, false, 1, workflow.StatusFailed, "invalid_arguments"},
		{"invalid_timeout", []string{"--timeout=-1s"}, false, 1, workflow.StatusFailed, "invalid_arguments"},
		{"negative_rework", []string{"--max-rework=-1"}, false, 1, workflow.StatusFailed, "invalid_arguments"},
		{"invalid_budget", []string{"--max-steps=0"}, false, 1, workflow.StatusFailed, "invalid_request"},
		{"missing_task", []string{"--task="}, false, 1, workflow.StatusFailed, "invalid_request"},
		{"invalid_scenario", []string{"--mock-scenario", "absent"}, false, 1, workflow.StatusFailed, "invalid_mock_config"},
		{"malformed_json", []string{"--mock-config", "{"}, false, 1, workflow.StatusFailed, "invalid_mock_config"},
		{"invalid_script", []string{"--mock-config", `{"builder":{"default_outcome":"invalid"}}`}, false, 1, workflow.StatusFailed, "invalid_mock_config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			args := append([]string{"run", "--task", "simulate a documentation update", "--task-id", "cli-task"}, tc.flags...)
			result, code := runInProcess(t, ctx, args...)
			checkOutcome(t, result, code, tc.code, tc.status, tc.err)
			if result.TaskID != "cli-task" {
				t.Fatalf("task ID = %q", result.TaskID)
			}
		})
	}
}

func TestRunReworkLimitPrecedence(t *testing.T) {
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	for _, tc := range []struct {
		flags  []string
		verify int
		review int
	}{
		{nil, 4, 3},
		{[]string{"--max-rework=0"}, 0, 0},
		{[]string{"--max-verify-reworks=0", "--max-rework=6"}, 0, 6},
		{[]string{"--max-rework=6", "--max-review-reworks=0"}, 6, 0},
		{[]string{"--max-verify-reworks=2", "--max-review-reworks=1", "--max-rework=6"}, 2, 1},
	} {
		result, code := runInProcess(t, t.Context(), append([]string{"run", "--task", "simulate work"}, tc.flags...)...)
		checkOutcome(t, result, code, 0, workflow.StatusCompleted, "")
		if result.TaskID == "" {
			t.Fatal("missing generated task ID")
		}
		if quotas := result.State.Quotas; quotas.MaxVerifyReworks != tc.verify || quotas.MaxReviewReworks != tc.review {
			t.Fatalf("flags %v produced quotas %+v", tc.flags, quotas)
		}
	}
}

func TestRunMockConfigSources(t *testing.T) {
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	config := `{"reviewer":{"calls":[{"outcome":"replan"}]}}`
	path := filepath.Join(t.TempDir(), "scenario with spaces.json")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{" " + config, path} {
		result, code := runInProcess(t, t.Context(), "run", "--task", "simulate a change",
			"--mock-scenario", "builder_error", "--mock-config", source)
		checkOutcome(t, result, code, 0, workflow.StatusCompleted, "")
		if result.State.PlanVersion != 2 || result.State.Quotas.ReplanCount != 1 {
			t.Fatalf("config %q did not drive a replan: %+v", source, result.State)
		}
	}
	result, code := runInProcess(t, t.Context(), "run", "--task", "simulate a change", "--mock-config", path+".missing")
	checkOutcome(t, result, code, 1, workflow.StatusFailed, "invalid_mock_config")
}

func buildCSM(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "csm")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/csm")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build csm: %v\n%s", err, output)
	}
	return binary
}

func TestCompiledBinary(t *testing.T) {
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	binary := buildCSM(t)
	for _, args := range [][]string{nil, {"ping"}} {
		var stdout, stderr bytes.Buffer
		cmd := exec.CommandContext(t.Context(), binary, args...)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil || stdout.String() != pingJSON {
			t.Fatalf("args %v: %v, stdout %q, stderr %q", args, err, &stdout, &stderr)
		}
		checkDiagnostics(t, stderr.String(), false, true)
	}

	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		status workflow.Status
		err    string
	}{
		{"happy_path", []string{"run", "--task", "simulate a build"}, 0, workflow.StatusCompleted, ""},
		{"validation_error", []string{"run"}, 1, workflow.StatusFailed, "invalid_request"},
		{"unknown_command", []string{"unknown"}, 1, workflow.StatusFailed, "invalid_arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			cmd := exec.CommandContext(t.Context(), binary, tc.args...)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			checkOutcome(t, decodeResult(t, &stdout), processExitCode(t, err), tc.code, tc.status, tc.err)
			checkDiagnostics(t, stderr.String(), true, true)
		})
	}

	t.Run("SIGINT", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		var stdout bytes.Buffer
		ready := make(chan struct{})
		stderr := &builderStartLog{ready: ready}
		cmd := exec.CommandContext(ctx, binary, "run", "--task", "simulate a slow build", "--mock-config", `{"builder":{"delay_ms":60000}}`)
		cmd.Stdout, cmd.Stderr = &stdout, stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-ready:
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				cancel()
				<-done
				t.Fatalf("signal csm: %v", err)
			}
		case err := <-done:
			t.Fatalf("csm exited before builder started: %v, stderr %q", err, stderr.output.String())
		case <-ctx.Done():
			<-done
			t.Fatalf("waiting for builder: %v, stderr %q", ctx.Err(), stderr.output.String())
		}
		err := <-done
		result := decodeResult(t, &stdout)
		checkOutcome(t, result, processExitCode(t, err), 130, workflow.StatusCanceled, "canceled")
		checkDiagnostics(t, stderr.output.String(), true, true)
		if result.Error.Node != "builder" {
			t.Fatalf("cancellation error = %+v", result.Error)
		}
	})
}

type builderStartLog struct {
	output bytes.Buffer
	ready  chan struct{}
}

func (log *builderStartLog) Write(data []byte) (int, error) {
	n, err := log.output.Write(data)
	if log.ready != nil && bytes.Contains(log.output.Bytes(), []byte("[MOCK] builder started\n")) {
		close(log.ready)
		log.ready = nil
	}
	return n, err
}

func processExitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("execute csm: %v", err)
	}
	return exit.ExitCode()
}

func runInProcess(t *testing.T, ctx context.Context, args ...string) (workflow.RunResult, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(ctx, args, &stdout, &stderr)
	checkDiagnostics(t, stderr.String(), true, false)
	return decodeResult(t, &stdout), code
}

func checkDiagnostics(t *testing.T, stderr string, wantLogs, allowSonicWarning bool) {
	t.Helper()
	logs := 0
	for _, line := range strings.Split(strings.TrimSuffix(stderr, "\n"), "\n") {
		switch {
		case line == "":
		case strings.HasPrefix(line, "[MOCK] "):
			logs++
		case allowSonicWarning && strings.HasPrefix(line, "WARNING: sonic/ast only supports ") &&
			strings.HasSuffix(line, "will fallback to encoding/json"):
		default:
			t.Errorf("unexpected stderr line %q", line)
		}
	}
	if (logs > 0) != wantLogs {
		t.Fatalf("unexpected diagnostics %q", stderr)
	}
}

func decodeResult(t *testing.T, stdout *bytes.Buffer) workflow.RunResult {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &fields); err != nil {
		t.Fatalf("stdout is not a single JSON object: %v, stdout %q", err, stdout)
	}
	for _, name := range []string{"ok", "simulated", "executor_mode", "disclaimer", "task_id", "status", "state", "trace", "error"} {
		if _, ok := fields[name]; !ok {
			t.Errorf("missing stdout field %q", name)
		}
	}
	var result workflow.RunResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("decode workflow result: %v", err)
	}
	return result
}

func checkOutcome(t *testing.T, result workflow.RunResult, code, wantCode int, wantStatus workflow.Status, wantError string) {
	t.Helper()
	if code != wantCode || result.Status != wantStatus || result.State.Status != wantStatus || result.OK != (wantCode == 0) {
		t.Fatalf("exit %d, status %q, state %q, ok %t. Want exit %d and status %q. Error %+v.",
			code, result.Status, result.State.Status, result.OK, wantCode, wantStatus, result.Error)
	}
	if !result.Simulated || result.ExecutorMode != "mock" || result.Disclaimer != workflow.SimulatedRunDisclaimer {
		t.Fatalf("missing simulation metadata: %+v", result)
	}
	if result.TaskID != result.State.TaskID || !reflect.DeepEqual(result.Error, result.State.Error) {
		t.Fatalf("result and state disagree: %+v", result)
	}
	if (wantError == "" && result.Error != nil) || (wantError != "" && (result.Error == nil || result.Error.Code != wantError)) {
		t.Fatalf("error = %+v, want %q", result.Error, wantError)
	}
	events := result.Trace.Events
	if len(events) == 0 || result.Trace.FinishedAt.IsZero() {
		t.Fatalf("incomplete trace: %+v", result.Trace)
	}
	last := events[len(events)-1]
	if last.Type != workflow.TraceRunFinished || last.Status != wantStatus || !reflect.DeepEqual(last.Error, result.Error) {
		t.Fatalf("unexpected final trace event: %+v", last)
	}
}

const externalPlanJSON = `{"summary":"Plan the change","steps":["Implement the requested change"]}`

func TestCrossProcessP2(t *testing.T) {
	binary := buildCSM(t)

	t.Run("planner status revise approve", func(t *testing.T) {
		run := newProcessRun(t, binary)
		start := run.pauseAtPlanner(t, "--reviewer-mode=external",
			"--mock-config", `{"verifier":{"calls":[{"outcome":"pass"},{"outcome":"fail"},{"outcome":"pass"}]}}`)
		status, code := run.status(t)
		if code != 0 || status.Status != workflow.StatusInterrupted || status.ActiveLock || status.RunID != start.RunID ||
			status.Error != nil || status.ResumeCount != 0 || status.RoleModes != start.RoleModes ||
			!reflect.DeepEqual(status.Interrupt, start.Interrupt) || !reflect.DeepEqual(status.State, start.State) ||
			!reflect.DeepEqual(status.Trace, &start.Trace) {
			t.Fatalf("paused status exit %d: %+v", code, status)
		}

		review, code := run.resume(t, start.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
		assertProcessPause(t, review, code, workflow.InterruptReviewRequired, 1, 1)
		if in := review.Interrupt.ReviewerInput; in == nil || in.Plan.Summary != "Plan the change" ||
			!in.BuildResult.Simulated || !in.VerifyResult.Passed || !in.VerifyResult.Simulated {
			t.Fatalf("first reviewer input = %+v", in)
		}
		revised, code := run.resume(t, review.Interrupt.InterruptID, "--decision=revise", "--summary=Revise the build", "--feedback=Add a check")
		assertProcessPause(t, revised, code, workflow.InterruptReviewRequired, 1, 2)
		verify, build := revised.Interrupt.ReviewerInput.VerifyResult, revised.Interrupt.ReviewerInput.BuildResult
		if !verify.Passed || build.ExecutionMode != workflow.ExecutionModeVerifyRework ||
			revised.Interrupt.InterruptID == review.Interrupt.InterruptID || revised.State.Quotas.VerifyReworkCount != 1 ||
			revised.State.Quotas.ReviewReworkCount != 1 || revised.State.Quotas.ReworkCount != 2 {
			t.Fatalf("mock cursor or rework quotas were lost across processes: %+v", revised.State)
		}
		completed, code := run.resume(t, revised.Interrupt.InterruptID, "--review-json",
			`{"decision":"approve","summary":"Ready","simulated":true,"plan_version":99}`)
		assertProcessTerminal(t, completed, code, 0, workflow.StatusCompleted)
		if completed.ResumeCount != 3 || completed.State.ReviewResult == nil || completed.State.ReviewResult.Simulated ||
			completed.State.ReviewResult.PlanVersion != 1 || completed.Trace.CompletedSteps != 10 {
			t.Fatalf("completed run has incorrect review metadata or completed steps: %+v", completed)
		}
		stages := []workflow.RunResult{start, review, revised, completed}
		for i := 1; i < len(stages); i++ {
			prior, current := stages[i-1].Trace.Events, stages[i].Trace.Events
			if len(current) <= len(prior) || !reflect.DeepEqual(current[:len(prior)], prior) {
				t.Fatalf("resume %d did not preserve its prior trace", i)
			}
		}
		assertProcessLifecycle(t, completed, start, review, revised)
	})

	t.Run("replan restores plan history", func(t *testing.T) {
		run := newProcessRun(t, binary)
		start := run.pauseAtPlanner(t, "--reviewer-mode=external")
		v1, code := run.resume(t, start.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
		assertProcessPause(t, v1, code, workflow.InterruptReviewRequired, 1, 1)
		replanFile := writeResponseFile(t, `{"decision":"replan","summary":"Use a new plan","feedback":"Simplify the approach"}`)
		replan, code := run.resume(t, v1.Interrupt.InterruptID, "--review-file", replanFile)
		assertProcessPause(t, replan, code, workflow.InterruptPlanRequired, 2, 2)
		planInput := replan.Interrupt.PlannerInput
		if planInput == nil || planInput.PreviousPlan == nil || !reflect.DeepEqual(planInput.PreviousPlan, v1.State.Plan) ||
			planInput.Feedback != "Simplify the approach" || replan.State.Quotas.ReplanCount != 1 {
			t.Fatalf("replan input/state = %+v / %+v", planInput, replan.State)
		}
		planFile := writeResponseFile(t, `{"plan":{"version":99,"summary":"Second plan","steps":["Implement the simpler change"]},"summary":"Replanned"}`)
		v2, code := run.resume(t, replan.Interrupt.InterruptID, "--plan-file", planFile)
		assertProcessPause(t, v2, code, workflow.InterruptReviewRequired, 2, 3)
		completed, code := run.resume(t, v2.Interrupt.InterruptID, "--decision=approve", "--summary=Ready")
		assertProcessTerminal(t, completed, code, 0, workflow.StatusCompleted)
		history := completed.State.PlanHistory
		if len(history) != 2 || history[0].Version != 1 || history[0].Summary != "Plan the change" ||
			history[1].Version != 2 || history[1].Summary != "Second plan" || completed.State.PlanVersion != 2 ||
			completed.State.Quotas.ReplanCount != 1 || completed.Trace.CompletedSteps != 9 {
			t.Fatalf("unexpected terminal replan state: %+v", completed)
		}
		assertProcessLifecycle(t, completed, start, v1, replan, v2)
	})

	t.Run("abort then reject resume", func(t *testing.T) {
		run := newProcessRun(t, binary)
		start := run.pauseAtPlanner(t)
		aborted, code := run.resume(t, start.Interrupt.InterruptID, "--abort", "--reason=Requested stop")
		assertProcessTerminal(t, aborted, code, 2, workflow.StatusAborted)
		if aborted.Error == nil || aborted.Error.Code != "aborted" || aborted.Error.Message != "Requested stop" ||
			aborted.Trace.CompletedSteps != 0 || aborted.State.Plan != nil {
			t.Fatalf("unexpected abort outcome: %+v", aborted)
		}
		assertProcessLifecycle(t, aborted, start)
		status, code := run.status(t)
		if code != 0 || status.Status != workflow.StatusAborted || status.ActiveLock || !reflect.DeepEqual(status.Error, aborted.Error) {
			t.Fatalf("aborted status exit %d: %+v", code, status)
		}
		before := run.files(t)
		rejected, code := run.resume(t, start.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
		assertRejected(t, rejected, code, "invalid_run_state")
		run.checkFiles(t, before)
	})

	t.Run("correctable errors leave checkpoint untouched", func(t *testing.T) {
		run := newProcessRun(t, binary)
		start := run.pauseAtPlanner(t)
		before := run.files(t)
		id := start.Interrupt.InterruptID
		for _, tc := range []struct {
			name, errorCode string
			interruptID     string
			flags           []string
		}{
			{"bad JSON", "invalid_arguments", id, []string{"--plan-json", "{"}},
			{"missing steps", "invalid_resume", id, []string{"--plan-json", `{"summary":"Incomplete"}`}},
			{"trailing JSON", "invalid_arguments", id, []string{"--plan-json", externalPlanJSON + " {}"}},
			{"wrong ID", "invalid_resume", "another-id", []string{"--plan-json", externalPlanJSON}},
			{"missing ID", "invalid_arguments", "", []string{"--plan-json", externalPlanJSON}},
			{"plan plus abort", "invalid_arguments", id, []string{"--plan-json", externalPlanJSON, "--abort"}},
			{"inline plus file", "invalid_arguments", id, []string{"--plan-json", externalPlanJSON, "--plan-file", "unused-file"}},
			{"review for planner", "invalid_resume", id, []string{"--decision=approve", "--summary=Ready"}},
			{"missing plan file", "invalid_arguments", id, []string{"--plan-file", filepath.Join(run.stateDir, "missing.json")}},
			{"negative timeout", "invalid_arguments", id, []string{"--plan-json", externalPlanJSON, "--timeout=-1ms"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rejected, code := run.resume(t, tc.interruptID, tc.flags...)
				assertRejected(t, rejected, code, tc.errorCode)
				run.checkFiles(t, before)
			})
		}
		missingRunID, code := executeWorkflow(t, binary, "resume", "--interrupt-id", id, "--plan-json", externalPlanJSON)
		assertRejected(t, missingRunID, code, "invalid_arguments")
		run.checkFiles(t, before)

		completed, code := run.resume(t, id, "--plan-json", externalPlanJSON)
		assertProcessTerminal(t, completed, code, 0, workflow.StatusCompleted)
		if completed.ResumeCount != 1 || completed.State.Quotas != start.State.Quotas {
			t.Fatalf("rejections consumed resume or rework quotas: %+v", completed)
		}
	})

	t.Run("corruption and version checks", func(t *testing.T) {
		for _, tc := range []struct {
			name, file, before, after, message string
		}{
			{"checkpoint", "checkpoint.bin", "", "tampered", "checkpoint.bin SHA-256"},
			{"trace", "trace.jsonl", "", "tampered", "trace.jsonl SHA-256"},
			{"storage schema", "run.json", `"storage_schema_version": 1`, `"storage_schema_version": 2`, "storage schema version"},
			{"graph version", "run.json", `"graph_version": "csm-p2-v1"`, `"graph_version": "other-graph"`, "graph version"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				run := newProcessRun(t, binary)
				start := run.pauseAtPlanner(t)
				data := []byte(tc.after)
				if tc.before != "" {
					original := run.files(t)[tc.file]
					data = bytes.Replace(original, []byte(tc.before), data, 1)
					if bytes.Equal(data, original) {
						t.Fatal("version fixture did not modify metadata")
					}
				}
				if err := os.WriteFile(filepath.Join(run.stateDir, run.id, tc.file), data, 0o600); err != nil {
					t.Fatal(err)
				}
				before := run.files(t)
				status, code := run.status(t)
				if code != 1 || status.Error == nil || !strings.Contains(status.Error.Message, tc.message) {
					t.Fatalf("corrupted status exit %d: %+v", code, status)
				}
				rejected, code := run.resume(t, start.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
				assertRejected(t, rejected, code, "invalid_run_state")
				if !strings.Contains(rejected.Error.Message, tc.message) {
					t.Fatalf("resume error = %+v, want message %q", rejected.Error, tc.message)
				}
				run.checkFiles(t, before)
			})
		}
	})

	t.Run("path safety and state directory precedence", func(t *testing.T) {
		run := newProcessRun(t, binary)
		stateDir := filepath.Join(t.TempDir(), "flag-root")
		start := run.pauseAtPlanner(t, "--state-dir", stateDir)
		envDir := run.stateDir
		if _, err := os.Stat(filepath.Join(envDir, run.id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("explicit state directory also wrote to environment directory: %v", err)
		}
		if status, code := run.status(t); code != 1 || status.Error == nil {
			t.Fatalf("status without the directory override exited %d: %+v", code, status)
		}
		status, code := run.status(t, "--state-dir", stateDir)
		if code != 0 || status.Interrupt == nil || status.Interrupt.InterruptID != start.Interrupt.InterruptID {
			t.Fatalf("status with directory override exited %d: %+v", code, status)
		}
		run.stateDir = stateDir
		before := run.files(t)
		duplicate, code := run.run(t, "--state-dir", stateDir)
		assertRejectedRun(t, duplicate, code, "run_exists")
		run.checkFiles(t, before)
		for _, id := range []string{"../escape", ""} {
			bad, code := executeWorkflow(t, binary, "run", "--task=Check boundaries", "--run-id="+id, "--state-dir", stateDir)
			assertRejectedRun(t, bad, code, "invalid_request")
		}
		if _, err := os.Stat(filepath.Join(stateDir, "..", "escape")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("traversal run created a path outside the state directory: %v", err)
		}
		traversal := run
		traversal.id = "../escape"
		if status, code := traversal.status(t); code != 1 || status.Error == nil || status.Error.Code != "invalid_arguments" {
			t.Fatalf("status accepted traversal ID: exit %d, %+v", code, status)
		}
		bad, code := traversal.resume(t, start.Interrupt.InterruptID, "--abort")
		assertRejected(t, bad, code, "invalid_arguments")
		completed, code := run.resume(t, start.Interrupt.InterruptID, "--state-dir", stateDir, "--plan-json", externalPlanJSON)
		assertProcessTerminal(t, completed, code, 0, workflow.StatusCompleted)
	})

	t.Run("concurrent resume and running status", func(t *testing.T) {
		run := newProcessRun(t, binary)
		start := run.pauseAtPlanner(t, "--mock-config", `{"builder":{"delay_ms":3000}}`)
		id := start.Interrupt.InterruptID
		args := run.resumeArgs(id, "--plan-json", externalPlanJSON)
		active := startAtBuilder(t, binary, args...)
		contender, code := run.resume(t, id, "--plan-json", externalPlanJSON)
		assertRejected(t, contender, code, "run_locked")
		status, code := run.status(t)
		if code != 0 || status.Status != workflow.StatusRunning || !status.ActiveLock || status.Error != nil {
			t.Fatalf("active resume status exit %d: %+v", code, status)
		}
		<-active.done
		completed := decodeResult(t, &active.stdout)
		assertProcessTerminal(t, completed, processExitCode(t, active.waitErr), 0, workflow.StatusCompleted)
		status, code = run.status(t)
		if code != 0 || status.Status != workflow.StatusCompleted || status.ActiveLock ||
			!reflect.DeepEqual(status.Trace, &completed.Trace) || !reflect.DeepEqual(status.State, completed.State) {
			t.Fatalf("completed status exit %d: %+v", code, status)
		}
		before := run.files(t)
		rejected, code := run.resume(t, id, "--plan-json", externalPlanJSON)
		assertRejected(t, rejected, code, "invalid_run_state")
		run.checkFiles(t, before)
	})

	t.Run("SIGKILL leaves run non-resumable", func(t *testing.T) {
		run := newProcessRun(t, binary)
		start := run.pauseAtPlanner(t, "--mock-config", `{"builder":{"delay_ms":60000}}`)
		before := run.files(t)
		id := start.Interrupt.InterruptID
		active := startAtBuilder(t, binary, run.resumeArgs(id, "--plan-json", externalPlanJSON)...)
		if err := active.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		<-active.done
		var exit *exec.ExitError
		if !errors.As(active.waitErr, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("resume did not exit on SIGKILL: %v", active.waitErr)
		}
		status, code := run.status(t)
		if code != 0 || status.Status != workflow.StatusRunning || status.ActiveLock || status.Error != nil {
			t.Fatalf("post-crash status exit %d: %+v", code, status)
		}
		crashed := run.files(t)
		if bytes.Equal(crashed["run.json"], before["run.json"]) ||
			!bytes.Equal(crashed["checkpoint.bin"], before["checkpoint.bin"]) ||
			!bytes.Equal(crashed["trace.jsonl"], before["trace.jsonl"]) {
			t.Fatal("crash did not leave only the running transition on disk")
		}
		rejected, code := run.resume(t, id, "--plan-json", externalPlanJSON)
		assertRejected(t, rejected, code, "invalid_run_state")
		if !strings.Contains(rejected.Error.Message, "running") {
			t.Fatalf("resume did not reject the abandoned running state: %+v", rejected.Error)
		}
		run.checkFiles(t, crashed)
	})

	t.Run("resume timeout is terminal", func(t *testing.T) {
		run := newProcessRun(t, binary)
		start := run.pauseAtPlanner(t, "--mock-config", `{"builder":{"delay_ms":60000}}`)
		result, code := run.resume(t, start.Interrupt.InterruptID, "--plan-json", externalPlanJSON, "--timeout=200ms")
		assertProcessTerminal(t, result, code, 124, workflow.StatusTimedOut)
		status, code := run.status(t)
		if code != 0 || status.Status != workflow.StatusTimedOut || status.ActiveLock ||
			!reflect.DeepEqual(result.Error, status.Error) {
			t.Fatalf("timed-out status exit %d: %+v", code, status)
		}
	})

	t.Run("step budget spans processes", func(t *testing.T) {
		for _, tc := range []struct {
			limit, code int
			status      workflow.Status
		}{
			{4, 2, workflow.StatusMaxStepsExceeded},
			{5, 0, workflow.StatusCompleted},
		} {
			run := newProcessRun(t, binary)
			start := run.pauseAtPlanner(t, "--reviewer-mode=external", "--max-steps", strconv.Itoa(tc.limit))
			review, code := run.resume(t, start.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
			assertProcessPause(t, review, code, workflow.InterruptReviewRequired, 1, 1)
			result, code := run.resume(t, review.Interrupt.InterruptID, "--decision=approve", "--summary=Ready")
			assertProcessTerminal(t, result, code, tc.code, tc.status)
			if result.Trace.CompletedSteps != tc.limit || slices.Contains(result.Trace.NodeSequence, "finalize") != (tc.code == 0) {
				t.Fatalf("incorrect step boundary at limit %d: %+v", tc.limit, result.Trace)
			}
		}
	})
}

type processRun struct {
	binary, id, stateDir string
}

func newProcessRun(t *testing.T, binary string) processRun {
	t.Helper()
	run := processRun{binary: binary, id: "cross-process", stateDir: t.TempDir()}
	t.Setenv("CSM_STATE_DIR", run.stateDir)
	return run
}

func (run processRun) run(t *testing.T, flags ...string) (workflow.RunResult, int) {
	t.Helper()
	args := append([]string{"run", "--run-id", run.id, "--task", "Implement the requested change"}, flags...)
	return executeWorkflow(t, run.binary, args...)
}

func (run processRun) pauseAtPlanner(t *testing.T, flags ...string) workflow.RunResult {
	t.Helper()
	result, code := run.run(t, append([]string{"--planner-mode=external"}, flags...)...)
	assertProcessPause(t, result, code, workflow.InterruptPlanRequired, 1, 0)
	if result.RunID != run.id || result.RoleModes.Planner != workflow.RoleModeExternal || result.Interrupt.PlannerInput == nil {
		t.Fatalf("missing run or planner request metadata: %+v", result)
	}
	return result
}

func (run processRun) resumeArgs(id string, flags ...string) []string {
	return append([]string{"resume", "--run-id", run.id, "--interrupt-id", id}, flags...)
}

func (run processRun) resume(t *testing.T, id string, flags ...string) (workflow.RunResult, int) {
	t.Helper()
	return executeWorkflow(t, run.binary, run.resumeArgs(id, flags...)...)
}

func (run processRun) status(t *testing.T, flags ...string) (statusResult, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), run.binary, append([]string{"status", "--run-id", run.id}, flags...)...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := processExitCode(t, cmd.Run())
	checkDiagnostics(t, stderr.String(), false, true)
	var result statusResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("invalid status response: %v, stdout %q, stderr %q", err, &stdout, &stderr)
	}
	return result, code
}

func (run processRun) files(t *testing.T) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte)
	for _, name := range []string{"checkpoint.bin", "run.json", "trace.jsonl"} {
		data, err := os.ReadFile(filepath.Join(run.stateDir, run.id, name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = data
	}
	return files
}

func (run processRun) checkFiles(t *testing.T, before map[string][]byte) {
	t.Helper()
	for name, data := range run.files(t) {
		if !bytes.Equal(data, before[name]) {
			t.Errorf("%s changed after a rejected command", name)
		}
	}
}

func executeWorkflow(t *testing.T, binary string, args ...string) (workflow.RunResult, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := processExitCode(t, cmd.Run())
	checkDiagnostics(t, stderr.String(), true, true)
	return decodeResult(t, &stdout), code
}

func assertProcessPause(t *testing.T, result workflow.RunResult, code int, kind workflow.InterruptKind, version, segment int) {
	t.Helper()
	if code != 10 || result.OK || result.Status != workflow.StatusInterrupted || result.Error != nil ||
		result.State.Status != workflow.StatusInterrupted || result.State.Error != nil || !result.Trace.FinishedAt.IsZero() || len(result.Trace.Events) == 0 ||
		result.Interrupt == nil || result.Interrupt.Kind != kind || result.Interrupt.PlanVersion != version ||
		result.Interrupt.InterruptID == "" || result.ResumeCount != segment || !result.Simulated || result.ExecutorMode != "hybrid" {
		t.Fatalf("expected pause for %q v%d, segment %d, got exit %d and %+v", kind, version, segment, code, result)
	}
	last := result.Trace.Events[len(result.Trace.Events)-1]
	if last.Type != workflow.TraceInterrupted || last.InterruptID != result.Interrupt.InterruptID {
		t.Fatalf("pause was not committed as the last trace event: %+v", last)
	}
	for _, event := range result.Trace.Events {
		if event.Type == workflow.TraceNodeError || event.Type == workflow.TraceRunFinished {
			t.Fatalf("unexpected terminal or error event during pause: %+v", event)
		}
	}
}

func assertProcessTerminal(t *testing.T, result workflow.RunResult, code, wantCode int, status workflow.Status) {
	t.Helper()
	if code != wantCode || result.Status != status || result.State.Status != status ||
		result.OK != (code == 0) || result.Interrupt != nil || result.Trace.FinishedAt.IsZero() || len(result.Trace.Events) == 0 ||
		!reflect.DeepEqual(result.Error, result.State.Error) {
		t.Fatalf("expected exit %d and status %q, got exit %d and %+v", wantCode, status, code, result)
	}
	if last := result.Trace.Events[len(result.Trace.Events)-1]; last.Type != workflow.TraceRunFinished || last.Status != status {
		t.Fatalf("unexpected terminal event: %+v", last)
	}
}

func assertProcessLifecycle(t *testing.T, completed workflow.RunResult, pauses ...workflow.RunResult) {
	t.Helper()
	var lifecycle []workflow.TraceEventType
	var interrupts, resumed []string
	segment := 0
	for i, event := range completed.Trace.Events {
		if event.Type == workflow.TraceResumed {
			segment++
		}
		if event.Sequence != i+1 || event.Segment != segment {
			t.Fatalf("invalid trace order or segment: %+v", event)
		}
		switch event.Type {
		case workflow.TraceInterrupted:
			lifecycle = append(lifecycle, event.Type)
			interrupts = append(interrupts, event.InterruptID)
		case workflow.TraceResumed:
			lifecycle = append(lifecycle, event.Type)
			resumed = append(resumed, event.InterruptID)
		case workflow.TraceRunFinished:
			lifecycle = append(lifecycle, event.Type)
		case workflow.TraceNodeError:
			t.Fatalf("unexpected node error: %+v", event)
		}
	}
	var want []workflow.TraceEventType
	var ids []string
	for _, paused := range pauses {
		want = append(want, workflow.TraceInterrupted, workflow.TraceResumed)
		ids = append(ids, paused.Interrupt.InterruptID)
	}
	want = append(want, workflow.TraceRunFinished)
	if !slices.Equal(lifecycle, want) || !slices.Equal(ids, interrupts) || !slices.Equal(ids, resumed) {
		t.Fatalf("lifecycle = %v, interrupted IDs = %v, resumed IDs = %v, want %v and IDs %v", lifecycle, interrupts, resumed, want, ids)
	}
}

func assertRejected(t *testing.T, result workflow.RunResult, code int, errorCode string) {
	t.Helper()
	assertRejectedRun(t, result, code, errorCode)
	if len(result.Trace.Events) != 0 {
		t.Fatalf("resume rejection emitted workflow lifecycle events: %+v", result.Trace.Events)
	}
}

func assertRejectedRun(t *testing.T, result workflow.RunResult, code int, errorCode string) {
	t.Helper()
	if code != 1 || result.OK || result.Status != workflow.StatusFailed || result.Error == nil || result.Error.Code != errorCode {
		t.Fatalf("expected rejected command with %q, got exit %d and %+v", errorCode, code, result)
	}
}

func writeResponseFile(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "external response.json")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type runningCSM struct {
	cmd     *exec.Cmd
	stdout  bytes.Buffer
	done    chan struct{}
	waitErr error
}

func startAtBuilder(t *testing.T, binary string, args ...string) *runningCSM {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	ready := make(chan struct{})
	stderr := &builderStartLog{ready: ready}
	active := &runningCSM{cmd: exec.CommandContext(ctx, binary, args...), done: make(chan struct{})}
	active.cmd.Stdout, active.cmd.Stderr = &active.stdout, stderr
	if err := active.cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	go func() {
		active.waitErr = active.cmd.Wait()
		close(active.done)
	}()
	t.Cleanup(func() {
		cancel()
		<-active.done
	})
	select {
	case <-ready:
		return active
	case <-active.done:
		t.Fatalf("csm exited before builder started: %v, stderr %q", active.waitErr, stderr.output.String())
	case <-ctx.Done():
		<-active.done
		t.Fatalf("waiting for builder: %v, stderr %q", ctx.Err(), stderr.output.String())
	}
	return nil
}
