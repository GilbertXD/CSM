package roleadapter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
)

type stubExecutor struct {
	caps      executor.Capabilities
	preflight func() error
	execute   func(context.Context, executor.ExecuteRequest) (executor.ExecuteResult, error)
}

func (stubExecutor) Name() string                          { return "stub" }
func (s stubExecutor) Capabilities() executor.Capabilities { return s.caps }
func (s stubExecutor) Preflight(context.Context, executor.PreflightRequest) error {
	if s.preflight != nil {
		return s.preflight()
	}
	return nil
}
func (s stubExecutor) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	return s.execute(ctx, req)
}

func TestBuilderRejectsVersionFailureBeforePreflightAndAllocation(t *testing.T) {
	for _, code := range []string{"executor_version_changed", "executor_version_incompatible", "executor_version_probe_failed"} {
		t.Run(code, func(t *testing.T) {
			rejection := &builderError{code: code, message: "fixture version failure"}
			calls := 0
			adapter := BuilderExecutorAdapter{
				Executor: stubExecutor{
					preflight: func() error {
						t.Fatal("Preflight called after version rejection")
						return nil
					},
					execute: func(context.Context, executor.ExecuteRequest) (executor.ExecuteResult, error) {
						t.Fatal("Execute called after version rejection")
						return executor.ExecuteResult{}, nil
					},
				},
				VerifyBinaries: func(context.Context) error {
					calls++
					return rejection
				},
				AllocateStep: func(string, workflow.ExecutionMode, workflow.SessionAction) (workflow.StepAllocation, error) {
					t.Fatal("AllocateStep called after version rejection")
					return workflow.StepAllocation{}, nil
				},
			}
			out, err := adapter.Build(t.Context(), workflow.BuilderInput{ExecutionMode: workflow.ExecutionModeBuild})
			var failure workflow.CodedError
			if calls != 1 || out != (workflow.BuilderOutput{}) || !errors.As(err, &failure) || failure.ErrorCode() != code {
				t.Fatalf("Build after version rejection returned %+v, %v, with %d version checks", out, err, calls)
			}
		})
	}
}

func TestBuilderExecutorAdapterReservesEachStepBeforeExecution(t *testing.T) {
	const secret = "runtime-only-adapter-token"
	workspace, store, allocate := newAdapterStore(t)
	modes := []workflow.ExecutionMode{
		workflow.ExecutionModeBuild, workflow.ExecutionModeVerifyRework,
		workflow.ExecutionModeReviewRework, workflow.ExecutionModeReplan,
	}
	var calls, usageCalls int
	var previousDirs executor.ExecutionDirs
	ex := stubExecutor{
		caps: executor.Capabilities{SessionResume: true, OutputSchema: true},
		execute: func(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
			index := calls
			calls++
			intentPath := filepath.Join(req.Dirs.StepArtifactDir, "intent.json")
			intent, err := os.ReadFile(intentPath)
			if err != nil {
				t.Fatalf("intent must be durable before execution: %v", err)
			}
			info, err := os.Lstat(intentPath)
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("intent permissions: %v, %v", info, err)
			}
			var parsed struct {
				StepID        string                 `json:"step_id"`
				StepSeq       int                    `json:"step_seq"`
				SessionAction executor.SessionAction `json:"session_action"`
				Mode          workflow.ExecutionMode `json:"execution_mode"`
			}
			if err := json.Unmarshal(intent, &parsed); err != nil {
				t.Fatal(err)
			}
			snapshot, err := store.LoadStatus("run")
			if err != nil || snapshot.Metadata.LastStepID != req.StepID || snapshot.Metadata.NextStepSeq != index+2 {
				t.Fatalf("step cursor was not published before Execute: %+v, %v", snapshot, err)
			}
			if parsed.StepID != req.StepID || parsed.StepSeq != index+1 || parsed.SessionAction != req.Session.Action ||
				parsed.Mode != modes[index] || strings.Contains(string(intent), secret) {
				t.Fatalf("unexpected intent: %s", intent)
			}
			if index != 0 && (req.Dirs.StepArtifactDir == previousDirs.StepArtifactDir ||
				req.Dirs.InstanceConfigDir != previousDirs.InstanceConfigDir || req.Dirs.SessionDataDir != previousDirs.SessionDataDir) {
				t.Fatalf("incorrect execution directories: %+v", req.Dirs)
			}
			if want := (executor.SessionRef{Executor: "stub", Action: executor.SessionActionNew}); req.Session != want {
				t.Fatalf("default session for %s = %+v, want %+v", modes[index], req.Session, want)
			}
			if req.Workspace != workspace || req.Policy.Env["API_TOKEN"] != secret || req.Policy.Model != "test-model" || req.Policy.Effort != "high" ||
				!strings.Contains(req.Prompt, string(modes[index])) || !strings.Contains(req.Prompt, "test feedback") ||
				!strings.Contains(req.Prompt, "plan step") || !strings.Contains(req.Prompt, "test requirement") ||
				strings.Contains(req.Prompt, secret) || !req.RequireOutputSchema || string(req.OutputSchema) != builderOutputSchema {
				t.Fatal("incorrect builder request")
			}
			previousDirs = req.Dirs
			return executor.ExecuteResult{
				OK: true, Outcome: executor.OutcomeCompleted, FailureKind: executor.FailureNone, Executor: "stub", Simulated: true,
				Output: &executor.AgentOutput{Structured: json.RawMessage(`{
					"status":"completed","summary":"implemented","files_changed":["tested.go"],
					"commands_run":["` + secret + `"],"risks_or_notes":[],
					"error_type":null,"error_detail":null
				}`)},
				Observed: executor.ObservedExecution{
					StepID: req.StepID, ExitCode: 0, SecurityBoundary: executor.SecurityBoundary{WorkspacePath: workspace},
					Session: executor.SessionRef{Executor: "stub", SessionID: "session", Action: req.Session.Action},
					Usage:   executor.Usage{InputTokens: 12, CachedInputTokens: 3, OutputTokens: 4, TotalTokens: 16, ReasoningOutputTokens: 2, Known: true},
				},
			}, nil
		},
	}
	wantUsage := workflow.TokenUsage{
		InputTokens: 12, CachedInputTokens: 3, UncachedInputTokens: 9, OutputTokens: 4, TotalTokens: 16, ReasoningOutputTokens: 2, Known: true,
	}
	adapter := BuilderExecutorAdapter{
		Executor: ex, Workspace: workspace, AllocateStep: allocate,
		Policy: executor.Policy{Model: "test-model", Effort: "high", Env: map[string]string{"API_TOKEN": secret}},
		OnStepUsage: func(stepID, name string, mode workflow.ExecutionMode, ok bool, usage workflow.TokenUsage) error {
			if usageCalls >= len(modes) || calls != usageCalls+1 || mode != modes[usageCalls] ||
				stepID != filepath.Base(previousDirs.StepArtifactDir) || name != "stub" || !ok || usage != wantUsage {
				t.Fatalf("usage callback for %s %s: success %t, usage %+v", name, stepID, ok, usage)
			}
			usageCalls++
			return nil
		},
	}
	in := workflow.BuilderInput{
		TaskID: "task", Requirement: "test requirement", Feedback: "test feedback",
		Plan: workflow.Plan{Version: 2, Steps: []string{"plan step"}},
	}
	for _, mode := range modes {
		in.ExecutionMode = mode
		out, err := adapter.Build(t.Context(), in)
		if err != nil || !out.Simulated || out.Executor != "stub" || out.PlanVersion != 2 || out.ExecutionMode != mode ||
			out.Reported == nil || !out.Reported.Unverified || len(out.Reported.FilesChanged) != 1 ||
			out.Reported.FilesChanged[0] != "tested.go" || len(out.Reported.CommandsRun) != 1 ||
			out.Reported.CommandsRun[0] != "[REDACTED]" || out.Reported.ErrorType != "" || out.Reported.ErrorDetail != "" ||
			out.Observed == nil || out.Observed.Session == nil ||
			out.Observed.Session.SessionID != "session" || out.Observed.ArtifactDir != previousDirs.StepArtifactDir ||
			out.Observed.SecurityBoundary.WorkspacePath != workspace || out.Observed.Usage != wantUsage || usageCalls != calls {
			t.Fatalf("incorrect mapped builder result: %+v, %v", out, err)
		}
		in.Session = *out.Observed.Session
	}
}

func TestBuilderExecutorAdapterExplicitSessionAction(t *testing.T) {
	previous := workflow.SessionRef{
		Executor: "stub", SessionID: "saved-session", RecoveryKind: "interrupted_turn", RecoveryKey: "saved-key",
	}
	for _, action := range []workflow.SessionAction{workflow.SessionActionContinue, workflow.SessionActionRecoverTurn} {
		t.Run(string(action), func(t *testing.T) {
			adapter := BuilderExecutorAdapter{Executor: stubExecutor{}, SessionAction: action}
			want := executor.SessionRef{
				Executor: previous.Executor, SessionID: previous.SessionID, Action: executor.SessionAction(action),
				RecoveryKind: previous.RecoveryKind, RecoveryKey: previous.RecoveryKey,
			}
			if got := adapter.session(previous, workflow.ExecutionModeBuild); got != want {
				t.Fatalf("session = %+v, want %+v", got, want)
			}
		})
	}
}

func TestBuilderExecutorAdapterMapsFailures(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		result     executor.ExecuteResult
		err, cause error
	}{
		{"reported failure", "paused_limit", executor.ExecuteResult{Outcome: executor.OutcomePausedLimit, FailureKind: executor.FailurePausedLimit}, nil, nil},
		{"structured error", "protocol_error", executor.ExecuteResult{}, &executor.ExecutionError{Kind: executor.FailureProtocolError, Message: "bad JSON"}, nil},
		{"error with successful flag", "canceled", executor.ExecuteResult{OK: true}, context.Canceled, context.Canceled},
		{"idle timeout", "idle_timeout", executor.ExecuteResult{}, &executor.ExecutionError{Kind: executor.FailureIdleTimeout}, context.DeadlineExceeded},
		{"timeout without error", "timed_out", executor.ExecuteResult{FailureKind: executor.FailureTimeout}, nil, context.DeadlineExceeded},
		{"inconsistent success", "protocol_error", executor.ExecuteResult{OK: true, Outcome: executor.OutcomeFailed}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, _, allocate := newAdapterStore(t)
			adapter := BuilderExecutorAdapter{
				Workspace: workspace, AllocateStep: allocate,
				Executor: stubExecutor{execute: func(context.Context, executor.ExecuteRequest) (executor.ExecuteResult, error) {
					return tc.result, tc.err
				}},
			}
			out, err := adapter.Build(t.Context(), workflow.BuilderInput{ExecutionMode: workflow.ExecutionModeBuild})
			var coded workflow.CodedError
			if out != (workflow.BuilderOutput{}) || !errors.As(err, &coded) || coded.ErrorCode() != tc.code ||
				tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("Build = %+v, %v, want zero output and %q", out, err, tc.code)
			}
		})
	}
}

func TestBuilderOutputValidationLayers(t *testing.T) {
	for _, tc := range []struct {
		name, data, message string
		capable             bool
	}{
		{"invalid JSON", `{"status":`, "Builder output JSON format", true},
		{"schema violation", `{"status":"completed","summary":false,"files_changed":[],"commands_run":[],"risks_or_notes":[],"error_type":null,"error_detail":null}`, "Builder output schema", true},
		{"missing error type", `{"status":"completed","summary":"done","files_changed":[],"commands_run":[],"risks_or_notes":[],"error_detail":null}`, `Builder output schema: $["error_type"] is required`, true},
		{"missing error detail", `{"status":"completed","summary":"done","files_changed":[],"commands_run":[],"risks_or_notes":[],"error_type":null}`, `Builder output schema: $["error_detail"] is required`, true},
		{"empty summary", `{"status":"completed","summary":" \t","files_changed":[],"commands_run":[],"risks_or_notes":[],"error_type":null,"error_detail":null}`, "Builder report requires a non-empty summary", true},
		{"invalid status", `{"status":"unknown","summary":"done","files_changed":[],"commands_run":[],"risks_or_notes":[],"error_type":null,"error_detail":null}`, "Builder output schema", true},
		{"required structured output missing", "", "missing Builder structured output", true},
		{"structured output returned without capability", `{}`, "Builder output schema", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, _, allocate := newAdapterStore(t)
			adapter := BuilderExecutorAdapter{
				Workspace: workspace, AllocateStep: allocate,
				Executor: stubExecutor{
					caps: executor.Capabilities{OutputSchema: tc.capable},
					execute: func(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
						if req.RequireOutputSchema != tc.capable || string(req.OutputSchema) != builderOutputSchema {
							t.Fatal("Builder did not supply its output schema for the executor's capability")
						}
						return executor.ExecuteResult{
							OK: true, Outcome: executor.OutcomeCompleted, FailureKind: executor.FailureNone,
							Output:   &executor.AgentOutput{Text: "fallback text", Structured: json.RawMessage(tc.data)},
							Observed: executor.ObservedExecution{ExitCode: 0},
						}, nil
					},
				},
			}
			out, err := adapter.Build(t.Context(), workflow.BuilderInput{ExecutionMode: workflow.ExecutionModeBuild})
			var failure *builderError
			if out != (workflow.BuilderOutput{}) || !errors.As(err, &failure) || failure.ErrorCode() != "protocol_error" ||
				!strings.Contains(failure.Error(), tc.message) || failure.diagnostics.ExitCode != 0 {
				t.Fatalf("Build = %+v, %v, want a protocol error containing %q", out, err, tc.message)
			}
		})
	}
}

func TestBuilderStructuredFailureReports(t *testing.T) {
	const secret = "builder-report-fixture-secret"
	for _, status := range []string{"blocked", "failed"} {
		t.Run(status, func(t *testing.T) {
			workspace, _, allocate := newAdapterStore(t)
			usageCalled := false
			output := executor.AgentOutput{Structured: json.RawMessage(`{
				"status":"` + status + `","summary":"Problem: ` + secret + `",
				"files_changed":["` + secret + `"],"commands_run":["` + secret + `"],
				"risks_or_notes":["` + secret + `"],"error_type":"` + secret + `","error_detail":"` + secret + `"
			}`)}
			adapter := BuilderExecutorAdapter{
				Workspace: workspace, AllocateStep: allocate, Policy: executor.Policy{Env: map[string]string{"API_TOKEN": secret}},
				Executor: stubExecutor{
					caps: executor.Capabilities{OutputSchema: true},
					execute: func(context.Context, executor.ExecuteRequest) (executor.ExecuteResult, error) {
						return executor.ExecuteResult{
							OK: true, Outcome: executor.OutcomeCompleted, FailureKind: executor.FailureNone,
							Output:   &output,
							Observed: executor.ObservedExecution{ExitCode: 0},
						}, nil
					},
				},
				OnStepUsage: func(_ string, _ string, _ workflow.ExecutionMode, ok bool, _ workflow.TokenUsage) error {
					usageCalled = true
					if ok {
						t.Error("usage recorded a successful step for a Builder failure report")
					}
					return nil
				},
			}
			out, err := adapter.Build(t.Context(), workflow.BuilderInput{ExecutionMode: workflow.ExecutionModeBuild})
			want := "Builder reported " + status + ": Problem: [REDACTED]"
			var failure *builderError
			if out != (workflow.BuilderOutput{}) || !errors.As(err, &failure) || failure.ErrorCode() != "execution_error" ||
				failure.Error() != want || failure.FaultCategory() != workflow.FaultNonRetryable ||
				failure.diagnostics == nil || failure.diagnostics.ExitCode != 0 || !usageCalled {
				t.Fatalf("Build = %+v, %v, want zero output and non-retryable execution error %q with diagnostics", out, err, want)
			}
			report, err := decodeBuilderReport(&output, true, executor.NewRedactor(adapter.Policy.Env))
			if err != nil || !report.Unverified || report.Summary != "Problem: [REDACTED]" ||
				report.ErrorType != "[REDACTED]" || report.ErrorDetail != "[REDACTED]" {
				t.Fatalf("unexpected decoded Builder failure report: %+v, %v", report, err)
			}
			for _, values := range [][]string{report.FilesChanged, report.CommandsRun, report.RisksOrNotes} {
				if len(values) != 1 || values[0] != "[REDACTED]" {
					t.Fatalf("unexpected redacted report values: %v", values)
				}
			}
		})
	}
}

func TestBuilderTextOutputFallback(t *testing.T) {
	const secret = "builder-text-fixture-secret"
	for _, tc := range []struct {
		name   string
		output *executor.AgentOutput
		want   string
	}{
		{"redacted text", &executor.AgentOutput{Text: "Implemented " + secret}, "Implemented [REDACTED]"},
		{"empty text", &executor.AgentOutput{Text: " \t\n"}, ""},
		{"missing output", nil, ""},
		{"structured output without declared capability", &executor.AgentOutput{
			Text: "different fallback text", Structured: json.RawMessage(`{
				"status":"completed","summary":"Structured result",
				"files_changed":[],"commands_run":[],"risks_or_notes":[],"error_type":null,"error_detail":null
			}`),
		}, "Structured result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, _, allocate := newAdapterStore(t)
			adapter := BuilderExecutorAdapter{
				Workspace: workspace, AllocateStep: allocate, Policy: executor.Policy{Env: map[string]string{"API_TOKEN": secret}},
				Executor: stubExecutor{execute: func(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
					if req.RequireOutputSchema || string(req.OutputSchema) != builderOutputSchema {
						t.Fatal("text-only executor must receive an optional Builder output schema")
					}
					return executor.ExecuteResult{
						OK: true, Outcome: executor.OutcomeCompleted, FailureKind: executor.FailureNone, Output: tc.output,
					}, nil
				}},
			}
			out, err := adapter.Build(t.Context(), workflow.BuilderInput{ExecutionMode: workflow.ExecutionModeBuild})
			if tc.want == "" {
				if out != (workflow.BuilderOutput{}) || errorCode(err, "") != "protocol_error" {
					t.Fatalf("Build = %+v, %v, want protocol error", out, err)
				}
				return
			}
			if err != nil || out.Summary != tc.want || out.Reported == nil || !out.Reported.Unverified ||
				out.Reported.Summary != tc.want || len(out.Reported.FilesChanged) != 0 || len(out.Reported.CommandsRun) != 0 {
				t.Fatalf("Build = %+v, %v, want unverified summary %q", out, err, tc.want)
			}
		})
	}
}

func TestBuilderTextOutputFallbackBounds(t *testing.T) {
	atLimit := strings.Repeat("é", maxBuilderOutputBytes/len("é"))
	for _, tc := range []struct {
		name, text, wantError string
	}{
		{"at byte limit", atLimit, ""},
		{"over byte limit", atLimit + "x", "exceeds 4194304 bytes"},
		{"invalid UTF-8", "implemented\xff", "valid UTF-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report, err := decodeBuilderReport(&executor.AgentOutput{Text: tc.text}, false, executor.Redactor{})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("decodeBuilderReport error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || report.Summary != tc.text || !report.Unverified {
				t.Fatalf("decodeBuilderReport returned %d bytes, unverified = %t, error = %v", len(report.Summary), report.Unverified, err)
			}
		})
	}
}

func TestBuilderExecutorAdapterStopsBeforeLaunch(t *testing.T) {
	workspace := t.TempDir()
	adapter := BuilderExecutorAdapter{
		Workspace: workspace,
		Executor: stubExecutor{execute: func(context.Context, executor.ExecuteRequest) (executor.ExecuteResult, error) {
			t.Fatal("unreserved step was launched")
			return executor.ExecuteResult{}, nil
		}},
		AllocateStep: func(string, workflow.ExecutionMode, workflow.SessionAction) (workflow.StepAllocation, error) {
			return workflow.StepAllocation{}, &storage.ErrRunLocked{RunID: "run"}
		},
	}
	for _, tc := range []struct {
		policy executor.Policy
		code   string
	}{
		{executor.Policy{RequireNativeSandbox: true}, "policy_unsupported"},
		{executor.Policy{}, "lock_conflict"},
	} {
		adapter.Policy = tc.policy
		_, err := adapter.Build(t.Context(), workflow.BuilderInput{ExecutionMode: workflow.ExecutionModeBuild})
		var coded workflow.CodedError
		if !errors.As(err, &coded) || coded.ErrorCode() != tc.code {
			t.Fatalf("Build error = %v, want %s", err, tc.code)
		}
	}

	adapter.AllocateStep = func(string, workflow.ExecutionMode, workflow.SessionAction) (workflow.StepAllocation, error) {
		return workflow.StepAllocation{
			StepID: "step-without-intent", StepSeq: 1, StepArtifactDir: filepath.Join(workspace, "step"),
			SessionDataDir: filepath.Join(workspace, "sessions"), InstanceConfigDir: filepath.Join(workspace, "config"),
		}, nil
	}
	_, err := adapter.Build(t.Context(), workflow.BuilderInput{ExecutionMode: workflow.ExecutionModeBuild})
	var coded workflow.CodedError
	if !errors.As(err, &coded) || coded.ErrorCode() != "env_error" {
		t.Fatalf("Build error = %v, want env_error for missing intent", err)
	}
}

func newAdapterStore(t *testing.T) (string, *storage.Store, StepAllocator) {
	t.Helper()
	store, err := storage.New(t.TempDir(), "roleadapter-test-v1")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.CreateRun("run")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	workspace := t.TempDir()
	if err := store.Commit(storage.RunMetadata{
		RunID: "run", Status: workflow.StatusRunning, Workspace: workspace, BuilderConfig: json.RawMessage(`{}`),
		RoleModes: workflow.RoleModes{Builder: workflow.RoleModeExecutor}, ExecutorSelection: workflow.ExecutorSelection{Builder: "stub"},
	}, workflow.ExecutionTrace{}); err != nil {
		t.Fatal(err)
	}
	return workspace, store, func(name string, mode workflow.ExecutionMode, action workflow.SessionAction) (workflow.StepAllocation, error) {
		return store.AllocateStepForSession("run", name, mode, action)
	}
}

func TestBuilderFailureDiagnostics(t *testing.T) {
	workspace, _, allocate := newAdapterStore(t)
	const secret = "adapter-diagnostic-secret"
	var usageCalls int
	wantUsage := workflow.TokenUsage{
		InputTokens: 13, CachedInputTokens: 3, UncachedInputTokens: 10, OutputTokens: 6, TotalTokens: 19, ReasoningOutputTokens: 2, Known: true,
	}
	adapter := BuilderExecutorAdapter{
		Workspace: workspace, AllocateStep: allocate, Policy: executor.Policy{Env: map[string]string{"API_TOKEN": secret}},
		Executor: stubExecutor{execute: func(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
			return executor.ExecuteResult{
				Outcome: executor.OutcomeFailed, FailureKind: executor.FailureExecutionError,
				Observed: executor.ObservedExecution{
					ExitCode: 43, StderrTail: "credential " + secret, Usage: executor.Usage{InputTokens: 13, CachedInputTokens: 3, OutputTokens: 6, TotalTokens: 19, ReasoningOutputTokens: 2, Known: true},
					Session:   executor.SessionRef{SessionID: "failed-thread", Action: executor.SessionActionNew},
					Artifacts: executor.Artifacts{StderrLog: filepath.Join(req.Dirs.StepArtifactDir, "stderr.log")},
				},
			}, &executor.ExecutionError{Outcome: executor.OutcomeFailed, Kind: executor.FailureExecutionError, Message: "error " + secret}
		}},
		OnStepUsage: func(stepID, name string, mode workflow.ExecutionMode, ok bool, usage workflow.TokenUsage) error {
			if stepID != "step-001-stub" || name != "stub" || mode != workflow.ExecutionModeBuild || ok || usage != wantUsage {
				t.Fatalf("failed step callback: %s %s %s %+v", name, stepID, mode, usage)
			}
			usageCalls++
			return nil
		},
	}
	output, err := adapter.Build(t.Context(), workflow.BuilderInput{ExecutionMode: workflow.ExecutionModeBuild})
	var failure workflow.DiagnosticError
	if output != (workflow.BuilderOutput{}) || !errors.As(err, &failure) || strings.Contains(err.Error(), secret) {
		t.Fatalf("unexpected Builder failure: %+v (%v)", output, err)
	}
	diag := failure.FailureDiagnostics()
	if diag == nil || diag.StepID != "step-001-stub" || diag.ExitCode != 43 || diag.StderrTail != "credential [REDACTED]" ||
		diag.StderrLog != filepath.Join(diag.ArtifactDir, "stderr.log") || diag.Usage != wantUsage || usageCalls != 1 ||
		diag.Session == nil || diag.Session.SessionID != "failed-thread" {
		t.Fatalf("missing diagnostic data: %+v", diag)
	}
}

func TestBuilderExecutorAdapterPassesIsolatedResourceSnapshot(t *testing.T) {
	workspace, _, allocate := newAdapterStore(t)
	builder := BuilderExecutorAdapter{
		Workspace: workspace, AllocateStep: allocate,
		Policy: executor.Policy{SandboxMode: "workspace-write"},
		Resources: workflow.ResourceSnapshot{
			SkillsDir:    filepath.Join(t.TempDir(), "skills"),
			SkillDigests: map[string]string{"fixture/SKILL.md": "digest"},
			MCPEnabled:   true, MCPServerNames: []string{"local"},
		},
	}
	called := false
	builder.Executor = stubExecutor{
		caps: executor.Capabilities{ManagedSkills: true, ManagedMCP: true},
		execute: func(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
			called = true
			if req.Policy.SandboxMode != "workspace-write" || req.Resources.SkillsDir != builder.Resources.SkillsDir ||
				req.Resources.SkillDigests["fixture/SKILL.md"] != "digest" || !req.Resources.MCPEnabled ||
				len(req.Resources.MCPServerNames) != 1 || req.Resources.MCPServerNames[0] != "local" {
				t.Fatalf("builder resource request: %+v, policy %+v", req.Resources, req.Policy)
			}
			req.Resources.SkillDigests["fixture/SKILL.md"] = "changed"
			req.Resources.MCPServerNames[0] = "changed"
			return executor.ExecuteResult{
				OK: true, Outcome: executor.OutcomeCompleted, FailureKind: executor.FailureNone,
				Output: &executor.AgentOutput{Text: "Resources received."},
			}, nil
		},
	}
	if _, err := builder.Build(t.Context(), workflow.BuilderInput{ExecutionMode: workflow.ExecutionModeBuild}); err != nil ||
		!called || builder.Resources.SkillDigests["fixture/SKILL.md"] != "digest" || builder.Resources.MCPServerNames[0] != "local" {
		t.Fatalf("builder did not receive its own copy of the resource snapshot: called=%t, resources=%+v, error=%v", called, builder.Resources, err)
	}

	builder.Executor = stubExecutor{}
	builder.AllocateStep = func(string, workflow.ExecutionMode, workflow.SessionAction) (workflow.StepAllocation, error) {
		t.Fatal("unsupported resources caused an allocation")
		return workflow.StepAllocation{}, nil
	}
	_, err := builder.Build(t.Context(), workflow.BuilderInput{ExecutionMode: workflow.ExecutionModeBuild})
	var failure workflow.CodedError
	if !errors.As(err, &failure) || failure.ErrorCode() != "policy_unsupported" {
		t.Fatalf("unsupported resource request was accepted: %v", err)
	}
}

func TestVerificationRepairContinuationRequiresSavedSessionAndCapability(t *testing.T) {
	for _, tc := range []struct {
		name, code, session string
		resume              bool
	}{
		{"unsupported", "policy_unsupported", "session", false},
		{"missing", "protocol_error", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := BuilderExecutorAdapter{
				Executor:                  stubExecutor{caps: executor.Capabilities{SessionResume: tc.resume}},
				VerifyRepairSessionAction: workflow.SessionActionContinue,
				AllocateStep: func(string, workflow.ExecutionMode, workflow.SessionAction) (workflow.StepAllocation, error) {
					t.Fatal("verification repair allocated a step without a valid continuation")
					return workflow.StepAllocation{}, nil
				},
			}
			_, err := a.Build(t.Context(), workflow.BuilderInput{
				ExecutionMode: workflow.ExecutionModeVerifyRework, Session: workflow.SessionRef{Executor: "stub", SessionID: tc.session},
			})
			if errorCode(err, "") != tc.code {
				t.Fatalf("continuation error = %v, code = %s", err, errorCode(err, ""))
			}
		})
	}
}

func TestBuilderRetryClassificationAndNewSession(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      executor.FailureKind
		retryable bool
		category  workflow.FaultCategory
	}{
		{"transient TLS", executor.FailureEnvError, true, workflow.FaultEnvTransient},
		{"unknown or auth", executor.FailureEnvError, false, workflow.FaultNonRetryable},
		{"protocol", executor.FailureProtocolError, false, workflow.FaultProtocol},
		{"usage limit", executor.FailurePausedLimit, false, workflow.FaultPausedLimit},
		{"binary", executor.FailureBinaryNotFound, true, workflow.FaultNonRetryable},
		{"policy", executor.FailurePolicyUnsupported, true, workflow.FaultNonRetryable},
		{"version", executor.FailureKind("executor_version_probe_failed"), true, workflow.FaultNonRetryable},
		{"cancellation", executor.FailureCanceled, true, workflow.FaultNonRetryable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, _, allocate := newAdapterStore(t)
			adapter := BuilderExecutorAdapter{
				Workspace: workspace, AllocateStep: allocate, VerifyRepairSessionAction: workflow.SessionActionContinue,
				Executor: stubExecutor{caps: executor.Capabilities{SessionResume: true}, execute: func(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
					if req.Session.Action != executor.SessionActionNew || req.Session.SessionID != "" || req.Session.RecoveryKey != "" ||
						strings.Contains(req.Prompt, "failed.patch") || !strings.Contains(req.Prompt, "Follow the required result format.") {
						t.Fatalf("unexpected retry request: %+v", req)
					}
					return executor.ExecuteResult{
						FailureKind: tc.kind,
						Observed:    executor.ObservedExecution{ExitCode: 1},
					}, &executor.ExecutionError{Kind: tc.kind, Message: tc.name, Retryable: tc.retryable}
				}},
			}
			_, err := adapter.Build(t.Context(), workflow.BuilderInput{
				ExecutionMode: workflow.ExecutionModeVerifyRework, ForceNewSession: true, RetryHint: "Follow the required result format.",
				Session: workflow.SessionRef{Executor: "stub", SessionID: "old-session", RecoveryKey: "old-turn"},
			})
			var failure *builderError
			if !errors.As(err, &failure) || failure.FaultCategory() != tc.category ||
				failure.diagnostics == nil || failure.diagnostics.Retryable != (tc.category == workflow.FaultEnvTransient) {
				t.Fatalf("Builder classification = %+v, %v", failure, err)
			}
		})
	}
}
