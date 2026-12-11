package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/cepp"
	"github.com/GilbertXD/CSM/internal/executor/contracttest"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func fixtureRegistration(t *testing.T, source string) registry.Registration {
	t.Helper()
	binary, err := filepath.Abs(source)
	must(t, err)
	packageDir := filepath.Join(t.TempDir(), "package")
	must(t, os.MkdirAll(filepath.Join(packageDir, "bin"), 0o700))
	data, err := os.ReadFile(binary)
	must(t, err)
	const entry = "bin/fixture"
	executable := filepath.Join(packageDir, entry)
	must(t, os.WriteFile(executable, data, 0o700))
	cmd := exec.CommandContext(t.Context(), executable, "--metadata")
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("read fixture metadata: %v\n%s", err, raw)
	}
	var manifest Manifest
	must(t, cepp.DecodeObject(raw, &manifest.PluginMetadata))
	manifest.SchemaVersion, manifest.Entry = 1, entry
	manifest.EntrySHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	raw, err = jsonv2.Marshal(manifest)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(packageDir, manifestFile), raw, 0o600))
	store := newTestStore(t)
	record, err := store.Install(t.Context(), packageDir)
	must(t, err)
	return store.Registration(record)
}

func buildFixture(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "testplugin")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".")
	cmd.Dir = "testdata/testplugin"
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build independent CEPP fixture: %v\n%s", err, out)
	}
	return binary
}

func scenarioConfig(scenario string) json.RawMessage {
	return json.RawMessage(`{"scenario":` + strconv.Quote(scenario) + `}`)
}

func buildExecutor(t *testing.T, reg registry.Registration, config json.RawMessage) executor.Executor {
	t.Helper()
	ex, err := reg.Build(config, registry.BuildOptions{})
	must(t, err)
	return ex
}

func fixtureRequest(t *testing.T) executor.ExecuteRequest {
	t.Helper()
	root := t.TempDir()
	dirs := executor.ExecutionDirs{
		StepArtifactDir: filepath.Join(root, "step"), InstanceConfigDir: filepath.Join(root, "config"), SessionDataDir: filepath.Join(root, "sessions"),
	}
	for _, dir := range []string{dirs.StepArtifactDir, dirs.InstanceConfigDir, dirs.SessionDataDir} {
		must(t, os.Mkdir(dir, 0o700))
	}
	return executor.ExecuteRequest{
		StepID: "step-001", Workspace: t.TempDir(), Prompt: "fixture", Dirs: dirs, Policy: executor.Policy{Timeout: 5 * time.Second},
	}
}

func TestExternalGoPlugin(t *testing.T) {
	reg := fixtureRegistration(t, buildFixture(t))
	t.Run("contract", func(t *testing.T) {
		contracttest.Run(t, contracttest.SuiteConfig{
			New: func(t *testing.T, scenario contracttest.Scenario) executor.Executor {
				return buildExecutor(t, reg, scenarioConfig(string(scenario)))
			},
			Configure: configureContract,
		})
	})
	t.Run("registration", func(t *testing.T) {
		contracttest.RunRegistration(t, contracttest.RegistrationSuiteConfig{
			Registration:        func(*testing.T) registry.Registration { return reg },
			ValidConfig:         scenarioConfig("credential_redaction"),
			OfflineCheckRequest: readinessFixture("happy_path"),
			VersionFixtures: map[registry.CompatibilityStatus]func(*testing.T) registry.CheckRequest{
				registry.CompatibilityUnknown:      readinessFixture("unknown_version"),
				registry.CompatibilityIncompatible: readinessFixture("incompatible_version"),
				registry.CompatibilityProbeFailed:  readinessFixture("failed_probe"),
			},
		})
	})
	t.Run("faults", func(t *testing.T) { testFaults(t, reg) })
	t.Run("control_deadlines", func(t *testing.T) {
		const timeout = controlTimeout + 3*time.Second
		t.Run("check", func(t *testing.T) {
			t.Parallel()
			req := readinessFixture("slow_control")(t)
			req.Timeout = timeout
			if report := reg.Check(t.Context(), req); !report.OK {
				t.Fatalf("readiness failed with a caller timeout of %s: %+v", timeout, report)
			}
		})
		t.Run("preflight", func(t *testing.T) {
			t.Parallel()
			ex := buildExecutor(t, reg, scenarioConfig("slow_control"))
			req := executor.PreflightRequest{Workspace: t.TempDir(), Policy: executor.Policy{Timeout: timeout}}
			must(t, ex.Preflight(t.Context(), req))
		})
	})
	t.Run("readiness_auth_claim", func(t *testing.T) {
		req := readinessFixture("claims_live_auth")(t)
		req.Preflight = new(true)
		if report := reg.Check(t.Context(), req); !report.OK || report.LiveAuthVerified {
			t.Fatalf("unexpected readiness report: %+v", report)
		}
	})
}

func readinessFixture(scenario string) func(*testing.T) registry.CheckRequest {
	return func(t *testing.T) registry.CheckRequest {
		return registry.CheckRequest{Config: scenarioConfig(scenario), Workspace: t.TempDir(), Preflight: new(false)}
	}
}

func configureContract(t *testing.T, scenario contracttest.Scenario, req *executor.ExecuteRequest) contracttest.ScenarioHooks {
	t.Helper()
	if scenario == contracttest.Grandchild {
		marker := filepath.Join(req.Dirs.StepArtifactDir, "helper.pid")
		return contracttest.ScenarioHooks{
			WaitForGrandchild: func(ctx context.Context) error {
				return waitFor(ctx, func() bool {
					raw, err := os.ReadFile(marker)
					return err == nil && len(raw) != 0
				})
			},
			CheckGrandchildExited: func(t *testing.T) {
				if _, err := os.Stat(marker); err != nil {
					t.Fatalf("fixture helper never started: %v", err)
				}
				waitForLock(t, req.Dirs.StepArtifactDir, false)
			},
		}
	}
	return contracttest.ScenarioHooks{
		CheckDirectories: func(t *testing.T) {
			for _, dir := range []string{req.Dirs.InstanceConfigDir, req.Dirs.SessionDataDir} {
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != 1 {
					t.Fatalf("fixture did not use %s: %v", dir, err)
				}
			}
		},
	}
}

func waitFor(ctx context.Context, predicate func() bool) error {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !predicate() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	return nil
}

func waitForLock(t *testing.T, dir string, want bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := waitFor(ctx, func() bool {
		held, err := executor.ProbeStepProcessLock(dir)
		return err == nil && held == want
	}); err != nil {
		t.Fatalf("step lock did not become held=%v: %v", want, err)
	}
}

func testFaults(t *testing.T, reg registry.Registration) {
	t.Helper()
	for _, scenario := range []string{
		"duplicate_response", "wrong_id", "unsolicited_response", "batch", "oversized_execute", "oversized_event",
		"truncated", "malformed", "duplicate_key", "unknown_field", "artifact_escape", "artifact_symlink",
		"missing_report_members", "false_security", "bad_usage",
	} {
		t.Run(scenario, func(t *testing.T) {
			result, err := buildExecutor(t, reg, scenarioConfig(scenario)).Execute(t.Context(), fixtureRequest(t))
			requireFailureKind(t, result, err, executor.FailureProtocolError)
		})
	}
	for _, scenario := range []string{"startup_crash", "mid_crash"} {
		t.Run(scenario, func(t *testing.T) {
			ex := buildExecutor(t, reg, scenarioConfig(scenario))
			if scenario == "startup_crash" {
				setStartupFault(t, reg, scenario)
			}
			result, err := ex.Execute(t.Context(), fixtureRequest(t))
			requireFailureKind(t, result, err, executor.FailureExecutionError)
			if result.Observed.ExitCode != 42 && result.Observed.ExitCode != 24 {
				t.Fatalf("plugin exit code = %d", result.Observed.ExitCode)
			}
		})
	}
	t.Run("oversized_control", func(t *testing.T) {
		report := reg.ProbeVersion(t.Context(), scenarioConfig("oversized_control"))
		if report.ProbeOK || !strings.Contains(report.ProbeError, "size limit") {
			t.Fatalf("oversized control result was not rejected: %+v", report)
		}
	})
	t.Run("target_digest", func(t *testing.T) {
		report := reg.ProbeVersion(t.Context(), scenarioConfig("wrong_target_digest"))
		if report.ProbeOK || !strings.Contains(report.ProbeError, "SHA-256") {
			t.Fatalf("target CLI digest was not verified by the Host: %+v", report)
		}
	})
	t.Run("blocked_stdin", func(t *testing.T) {
		ex := buildExecutor(t, reg, reg.DefaultConfig())
		setStartupFault(t, reg, "blocked_stdin")
		req := fixtureRequest(t)
		req.Prompt = strings.Repeat("a", 1<<20)
		req.Policy.Timeout = 450 * time.Millisecond
		began := time.Now()
		result, err := ex.Execute(t.Context(), req)
		requireFailureKind(t, result, err, executor.FailureTimeout)
		if time.Since(began) > 3*time.Second || !result.Observed.TimedOut {
			t.Fatalf("blocked write delayed timeout: %+v", result.Observed)
		}
		waitForLock(t, req.Dirs.StepArtifactDir, false)
	})
	t.Run("flood_and_slow_callback", func(t *testing.T) {
		ex := buildExecutor(t, reg, scenarioConfig("event_flood"))
		req := fixtureRequest(t)
		release := make(chan struct{})
		defer close(release)
		req.OnEvent = func(executor.Event) { <-release }
		result, err := ex.Execute(t.Context(), req)
		if err != nil || !result.OK || result.Observed.EffectiveProgressCount != 6000 || result.Observed.DurationMs >= 123456 ||
			result.Observed.ReportedTargetExitCode == nil || *result.Observed.ReportedTargetExitCode != 0 {
			t.Fatalf("unexpected flood result: %+v, %v", result, err)
		}
	})
	t.Run("late_success", func(t *testing.T) {
		for _, reason := range []cepp.CancelReason{cepp.CancelTimeout, cepp.CancelIdleTimeout, cepp.CancelContext} {
			t.Run(string(reason), func(t *testing.T) { testLateSuccess(t, reg, reason) })
		}
	})
	t.Run("orphan_lock", func(t *testing.T) {
		req := fixtureRequest(t)
		result, err := buildExecutor(t, reg, scenarioConfig("orphan_grandchild_crash")).Execute(t.Context(), req)
		requireFailureKind(t, result, err, executor.FailureExecutionError)
		marker := filepath.Join(req.Dirs.StepArtifactDir, "helper.pid")
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		var pid int
		err = waitFor(ctx, func() bool {
			raw, err := os.ReadFile(marker)
			if err == nil {
				pid, _ = strconv.Atoi(string(raw))
			}
			return pid > 0
		})
		must(t, err)
		defer syscall.Kill(pid, syscall.SIGKILL)
		waitForLock(t, req.Dirs.StepArtifactDir, true)
		must(t, syscall.Kill(pid, syscall.SIGKILL))
		waitForLock(t, req.Dirs.StepArtifactDir, false)
	})
	t.Run("launch_env_redaction", func(t *testing.T) {
		ex := buildExecutor(t, reg, scenarioConfig("credential_redaction"))
		req := fixtureRequest(t)
		const secret = "ordinary-named-fixture-value"
		req.Policy.Env = map[string]string{"ORDINARY": secret}
		result, err := ex.Execute(t.Context(), req)
		if err != nil || result.Output == nil || result.Output.Text != "[REDACTED]" || result.Observed.StderrTail != "[REDACTED]" {
			t.Fatalf("launch values were not redacted: %+v, %v", result, err)
		}
		raw, err := os.ReadFile(filepath.Join(req.Dirs.StepArtifactDir, "plugin.stderr.log"))
		if err != nil || string(raw) != "[REDACTED]\n" {
			t.Fatalf("stderr log = %q, %v", raw, err)
		}
		req = fixtureRequest(t)
		req.Policy.Env = map[string]string{"ORDINARY": secret}
		result, err = buildExecutor(t, reg, scenarioConfig("credential_key")).Execute(t.Context(), req)
		if err != nil || result.Output == nil || string(result.Output.Structured) != `{"[REDACTED]":"[REDACTED]"}` {
			t.Fatalf("structured key or value was not redacted: %+v, %v", result, err)
		}
	})
	t.Run("redacted_output_schema", func(t *testing.T) {
		const secret = "fixture-secret"
		for _, tc := range []struct {
			name, scenario, schema string
		}{
			{"enum_value", "credential_redaction", `{"type":"object","properties":{"notes":{"enum":["fixture-secret"]}},"required":["notes"]}`},
			{"required_key", "credential_key", `{"type":"object","required":["fixture-secret"]}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ex := buildExecutor(t, reg, scenarioConfig(tc.scenario))
				req := fixtureRequest(t)
				req.Policy.Env = map[string]string{"ORDINARY": secret}
				req.OutputSchema = json.RawMessage(tc.schema)
				result, err := ex.Execute(t.Context(), req)
				requireFailureKind(t, result, err, executor.FailureProtocolError)
				if result.Output != nil || !strings.Contains(err.Error(), "redacted") || strings.Contains(err.Error(), secret) {
					t.Fatalf("unexpected schema rejection: %+v, %v", result, err)
				}
			})
		}
	})
	t.Run("symlinked_step_directory", func(t *testing.T) {
		ex := buildExecutor(t, reg, reg.DefaultConfig())
		req := fixtureRequest(t)
		target := filepath.Join(t.TempDir(), "target")
		must(t, os.Mkdir(target, 0o700))
		must(t, os.Remove(req.Dirs.StepArtifactDir))
		must(t, os.Symlink(target, req.Dirs.StepArtifactDir))
		for _, suffix := range []string{"", "/."} {
			aliased := req
			aliased.Dirs.StepArtifactDir += suffix
			result, err := ex.Execute(t.Context(), aliased)
			requireFailureKind(t, result, err, executor.FailureEnvError)
		}
		if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
			t.Fatalf("unexpected files in symlink target: %v, %v", entries, err)
		}
	})
	t.Run("symlinked_stderr_log", func(t *testing.T) {
		ex := buildExecutor(t, reg, reg.DefaultConfig())
		req := fixtureRequest(t)
		target := filepath.Join(t.TempDir(), "outside.log")
		must(t, os.Symlink(target, filepath.Join(req.Dirs.StepArtifactDir, "plugin.stderr.log")))
		result, err := ex.Execute(t.Context(), req)
		requireFailureKind(t, result, err, executor.FailureEnvError)
		assertMissing(t, target)
		assertMissing(t, filepath.Join(req.Dirs.StepArtifactDir, "target.log"))
	})
}

func setStartupFault(t *testing.T, reg registry.Registration, fault string) {
	t.Helper()
	path := filepath.Join(filepath.Dir(reg.Plugin.EntryPath), ".fault")
	must(t, os.WriteFile(path, []byte(fault), 0o600))
	t.Cleanup(func() { _ = os.Remove(path) })
}

func requireFailureKind(t *testing.T, result executor.ExecuteResult, err error, want executor.FailureKind) {
	t.Helper()
	var failure *executor.ExecutionError
	if !errors.As(err, &failure) || result.OK || result.FailureKind != want || failure.Kind != want || failure.Outcome != result.Outcome {
		t.Fatalf("failure = %+v, %v, want %s", result, err, want)
	}
}

func testLateSuccess(t *testing.T, reg registry.Registration, reason cepp.CancelReason) {
	t.Helper()
	req := fixtureRequest(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scenario, want := "late_success", executor.FailureTimeout
	switch reason {
	case cepp.CancelTimeout:
		req.Policy.Timeout = 600 * time.Millisecond
	case cepp.CancelIdleTimeout:
		scenario, want = "late_idle_success", executor.FailureIdleTimeout
		req.Policy.IdleTimeout = 600 * time.Millisecond
	case cepp.CancelContext:
		want = executor.FailureCanceled
		req.OnEvent = func(e executor.Event) {
			if e.Kind == executor.EventProgress {
				cancel()
			}
		}
	}
	result, err := buildExecutor(t, reg, scenarioConfig(scenario)).Execute(ctx, req)
	requireFailureKind(t, result, err, want)
	raw, err := os.ReadFile(filepath.Join(req.Dirs.StepArtifactDir, "cancel.reason"))
	if err != nil || string(raw) != string(reason) || result.Output != nil {
		t.Fatalf("cancel was not delivered or late output survived: %q, %+v, %v", raw, result, err)
	}
}

func TestPythonPlugin(t *testing.T) {
	reg := fixtureRegistration(t, "testdata/pyplugin/plugin.py")
	if report := reg.ProbeVersion(t.Context(), reg.DefaultConfig()); !report.ProbeOK || report.Status != registry.CompatibilityVerified {
		t.Fatalf("Python probe = %+v", report)
	}
	ex := buildExecutor(t, reg, reg.DefaultConfig())
	req := fixtureRequest(t)
	events := make(chan executor.Event, 1)
	req.OnEvent = func(e executor.Event) { events <- e }
	result, err := ex.Execute(t.Context(), req)
	if err != nil || !result.OK || result.Output == nil || result.Output.Text != "completed in Python" || result.Observed.EffectiveProgressCount != 1 {
		t.Fatalf("Python execution = %+v, %v", result, err)
	}
	select {
	case event := <-events:
		if event.Message != "python fixture progress" {
			t.Fatalf("Python event = %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("missing Python progress event")
	}
	ex = buildExecutor(t, reg, json.RawMessage(`{"wait_for_cancel":true}`))
	req = fixtureRequest(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req.OnEvent = func(executor.Event) { cancel() }
	result, err = ex.Execute(ctx, req)
	requireFailureKind(t, result, err, executor.FailureCanceled)
	raw, err := os.ReadFile(filepath.Join(req.Dirs.StepArtifactDir, "python.cancel"))
	if err != nil || string(raw) != "canceled" {
		t.Fatalf("Python cancellation marker = %q, %v", raw, err)
	}
}
