// Package contracttest exercises the shared Executor contract against a
// controlled fixture. It makes no assumptions about an executor's role.
package contracttest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

// Scenario identifies the behavior to program into the fixture.
type Scenario string

const (
	HappyPath       Scenario = "happy_path"
	MissingBinary   Scenario = "missing_binary"
	MalformedOutput Scenario = "protocol_error"
	SchemaMismatch  Scenario = "schema_mismatch"
	ExecutionError  Scenario = "env_error"
	PausedLimit     Scenario = "paused_limit"
	NoisyIdle       Scenario = "idle_timeout"
	Grandchild      Scenario = "cancel_with_grandchild"
	CredentialEcho  Scenario = "credential_redaction"
	InterruptedTurn Scenario = "interrupted_turn"
)

// CredentialEnv carries the synthetic credential for CredentialEcho and
// ExecutionError. Configure can copy it to the fixture's own environment key.
const CredentialEnv = "EXECUTOR_CONTRACT_TEST_TOKEN"

const (
	credential   = "csm-contract-fixture-secret-8f29"
	sessionSeed  = "contract fixture session seed"
	reviewSchema = `{
		"type": "object",
		"required": ["verdict", "notes"],
		"properties": {
			"verdict": {"type": "string", "enum": ["accept", "revise"]},
			"notes": {"type": ["string", "null"]}
		},
		"additionalProperties": false
	}`
)

// SuiteConfig supplies controlled executors with the same capabilities. The
// CredentialEcho fixture should echo CredentialEnv in an event and agent output.
// ExecutionError should include it in a diagnostic when present. For Continue
// and RecoverTurn, the fixture's output should include the lowercase SHA-256
// hex digest of the initial prompt read from the persisted session.
// With a requested schema, MalformedOutput and SchemaMismatch must exit normally
// after emitting invalid JSON and valid but non-conforming JSON, respectively.
type SuiteConfig struct {
	New       func(t *testing.T, scenario Scenario) executor.Executor
	Configure func(t *testing.T, scenario Scenario, req *executor.ExecuteRequest) ScenarioHooks
}

type ScenarioHooks struct {
	// Supply both grandchild hooks for Grandchild. The wait hook must
	// honor cancellation. The check must verify that a descendant was
	// launched and stopped, including when the root exited first.
	WaitForGrandchild     func(context.Context) error
	CheckGrandchildExited func(*testing.T)
	// CheckDirectories verifies fixture-side use of the instance config
	// and session data directories in the successful directory test.
	CheckDirectories func(*testing.T)
}

func Run(t *testing.T, cfg SuiteConfig) {
	t.Helper()
	if cfg.New == nil || cfg.Configure == nil {
		t.Fatal("contract suite requires an executor factory and scenario configuration")
	}
	caps := newExecutor(t, cfg, HappyPath).Capabilities()

	t.Run("preflight", func(t *testing.T) {
		req := newRequest(t)
		valid := newExecutor(t, cfg, HappyPath)
		missing := newExecutor(t, cfg, MissingBinary)
		cfg.Configure(t, HappyPath, &req)
		if err := valid.Preflight(t.Context(), executor.PreflightRequest{Workspace: req.Workspace, Policy: req.Policy}); err != nil {
			t.Fatalf("valid preflight: %v", err)
		}
		req = newRequest(t)
		cfg.Configure(t, MissingBinary, &req)
		var failure *executor.ExecutionError
		err := missing.Preflight(t.Context(), executor.PreflightRequest{Workspace: req.Workspace, Policy: req.Policy})
		if !errors.As(err, &failure) || failure.Kind != executor.FailureBinaryNotFound {
			t.Fatalf("missing binary preflight: got %v, want binary_not_found", err)
		}
	})
	t.Run("happy_path", func(t *testing.T) {
		ex := newExecutor(t, cfg, HappyPath)
		req := newRequest(t)
		cfg.Configure(t, HappyPath, &req)
		got, err := ex.Execute(t.Context(), req)
		requireSuccess(t, ex, req, got, err)
		requireTextOutput(t, got)
	})
	t.Run("malformed_output", func(t *testing.T) {
		got, err := executeScenario(t, cfg, MalformedOutput)
		requireFailure(t, got, err, executor.OutcomeInvalidResult, executor.FailureProtocolError)
	})
	t.Run("execution_error", func(t *testing.T) {
		got, err := executeScenario(t, cfg, ExecutionError)
		requireFailure(t, got, err, "", executor.FailureEnvError, executor.FailureExecutionError)
	})
	if caps.PausedLimit {
		t.Run("paused_limit", func(t *testing.T) {
			got, err := executeScenario(t, cfg, PausedLimit)
			requireFailure(t, got, err, executor.OutcomePausedLimit, executor.FailurePausedLimit)
		})
	}
	t.Run("total_timeout", func(t *testing.T) {
		ex := newExecutor(t, cfg, Grandchild)
		req := newRequest(t)
		req.Policy.Timeout = 1500 * time.Millisecond
		hooks := grandchildHooks(t, cfg, &req)
		got, err := ex.Execute(t.Context(), req)
		requireFailure(t, got, err, executor.OutcomeTimedOut, executor.FailureTimeout)
		if !got.Observed.TimedOut || got.Observed.IdleTimedOut || got.Observed.Canceled || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("inconsistent timeout: observed=%+v error=%v", got.Observed, err)
		}
		hooks.CheckGrandchildExited(t)
	})
	t.Run("noisy_idle_timeout", func(t *testing.T) {
		ex := newExecutor(t, cfg, NoisyIdle)
		req := newRequest(t)
		req.Policy.Timeout = 3 * time.Second
		req.Policy.IdleTimeout = 350 * time.Millisecond
		cfg.Configure(t, NoisyIdle, &req)
		got, err := ex.Execute(t.Context(), req)
		requireFailure(t, got, err, executor.OutcomeIdleTimedOut, executor.FailureIdleTimeout)
		if !got.Observed.IdleTimedOut || got.Observed.TimedOut || got.Observed.Canceled ||
			got.Observed.LogEventCount < 2 || got.Observed.EffectiveProgressCount != 0 {
			t.Fatalf("inconsistent idle timeout: %+v", got.Observed)
		}
	})
	t.Run("cancel_process_group", func(t *testing.T) {
		ex := newExecutor(t, cfg, Grandchild)
		req := newRequest(t)
		hooks := grandchildHooks(t, cfg, &req)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		readyCtx, stopWaiting := context.WithTimeout(t.Context(), 4*time.Second)
		defer stopWaiting()
		ready := make(chan error, 1)
		go func() {
			ready <- hooks.WaitForGrandchild(readyCtx)
			cancel()
		}()
		got, err := ex.Execute(ctx, req)
		stopWaiting()
		if readyErr := <-ready; readyErr != nil {
			t.Fatalf("grandchild failed to start: %v", readyErr)
		}
		requireFailure(t, got, err, executor.OutcomeCanceled, executor.FailureCanceled)
		if !got.Observed.Canceled || got.Observed.TimedOut || got.Observed.IdleTimedOut || !errors.Is(err, context.Canceled) {
			t.Fatalf("inconsistent cancellation: observed=%+v error=%v", got.Observed, err)
		}
		hooks.CheckGrandchildExited(t)
	})

	runSecurity(t, cfg, caps)
	t.Run("output_schema", func(t *testing.T) { testOutputSchema(t, cfg, caps) })
	t.Run("credential_redaction", func(t *testing.T) { testCredentials(t, cfg) })
	if caps.OutputSchema {
		t.Run("structured_credential_redaction", func(t *testing.T) {
			testCredentialOutput(t, cfg, json.RawMessage(reviewSchema))
		})
	}
	t.Run("directory_separation", func(t *testing.T) {
		ex := newExecutor(t, cfg, HappyPath)
		req := newRequest(t)
		hooks := cfg.Configure(t, HappyPath, &req)
		if hooks.CheckDirectories == nil {
			t.Fatal("directory separation requires a fixture directory check")
		}
		dirs := req.Dirs
		if sameFile(dirs.InstanceConfigDir, dirs.SessionDataDir) || sameFile(dirs.SessionDataDir, dirs.StepArtifactDir) ||
			sameFile(dirs.InstanceConfigDir, dirs.StepArtifactDir) {
			t.Fatalf("fixture requires distinct directories: %+v", dirs)
		}
		got, err := ex.Execute(t.Context(), req)
		requireSuccess(t, ex, req, got, err)
		hooks.CheckDirectories(t)
	})

	if caps.SessionResume {
		t.Run("session_continue", func(t *testing.T) { testSessionContinue(t, cfg) })
	} else {
		t.Run("session_continue_unsupported", func(t *testing.T) {
			testUnsupportedSession(t, cfg, executor.SessionActionContinue)
		})
	}
	if caps.InterruptedTurnRecovery {
		t.Run("interrupted_turn_recovery", func(t *testing.T) { testRecovery(t, cfg) })
	} else {
		t.Run("interrupted_turn_recovery_unsupported", func(t *testing.T) {
			testUnsupportedSession(t, cfg, executor.SessionActionRecoverTurn)
		})
	}
}

func newRequest(t *testing.T) executor.ExecuteRequest {
	t.Helper()
	root := t.TempDir()
	return executor.ExecuteRequest{
		StepID:    "step-001",
		Session:   executor.SessionRef{EnvID: "env-001"},
		Workspace: makeDir(t, root, "workspace"),
		Prompt:    "contract fixture prompt",
		Dirs: executor.ExecutionDirs{
			InstanceConfigDir: makeDir(t, root, "config"),
			SessionDataDir:    makeDir(t, root, "env-001"),
			StepArtifactDir:   makeDir(t, root, "step-001"),
		},
		Policy: executor.Policy{Timeout: 8 * time.Second},
	}
}

func makeDir(t *testing.T, parent, name string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := hostfs.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func newExecutor(t *testing.T, cfg SuiteConfig, scenario Scenario) executor.Executor {
	t.Helper()
	ex := cfg.New(t, scenario)
	if ex == nil || strings.TrimSpace(ex.Name()) == "" {
		t.Fatalf("fixture %s has no named executor", scenario)
	}
	return ex
}

func executeScenario(t *testing.T, cfg SuiteConfig, scenario Scenario) (executor.ExecuteResult, error) {
	t.Helper()
	ex := newExecutor(t, cfg, scenario)
	req := newRequest(t)
	cfg.Configure(t, scenario, &req)
	return ex.Execute(t.Context(), req)
}

func grandchildHooks(t *testing.T, cfg SuiteConfig, req *executor.ExecuteRequest) ScenarioHooks {
	t.Helper()
	hooks := cfg.Configure(t, Grandchild, req)
	if hooks.WaitForGrandchild == nil || hooks.CheckGrandchildExited == nil {
		t.Fatal("grandchild scenarios require launch and cleanup probes")
	}
	return hooks
}

func requireSuccess(t *testing.T, ex executor.Executor, req executor.ExecuteRequest, got executor.ExecuteResult, err error) {
	t.Helper()
	if err != nil || !got.OK || got.Outcome != executor.OutcomeCompleted || got.FailureKind != executor.FailureNone ||
		got.FailureMessage != "" || got.Executor != ex.Name() || got.Output == nil ||
		(strings.TrimSpace(got.Output.Text) == "" && len(got.Output.Structured) == 0) {
		t.Fatalf("invalid successful result: %+v, error=%v", got, err)
	}
	obs := got.Observed
	if obs.ExitCode != 0 || obs.StepID != req.StepID || obs.TimedOut || obs.IdleTimedOut || obs.Canceled ||
		!sameFile(obs.SecurityBoundary.WorkspacePath, req.Workspace) ||
		!sameFile(obs.Artifacts.Dir, req.Dirs.StepArtifactDir) {
		t.Fatalf("missing or inconsistent observed execution facts: %+v", obs)
	}
	dirInfo, err := os.Stat(req.Dirs.StepArtifactDir)
	if err != nil || !hostfs.PrivateDir(req.Dirs.StepArtifactDir, dirInfo) {
		t.Fatalf("step artifact directory must be 0700: %v %v", dirInfo, err)
	}
	entries, err := os.ReadDir(req.Dirs.StepArtifactDir)
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		files++
		assertPrivateFile(t, filepath.Join(req.Dirs.StepArtifactDir, entry.Name()))
	}
	if files == 0 {
		t.Fatal("successful invocation has no step artifact files")
	}
	for _, path := range []string{obs.Artifacts.StdoutLog, obs.Artifacts.StderrLog, obs.Artifacts.OutputFile} {
		if path != "" {
			if !sameFile(filepath.Dir(path), req.Dirs.StepArtifactDir) {
				t.Fatalf("artifact outside the step directory: %s", path)
			}
			assertPrivateFile(t, path)
		}
	}
}

func requireTextOutput(t *testing.T, got executor.ExecuteResult) {
	t.Helper()
	if got.Output == nil || strings.TrimSpace(got.Output.Text) == "" || len(got.Output.Structured) != 0 {
		t.Fatalf("expected text output, got %+v", got.Output)
	}
}

func requireStructuredOutput(t *testing.T, got executor.ExecuteResult, schema json.RawMessage) {
	t.Helper()
	if got.Output == nil {
		t.Fatal("missing structured output")
	}
	if err := executor.ValidateStructuredOutput(schema, got.Output.Structured); err != nil {
		t.Fatalf("returned structured output violates the caller's schema: %v", err)
	}
}

func testOutputSchema(t *testing.T, cfg SuiteConfig, caps executor.Capabilities) {
	t.Helper()
	if !caps.OutputSchema {
		ex, req := securityRequest(t, cfg)
		req.OutputSchema = json.RawMessage(reviewSchema)
		req.RequireOutputSchema = true
		assertNoLaunch(t, ex, req)
		req.RequireOutputSchema = false
		got, err := ex.Execute(t.Context(), req)
		requireSuccess(t, ex, req, got, err)
		requireTextOutput(t, got)
		return
	}
	for _, tc := range []struct {
		name     string
		scenario Scenario
	}{
		{"review", HappyPath},
		{"malformed_json", MalformedOutput},
		{"schema_mismatch", SchemaMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := newExecutor(t, cfg, tc.scenario)
			req := newRequest(t)
			req.Prompt = "Review the supplied analysis and explain your verdict."
			req.OutputSchema = json.RawMessage(reviewSchema)
			req.RequireOutputSchema = true
			cfg.Configure(t, tc.scenario, &req)
			got, err := ex.Execute(t.Context(), req)
			if tc.scenario == HappyPath {
				requireSuccess(t, ex, req, got, err)
				requireStructuredOutput(t, got, req.OutputSchema)
				return
			}
			requireFailure(t, got, err, executor.OutcomeInvalidResult, executor.FailureProtocolError)
			if got.Observed.ExitCode != 0 || got.Output != nil {
				t.Fatalf("expected rejection of agent output after successful subprocess exit: %+v", got)
			}
		})
	}
}

func assertPrivateFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !hostfs.PrivateFile(path, info) {
		t.Fatalf("%s must be a regular 0600 file: %v %v", path, info, err)
	}
}

func sameFile(a, b string) bool {
	aInfo, aErr := os.Stat(a)
	bInfo, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(aInfo, bInfo)
}

func requireFailure(t *testing.T, got executor.ExecuteResult, err error, outcome executor.OutcomeStatus, kinds ...executor.FailureKind) {
	t.Helper()
	var failure *executor.ExecutionError
	if got.OK || got.Outcome == "" || got.Outcome == executor.OutcomeCompleted || got.FailureMessage == "" ||
		(outcome != "" && got.Outcome != outcome) || !slices.Contains(kinds, got.FailureKind) ||
		!errors.As(err, &failure) || failure.Outcome != got.Outcome || failure.Kind != got.FailureKind ||
		failure.ErrorCode() != string(got.FailureKind) {
		t.Fatalf("inconsistent failure: got %+v and %v, want %s / %v", got, err, outcome, kinds)
	}
}

func runSecurity(t *testing.T, cfg SuiteConfig, caps executor.Capabilities) {
	if caps.NativeSandbox {
		t.Run("native_sandbox", func(t *testing.T) {
			ex, req := securityRequest(t, cfg)
			req.Policy.RequireNativeSandbox = true
			got, err := ex.Execute(t.Context(), req)
			requireSuccess(t, ex, req, got, err)
			if !got.Observed.SecurityBoundary.NativeSandboxEnforced {
				t.Fatal("native sandbox required but enforcement was not observed")
			}
		})
	} else {
		t.Run("native_sandbox_unsupported", func(t *testing.T) {
			ex, req := securityRequest(t, cfg)
			req.Policy.RequireNativeSandbox = true
			assertNoLaunch(t, ex, req)
		})
	}
	if caps.NetworkIsolation {
		t.Run("network_isolation", func(t *testing.T) {
			ex, req := securityRequest(t, cfg)
			req.Policy.RequireNetworkIsolation = true
			got, err := ex.Execute(t.Context(), req)
			requireSuccess(t, ex, req, got, err)
			if !got.Observed.SecurityBoundary.NetworkIsolated {
				t.Fatal("network isolation required but enforcement was not observed")
			}
		})
	} else {
		t.Run("network_isolation_unsupported", func(t *testing.T) {
			ex, req := securityRequest(t, cfg)
			req.Policy.RequireNetworkIsolation = true
			assertNoLaunch(t, ex, req)
		})
	}
}

func securityRequest(t *testing.T, cfg SuiteConfig) (executor.Executor, executor.ExecuteRequest) {
	t.Helper()
	ex := newExecutor(t, cfg, HappyPath)
	req := newRequest(t)
	cfg.Configure(t, HappyPath, &req)
	return ex, req
}

func assertNoLaunch(t *testing.T, ex executor.Executor, req executor.ExecuteRequest) {
	t.Helper()
	dirs := []string{req.Dirs.StepArtifactDir, req.Dirs.InstanceConfigDir, req.Dirs.SessionDataDir}
	before := make([][]string, len(dirs))
	for i, dir := range dirs {
		before[i] = entryNames(t, dir)
	}
	events := make(chan executor.Event, 1)
	req.OnEvent = func(event executor.Event) {
		select {
		case events <- event:
		default:
		}
	}
	got, err := ex.Execute(t.Context(), req)
	requireFailure(t, got, err, executor.OutcomePolicyUnsupported, executor.FailurePolicyUnsupported)
	if got.Observed.ExitCode != -1 || got.Observed.StdoutBytes != 0 || got.Observed.StderrBytes != 0 ||
		got.Observed.Artifacts.StdoutLog != "" || got.Observed.Artifacts.StderrLog != "" || len(events) != 0 {
		t.Fatalf("unsupported request launched a subprocess: %+v", got.Observed)
	}
	for i, dir := range dirs {
		if after := entryNames(t, dir); !slices.Equal(before[i], after) {
			t.Fatalf("unsupported request changed files in %s: %v to %v", dir, before[i], after)
		}
	}
}

func entryNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func testCredentials(t *testing.T, cfg SuiteConfig) {
	t.Helper()
	testCredentialOutput(t, cfg, nil)
	req := newRequest(t)
	req.Policy.Env = map[string]string{CredentialEnv: credential}
	ex := newExecutor(t, cfg, ExecutionError)
	cfg.Configure(t, ExecutionError, &req)
	got, err := ex.Execute(t.Context(), req)
	requireFailure(t, got, err, "", executor.FailureEnvError, executor.FailureExecutionError)
	for _, message := range []string{err.Error(), got.FailureMessage} {
		if strings.Contains(message, credential) {
			t.Fatal("execution error exposed the synthetic credential")
		}
		if !strings.Contains(message, "[REDACTED]") {
			t.Fatalf("missing redaction marker: kind=%s exit=%d stderr bytes=%d", got.FailureKind, got.Observed.ExitCode, got.Observed.StderrBytes)
		}
	}
}

func testCredentialOutput(t *testing.T, cfg SuiteConfig, schema json.RawMessage) {
	t.Helper()
	req := newRequest(t)
	req.OutputSchema, req.RequireOutputSchema = schema, len(schema) > 0
	req.Policy.Env = map[string]string{CredentialEnv: credential}
	ex := newExecutor(t, cfg, CredentialEcho)
	cfg.Configure(t, CredentialEcho, &req)
	events := make(chan executor.Event, 128)
	req.OnEvent = func(e executor.Event) {
		select {
		case events <- e:
		default:
		}
	}
	got, err := ex.Execute(t.Context(), req)
	requireSuccess(t, ex, req, got, err)
	output := got.Output.Text
	if len(schema) > 0 {
		requireStructuredOutput(t, got, schema)
		output = string(got.Output.Structured)
	}
	if strings.Contains(output, credential) || strings.Contains(got.Output.Text, credential) ||
		!strings.Contains(output, "[REDACTED]") {
		t.Fatal("agent output did not redact the credential")
	}
	if strings.Contains(got.Observed.StderrTail, credential) {
		t.Fatal("stderr diagnostics exposed the credential")
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	redactedEvent := false
	for !redactedEvent || len(events) > 0 {
		select {
		case event := <-events:
			content := event.Message + event.RawType
			if strings.Contains(content, credential) {
				t.Fatal("event exposed the credential")
			}
			redactedEvent = redactedEvent || strings.Contains(content, "[REDACTED]")
		case <-timer.C:
			t.Fatal("no redacted event received")
		}
	}
}

func testUnsupportedSession(t *testing.T, cfg SuiteConfig, action executor.SessionAction) {
	t.Helper()
	ex, req := securityRequest(t, cfg)
	req.Session = executor.SessionRef{Executor: ex.Name(), SessionID: "prior-session", RecoveryKey: "recovery-key", Action: action}
	assertNoLaunch(t, ex, req)
}

func testSessionContinue(t *testing.T, cfg SuiteConfig) {
	t.Helper()
	ex := newExecutor(t, cfg, HappyPath)
	req := newRequest(t)
	req.Prompt = sessionSeed
	cfg.Configure(t, HappyPath, &req)
	first, err := ex.Execute(t.Context(), req)
	requireSuccess(t, ex, req, first, err)
	if first.Observed.Session.SessionID == "" {
		t.Fatal("new session has no session ID")
	}
	firstArtifact, firstContent := snapshotArtifact(t, req.Dirs.StepArtifactDir)
	next := nextStep(t, req, "step-002")
	next.Session = first.Observed.Session
	next.Session.Action = executor.SessionActionContinue
	if ex.Capabilities().OutputSchema {
		next.OutputSchema, next.RequireOutputSchema = json.RawMessage(reviewSchema), true
	}
	cfg.Configure(t, HappyPath, &next)
	got, err := ex.Execute(t.Context(), next)
	requireSuccess(t, ex, next, got, err)
	assertSessionState(t, first.Observed.Session, next, got)
	if data, err := os.ReadFile(firstArtifact); err != nil || string(data) != firstContent {
		t.Fatalf("continuation changed an earlier artifact: %v", err)
	}
}

func testRecovery(t *testing.T, cfg SuiteConfig) {
	t.Helper()
	ex := newExecutor(t, cfg, InterruptedTurn)
	req := newRequest(t)
	req.Prompt = sessionSeed
	cfg.Configure(t, InterruptedTurn, &req)
	first, err := ex.Execute(t.Context(), req)
	requireFailure(t, first, err, executor.OutcomePausedLimit, executor.FailurePausedLimit)
	session := first.Observed.Session
	if session.SessionID == "" || session.RecoveryKey == "" {
		t.Fatal("interrupted turn has no recovery reference")
	}
	session.Action = executor.SessionActionRecoverTurn
	missing := nextStep(t, req, "step-002")
	missing.Session = session
	missing.Session.RecoveryKey = ""
	cfg.Configure(t, InterruptedTurn, &missing)
	assertNoLaunch(t, ex, missing)

	wrong := nextStep(t, req, "step-003")
	wrong.Session = session
	wrong.Session.RecoveryKey += "-mismatch"
	cfg.Configure(t, InterruptedTurn, &wrong)
	got, err := ex.Execute(t.Context(), wrong)
	requireFailure(t, got, err, "", executor.FailureProtocolError, executor.FailurePolicyUnsupported, executor.FailureExecutionError)

	correct := nextStep(t, req, "step-004")
	correct.Session = session
	if ex.Capabilities().OutputSchema {
		correct.OutputSchema, correct.RequireOutputSchema = json.RawMessage(reviewSchema), true
	}
	cfg.Configure(t, InterruptedTurn, &correct)
	got, err = ex.Execute(t.Context(), correct)
	requireSuccess(t, ex, correct, got, err)
	assertSessionState(t, session, correct, got)
}

func nextStep(t *testing.T, previous executor.ExecuteRequest, step string) executor.ExecuteRequest {
	t.Helper()
	next := previous
	next.StepID = step
	next.Prompt = "execute the next turn"
	next.Dirs.StepArtifactDir = makeDir(t, filepath.Dir(previous.Dirs.StepArtifactDir), step)
	return next
}

func snapshotArtifact(t *testing.T, dir string) (string, string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			path := filepath.Join(dir, entry.Name())
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return path, string(data)
		}
	}
	t.Fatal("no artifact to check after continuation")
	return "", ""
}

func assertSessionState(t *testing.T, prior executor.SessionRef, req executor.ExecuteRequest, got executor.ExecuteResult) {
	t.Helper()
	output := got.Output.Text
	if req.RequireOutputSchema {
		requireStructuredOutput(t, got, req.OutputSchema)
		output = string(got.Output.Structured)
	}
	if got.Observed.Session.SessionID != prior.SessionID || got.Observed.Session.Action != req.Session.Action ||
		got.Observed.Session.EnvID != req.Session.EnvID ||
		!strings.Contains(output, fmt.Sprintf("%x", sha256.Sum256([]byte(sessionSeed)))) {
		t.Fatalf("session did not resume the persisted turn: session=%+v output=%+v", got.Observed.Session, got.Output)
	}
}
