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
	"strings"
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

func TestCompiledBinary(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "csm")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/csm")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build csm: %v\n%s", err, output)
	}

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
