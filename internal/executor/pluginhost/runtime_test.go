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
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/executor/contracttest"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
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
	manifest.SchemaVersion, manifest.Entry = manifestVersion, entry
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
		must(t, hostfs.Mkdir(dir, 0o700))
	}
	return executor.ExecuteRequest{
		StepID: "step-001", Workspace: t.TempDir(), Prompt: "fixture", Dirs: dirs, Policy: executor.Policy{Timeout: 5 * time.Second},
	}
}

func TestExternalGoPlugin(t *testing.T) {
	reg := fixtureRegistration(t, buildFixture(t))
	t.Run("environment", func(t *testing.T) {
		contracttest.RunEnvironment(t, acceptance.Request{Registration: reg, Workspace: t.TempDir(),
			IncompatibleConfig: scenarioConfig("incompatible_isolation")})
	})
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
		if report := reg.Check(t.Context(), req); report.OK || report.LiveAuthVerified {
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
			for dir, want := range map[string]int{req.Dirs.InstanceConfigDir: 0, req.Dirs.SessionDataDir: 1} {
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != want {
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
			var failure *executor.ExecutionError
			if !errors.As(err, &failure) || failure.ReplaySafe {
				t.Fatal("post-launch protocol failure is not evidence of replay safety")
			}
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
		if runtime.GOOS == "windows" {
			// Closing the Job Object must release even a detached helper.
			waitForLock(t, req.Dirs.StepArtifactDir, false)
			return
		}
		child, err := os.FindProcess(pid)
		must(t, err)
		defer child.Release()
		defer child.Kill()
		waitForLock(t, req.Dirs.StepArtifactDir, true)
		must(t, child.Kill())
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
	t.Run("environment", func(t *testing.T) {
		contracttest.RunEnvironment(t, acceptance.Request{Registration: reg, Workspace: t.TempDir()})
	})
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

func TestHostLocalReadinessAndPreparation(t *testing.T) {
	meta := hostFixtureMetadata()
	meta.AuthContract = cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthIsolatedLogin},
		IsolatedLoginCommand: "fixture login --home {{auth_home}}", SupportsNativeAuthRefresh: true}
	t.Setenv("HOME", t.TempDir())
	home := filepath.Join(os.Getenv("HOME"), ".csm", "auth", meta.Name)
	loginAuth := cepp.AuthSelector{Mode: cepp.AuthIsolatedLogin, AuthHome: home}
	prereq := hostFixturePrerequisites(cepp.AuthIsolatedLogin, true)
	prereq.AuthHomeReady = true
	must(t, os.MkdirAll(home, 0o700))
	target, digest, err := targetIdentity(t.Context(), "/bin/sh")
	must(t, err)
	check := cepp.CheckReadinessResult{OK: true, AuthPrerequisites: prereq, Checks: []cepp.ReadinessCheck{
		{Name: "fixture", Message: "local only", OK: true},
	}, CLIVersion: &cepp.ProbeVersionResult{ProbeOK: true, BinaryPath: target, BinarySHA256: digest, Normalized: "1.0.0", Raw: "fixture 1.0.0"}}
	config := json.RawMessage(`{}`)
	reg, store := installHostFixture(t, meta,
		hostFixtureReply(t, cepp.MethodInspectLocal, cepp.InspectLocalResult{AuthPrerequisites: prereq, EffectiveConfig: config}, "")+
			hostFixtureReply(t, cepp.MethodPrepareRun, cepp.PrepareRunResult{Config: config, Auth: loginAuth}, "")+
			hostFixtureReply(t, cepp.MethodCheckReadiness, check, "case \"$request\" in *'\"preflight\":false'*) ;; *) exit 19;; esac\n"))
	run, err := reg.PrepareRun(t.Context(), registry.RunConfig{Config: config})
	must(t, err)
	if run.Auth != registry.AuthSelector(loginAuth) || run.Auth.AllowNativeAuthRefresh {
		t.Fatalf("unexpected prepared auth: %+v", run.Auth)
	}
	inspect := reg.InspectLocal(config, registry.AuthSelector{})
	if !inspect.AuthPrerequisites.IsolationCompatible || !inspect.AuthPrerequisites.AuthHomeReady ||
		!inspect.AuthPrerequisites.LocalPrerequisitesMet || inspect.AuthPrerequisites.LiveAuthVerified {
		t.Fatalf("unexpected local auth prerequisites: %+v", inspect.AuthPrerequisites)
	}
	report := reg.Check(t.Context(), registry.CheckRequest{Config: config, Preflight: new(true)})
	if !report.OK || report.AuthVerification.Level != registry.AuthVerifyLocalOnly || report.LiveAuthVerified || report.VerificationStatus.Status != "missing" {
		t.Fatalf("unexpected readiness report: %+v", report)
	}
	binding, err := NewVerificationBinding(*reg.Plugin, *report.CLIVersion, config, run.Auth)
	must(t, err)
	gates := make([]registry.GateResult, 8)
	for i := range gates {
		gates[i] = registry.GateResult{ID: fmt.Sprintf("G%d", i+1), Status: registry.GatePassed}
	}
	must(t, store.SaveVerification(t.Context(), reg.Name, VerificationRecord{
		VerificationBinding: binding, Mode: registry.VerificationLive, Gates: gates,
		Summary: registry.SummarizeVerification(registry.VerificationLive, gates, true),
	}))
	bound := reg.Check(t.Context(), registry.CheckRequest{Config: config})
	if !bound.OK || bound.LiveAuthVerified || bound.VerificationStatus.Status != "valid" || !bound.VerificationStatus.LiveAuthVerified {
		t.Fatalf("readiness confused a stored record with a fresh live probe: %+v", bound)
	}
	stale := reg.Check(t.Context(), registry.CheckRequest{Config: json.RawMessage(`{"changed":true}`)})
	if stale.VerificationStatus.Status != "stale" || stale.VerificationStatus.OK {
		t.Fatalf("changed config reused saved verification: %+v", stale)
	}
	loginAuth.AllowNativeAuthRefresh = true
	reg, _ = installHostFixture(t, meta, hostFixtureReply(t, cepp.MethodPrepareRun, cepp.PrepareRunResult{Config: config, Auth: loginAuth}, ""))
	if _, err := reg.PrepareRun(t.Context(), registry.RunConfig{Config: config}); err == nil {
		t.Fatal("run preparation accepted adapter-authorized native auth refresh")
	}
}

func TestHostMissingAuthFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	auth := registry.AuthSelector{Mode: registry.AuthFile, AuthSource: filepath.Join(home, "credentials.json")}
	meta := hostFixtureMetadata()
	meta.AuthContract = cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthFile},
		DefaultMode: cepp.AuthFile, DefaultAuthFileHint: "~/credentials.json"}
	prereq := hostFixturePrerequisites(cepp.AuthFile, true)
	prereq.AuthFilePresent = true
	target, digest, err := targetIdentity(t.Context(), "/bin/sh")
	must(t, err)
	config := meta.DefaultConfig
	binary := cepp.BinaryInfo{Available: true, ResolvedPath: target, Source: "fixture"}
	check := cepp.CheckReadinessResult{OK: true, AuthPrerequisites: prereq, Checks: []cepp.ReadinessCheck{
		{Name: "binary", OK: true, Message: "target present"},
	}, CLIVersion: &cepp.ProbeVersionResult{ProbeOK: true, BinaryPath: target, BinarySHA256: digest, Normalized: "1.0.0", Raw: "fixture 1.0.0"}}
	inspectMarker := filepath.Join(t.TempDir(), "inspected")
	reg, _ := installHostFixture(t, meta,
		hostFixtureReply(t, cepp.MethodInspectLocal, cepp.InspectLocalResult{Binary: binary, AuthPrerequisites: prereq, EffectiveConfig: config},
			"printf '%s' inspected > "+shellQuote(inspectMarker)+"\n")+
			hostFixtureReply(t, cepp.MethodCheckReadiness, check, "")+
			hostFixtureReply(t, cepp.MethodPrepareRun, cepp.PrepareRunResult{Config: config, Auth: cepp.AuthSelector(auth), DefaultIdleTimeoutMs: 1000}, ""))

	assertMissing(t, auth.AuthSource)
	assertMissingPrerequisites := func(p registry.AuthPrerequisites) {
		t.Helper()
		if p.ResolvedMode != registry.AuthFile || p.AuthFilePath != auth.AuthSource || !p.IsolationCompatible ||
			p.AuthFilePresent || p.LocalPrerequisitesMet || p.LiveAuthVerified {
			t.Fatalf("unexpected missing auth file prerequisites: %+v", p)
		}
	}
	inspect := reg.InspectLocal(config, registry.AuthSelector{})
	assertMissingPrerequisites(inspect.AuthPrerequisites)
	if inspect.Binary != registry.BinaryInfo(binary) || string(inspect.EffectiveConfig) != string(config) {
		t.Fatalf("inspection lost binary or config evidence: %+v", inspect)
	}
	must(t, os.Remove(inspectMarker))

	checkReq := registry.CheckRequest{Config: config}
	report := reg.Check(t.Context(), checkReq)
	assertMissingPrerequisites(report.AuthPrerequisites)
	if report.OK || report.LiveAuthVerified || report.CLIVersion == nil || report.CLIVersion.Status != registry.CompatibilityVerified ||
		report.CLIVersion.BinaryPath != target || report.TargetBinarySHA256 != digest {
		t.Fatalf("readiness lost CLI version evidence or accepted missing credentials: %+v", report)
	}
	wantChecks := map[string]bool{"auth_prerequisites": false, "binary": true, "cli_version": true}
	for _, check := range report.Checks {
		if want, ok := wantChecks[check.Name]; !ok || check.OK != want || check.Skipped {
			t.Fatalf("unexpected readiness check: %+v", check)
		}
		delete(wantChecks, check.Name)
	}
	if len(wantChecks) != 0 {
		t.Fatalf("missing readiness checks: %v", wantChecks)
	}
	runReq := registry.RunConfig{Config: config}
	run, err := reg.PrepareRun(t.Context(), runReq)
	must(t, err)
	if run.Auth != auth || string(run.Config) != string(config) || run.DefaultIdleTimeout != time.Second {
		t.Fatalf("unexpected prepared run: %+v", run)
	}

	const unsafeAuthFile = "cannot safely read the selected authentication file"
	ex := buildExecutor(t, reg, config)
	req := fixtureRequest(t)
	must(t, os.Remove(req.Dirs.StepArtifactDir))
	var failure *executor.ExecutionError
	err = ex.Preflight(t.Context(), executor.PreflightRequest{Workspace: req.Workspace, Policy: req.Policy})
	if !errors.As(err, &failure) || failure.Kind != executor.FailureEnvError || failure.Message != unsafeAuthFile {
		t.Fatalf("preflight did not reject the missing auth file before launch: %v", err)
	}
	result, err := ex.Execute(t.Context(), req)
	requireFailureKind(t, result, err, executor.FailureEnvError)
	if result.FailureMessage != unsafeAuthFile || result.Observed.ExitCode != -1 || result.Observed.Artifacts != (executor.Artifacts{}) {
		t.Fatalf("execution did not reject the missing auth file before launch: %+v", result)
	}
	assertMissing(t, req.Dirs.StepArtifactDir)
	assertMissing(t, inspectMarker)

	credential := filepath.Join(t.TempDir(), "target.json")
	must(t, os.WriteFile(credential, []byte(`{"token":"fixture-secret"}`), 0o600))
	for _, test := range []struct {
		name   string
		create func() error
	}{
		{"dangling symlink", func() error { return os.Symlink(credential+".absent", auth.AuthSource) }},
		{"hardlink", func() error { return os.Link(credential, auth.AuthSource) }},
		{"malformed file", func() error { return os.WriteFile(auth.AuthSource, []byte(`{"token":`), 0o600) }},
		{"oversized file", func() error { return os.WriteFile(auth.AuthSource, make([]byte, 1<<20), 0o600) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			must(t, test.create())
			t.Cleanup(func() { must(t, os.Remove(auth.AuthSource)) })
			if got := reg.InspectLocal(config, registry.AuthSelector{}); got.Binary.Available || got.EffectiveConfig != nil || got.AuthPrerequisites.LocalPrerequisitesMet {
				t.Fatalf("inspection accepted unsafe auth file: %+v", got)
			}
			if got := reg.Check(t.Context(), checkReq); got.OK || got.CLIVersion != nil || len(got.Checks) != 1 || got.Checks[0].Message != unsafeAuthFile {
				t.Fatalf("readiness accepted unsafe auth file: %+v", got)
			}
			_, err := reg.PrepareRun(t.Context(), runReq)
			var failure *executor.ExecutionError
			if !errors.As(err, &failure) || failure.Kind != executor.FailureEnvError || failure.Message != unsafeAuthFile {
				t.Fatalf("preparation accepted unsafe auth file: %v", err)
			}
			assertMissing(t, inspectMarker)
		})
	}
}

func TestHostExecutionIsolationAndRedaction(t *testing.T) {
	req := fixtureRequest(t)
	req.Session = executor.SessionRef{Action: executor.SessionActionNew, EnvID: "env-001"}
	authFile := filepath.Join(t.TempDir(), "home-auth.json")
	must(t, os.WriteFile(authFile, []byte(`{"token":"file-test-secret"}`), 0o600))
	t.Setenv("FIXTURE_MCP_TOKEN", "mcp-test-secret")
	meta := hostFixtureMetadata()
	meta.Capabilities.SystemInstruction, meta.Capabilities.ManagedMCP = true, true
	meta.AuthContract = cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthFile}}
	config := json.RawMessage(`{}`)
	prereq := hostFixturePrerequisites(cepp.AuthFile, true)
	prereq.AuthFilePresent = true
	controls := hostFixtureReply(t, cepp.MethodInspectLocal, cepp.InspectLocalResult{AuthPrerequisites: prereq, EffectiveConfig: config}, "")
	instructions := filepath.Join(req.Dirs.InstanceConfigDir, "instructions.md")
	must(t, os.WriteFile(instructions, []byte("host instruction"), 0o600))
	mcp := []byte(`{"schema_version":1,"servers":{"fixture":{"transport":"stdio","command":"fixture","env_vars":["FIXTURE_MCP_TOKEN"]}}}`)
	mcpFile := filepath.Join(req.Dirs.InstanceConfigDir, "mcp.json")
	must(t, os.WriteFile(mcpFile, mcp, 0o600))
	req.SystemInstruction = "host instruction"
	req.Resources = executor.ManagedResources{
		InstructionsFile: instructions, InstructionsDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(req.SystemInstruction))),
		MCPEnabled: true, MCPServerNames: []string{"fixture"}, MCPFile: mcpFile, MCPDigest: fmt.Sprintf("%x", sha256.Sum256(mcp)),
	}
	reply := cepp.ExecuteRunResult{
		OK: new(true), ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeCompleted, FailureKind: cepp.FailureNone},
		Output: &cepp.AgentOutput{Text: "file-test-secret mcp-test-secret " + req.Dirs.SessionDataDir},
		Reported: &cepp.ExecutionReport{
			StderrTail:       "file-test-secret",
			Session:          &cepp.SessionRef{SessionID: "fixture-session", EnvID: "env-from-adapter", Action: cepp.SessionNew},
			SecurityBoundary: cepp.SecurityBoundary{Notes: []string{"mcp-test-secret"}},
		},
	}
	guard := "case \"$request\" in *'\"FIXTURE_MCP_TOKEN\":\"mcp-test-secret\"'*) ;; *) exit 19;; esac\n"
	build := func(t *testing.T, reg registry.Registration, source string) executor.Executor {
		t.Helper()
		ex, err := reg.Build(config, registry.BuildOptions{Auth: registry.AuthSelector{Mode: registry.AuthFile, AuthSource: source}})
		must(t, err)
		return ex
	}
	reg, _ := installHostFixture(t, meta, controls+hostFixtureReply(t, cepp.MethodExecuteRun, reply, guard))
	t.Run("managed files and credentials", func(t *testing.T) {
		result, err := build(t, reg, authFile).Execute(t.Context(), req)
		must(t, err)
		if !result.OK || result.Output.Text != "[REDACTED] [REDACTED] [REDACTED]" ||
			result.Observed.StderrTail != "[REDACTED]" || result.Observed.Session.EnvID != req.Session.EnvID ||
			!strings.Contains(strings.Join(result.Observed.SecurityBoundary.Notes, " "), "excluded from artifact exports") {
			t.Fatalf("unexpected isolated execution: %+v", result)
		}
		if entries, err := os.ReadDir(req.Dirs.SessionDataDir); err != nil || len(entries) != 0 {
			t.Fatalf("host copied a credential into session data: %+v, %v", entries, err)
		}
	})

	nextStep := func(t *testing.T) executor.ExecuteRequest {
		change := req
		change.Dirs.StepArtifactDir = filepath.Join(t.TempDir(), "step")
		return change
	}
	assertPrelaunch := func(t *testing.T, ex executor.Executor, request executor.ExecuteRequest) {
		t.Helper()
		result, err := ex.Execute(t.Context(), request)
		requireFailureKind(t, result, err, executor.FailureEnvError)
		if result.Observed.ExitCode != -1 || result.Observed.Artifacts != (executor.Artifacts{}) {
			t.Fatalf("pre-launch rejection reported execution artifacts: %+v", result)
		}
		assertMissing(t, request.Dirs.StepArtifactDir)
	}
	t.Run("unsafe auth file", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "linked")
		must(t, os.Symlink(authFile, link))
		assertPrelaunch(t, build(t, reg, link), nextStep(t))
		hardlink := filepath.Join(t.TempDir(), "hardlink")
		must(t, os.Link(authFile, hardlink))
		assertPrelaunch(t, build(t, reg, hardlink), nextStep(t))
		must(t, os.Remove(hardlink))
		assertPrelaunch(t, build(t, reg, filepath.Join(t.TempDir(), "absent")), nextStep(t))
	})
	t.Run("incompatible auth isolation", func(t *testing.T) {
		prereq := hostFixturePrerequisites(cepp.AuthFile, false)
		incompatible, _ := installHostFixture(t, meta, hostFixtureReply(t, cepp.MethodInspectLocal,
			cepp.InspectLocalResult{AuthPrerequisites: prereq, EffectiveConfig: config}, ""))
		source := registry.AuthSelector{Mode: registry.AuthFile, AuthSource: authFile}
		if got := incompatible.InspectLocal(config, source).AuthPrerequisites; got.LocalPrerequisitesMet || got.IsolationCompatible {
			t.Fatalf("accepted incompatible isolation: %+v", got)
		}
		assertPrelaunch(t, build(t, incompatible, authFile), nextStep(t))
	})
	t.Run("reserved MCP environment and snapshot digest", func(t *testing.T) {
		invalid := nextStep(t)
		ex := build(t, reg, authFile)
		invalid.Resources.MCPDigest = strings.Repeat("0", 64)
		assertPrelaunch(t, ex, invalid)
		reserved := []byte(strings.ReplaceAll(string(mcp), "FIXTURE_MCP_TOKEN", "HOME"))
		must(t, os.WriteFile(mcpFile, reserved, 0o600))
		t.Cleanup(func() { must(t, os.WriteFile(mcpFile, mcp, 0o600)) })
		invalid.Resources.MCPDigest = fmt.Sprintf("%x", sha256.Sum256(reserved))
		assertPrelaunch(t, ex, invalid)
	})
	t.Run("snapshot mutation", func(t *testing.T) {
		reg, _ := installHostFixture(t, meta, controls+hostFixtureReply(t, cepp.MethodExecuteRun, reply,
			guard+"printf '%s' modified > "+shellQuote(instructions)+"\n"))
		result, err := build(t, reg, authFile).Execute(t.Context(), nextStep(t))
		requireFailureKind(t, result, err, executor.FailureProtocolError)
		if result.Output != nil || !strings.Contains(err.Error(), "immutable executor configuration") {
			t.Fatalf("snapshot mutation was not rejected: %+v, %v", result, err)
		}
	})
}

func TestProxyLaunchEnvRedactsOnlyUnsafeValues(t *testing.T) {
	const dirty = "https://fixture-user:fixture-password@proxy.example:7897"
	const badScheme = "gopher://proxy.example:7897"
	t.Setenv("HTTP_PROXY", "http://ambient.invalid:80")
	t.Setenv("NO_PROXY", "ambient.invalid")
	req := fixtureRequest(t)
	req.Policy.RequireNetworkIsolation = true
	req.Policy.Env = map[string]string{
		"HTTP_PROXY": "http://proxy.example:7897", "http_proxy": "http://proxy.example:7897",
		"HTTPS_PROXY": "https://proxy.example", "https_proxy": dirty,
		"ALL_PROXY": "socks5h://[::1]:1080", "all_proxy": badScheme,
		"NO_PROXY": "localhost", "no_proxy": "127.0.0.1",
	}
	guard := `test -z "${HTTP_PROXY+x}${NO_PROXY+x}" || exit 20
case "$request" in *'"launch_env":{'*) ;; *) exit 21;; esac
case "$request" in *'"require_network_isolation":true'*) ;; *) exit 22;; esac
case "$request" in *'"network_access":false'*) ;; *) exit 23;; esac
`
	for name, value := range req.Policy.Env {
		guard += "case \"$request\" in *" + shellQuote(strconv.Quote(name)+":"+strconv.Quote(value)) + "*) ;; *) exit 24;; esac\n"
	}
	output := "localhost 127.0.0.1 http://proxy.example:7897 " + dirty + " " + badScheme
	const want = "localhost 127.0.0.1 http://proxy.example:7897 [REDACTED] [REDACTED]"
	guard += "printf '%s' " + shellQuote(output) + " >&2\n"
	meta := hostFixtureMetadata()
	meta.Capabilities.NetworkIsolation = true
	controls := hostFixtureReply(t, cepp.MethodInspectLocal, cepp.InspectLocalResult{
		AuthPrerequisites: hostFixturePrerequisites(cepp.AuthNone, true), EffectiveConfig: meta.DefaultConfig,
	}, "")
	reply := cepp.ExecuteRunResult{
		OK: new(true), ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeCompleted, FailureKind: cepp.FailureNone},
		Output: &cepp.AgentOutput{Text: output}, Reported: &cepp.ExecutionReport{
			StderrTail: output, SecurityBoundary: cepp.SecurityBoundary{NetworkIsolated: true},
		},
	}
	reg, _ := installHostFixture(t, meta, controls+hostFixtureReply(t, cepp.MethodExecuteRun, reply, guard))
	result, err := buildExecutor(t, reg, meta.DefaultConfig).Execute(t.Context(), req)
	must(t, err)
	if !result.OK || !result.Observed.SecurityBoundary.NetworkIsolated || result.Output == nil || result.Output.Text != want || result.Observed.StderrTail != want {
		t.Fatalf("proxy redaction or execution policy changed: %+v", result)
	}
	stderr, err := os.ReadFile(result.Observed.Artifacts.StderrLog)
	must(t, err)
	if string(stderr) != want {
		t.Fatalf("plugin stderr redaction did not preserve safe proxy values")
	}

	reply.Reported.SecurityBoundary.NetworkIsolated = false
	reg, _ = installHostFixture(t, meta, controls+hostFixtureReply(t, cepp.MethodExecuteRun, reply, guard))
	req.Dirs.StepArtifactDir = fixtureRequest(t).Dirs.StepArtifactDir
	result, err = buildExecutor(t, reg, meta.DefaultConfig).Execute(t.Context(), req)
	requireFailureKind(t, result, err, executor.FailureProtocolError)
	if !strings.Contains(err.Error(), "security boundary inconsistent with execution policy") {
		t.Fatalf("expected enforced network isolation, got %v", err)
	}
}

func TestHostVerifyFixturesConfinement(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	must(t, os.Mkdir(home, 0o700))
	effects := filepath.Join(home, "effects")
	must(t, os.Mkdir(effects, 0o700))
	symlink := filepath.Join(home, "link")
	must(t, os.Symlink(t.TempDir(), symlink))
	params := cepp.VerifyFixturesParams{SyntheticHome: home, SideEffectDir: effects, CanaryToken: "canary", Mode: "offline"}
	for _, test := range []struct {
		path string
		ok   bool
	}{
		{".fixture/config", true},
		{filepath.Join(home, ".fixture", "config"), true},
		{filepath.Join(home, "link", "file"), false},
		{filepath.Join(filepath.Dir(home), "outside"), false},
		{"../outside", false},
		{effects, false},
		{home, false},
	} {
		reg, _ := installHostFixture(t, hostFixtureMetadata(), hostFixtureReply(t, cepp.MethodVerifyFixtures, cepp.VerifyFixturesResult{
			CanaryFiles:      []cepp.CanaryFileSpec{{Path: test.path, Content: "canary"}},
			SideEffectProbes: []cepp.SideEffectProbeSpec{{Path: ".fixture/hook", Content: "fixture"}},
			NativeToolPrompt: "Update the scratch file.",
		}, ""))
		got, err := reg.VerifyFixtures(t.Context(), params)
		if (err == nil) != test.ok {
			t.Errorf("fixture path %q accepted=%t, want %t: %v", test.path, err == nil, test.ok, err)
		}
		if test.ok && (len(got.CanaryFiles) != 1 || got.CanaryFiles[0].Path != filepath.Join(home, ".fixture", "config")) {
			t.Errorf("canary path did not resolve within the fixture home: %+v", got.CanaryFiles)
		}
	}
}

func hostFixtureMetadata() cepp.PluginMetadata {
	meta := metadata("host-fixture", "1.0.0")
	meta.Simulated = false
	meta.DefaultConfig = json.RawMessage(`{}`)
	meta.EnvironmentContract = cepp.EnvironmentContract{
		StandardProfile: cepp.StandardEnvironmentProfile, Mechanism: cepp.IsolationHomeOverride,
		PreservesNativeTools: true, ProtectedHostPaths: []string{"~/.fixture"}, ConfigRedirectEnvVars: []string{"FIXTURE_HOME"},
	}
	return meta
}

func hostFixturePrerequisites(mode cepp.AuthMode, compatible bool) cepp.AuthPrerequisites {
	return cepp.AuthPrerequisites{
		ResolvedMode: mode, SupportedModes: []cepp.AuthMode{mode}, IsolationCompatible: compatible, LocalPrerequisitesMet: true,
	}
}

func hostFixtureReply(t *testing.T, method cepp.Method, result any, before string) string {
	t.Helper()
	reply, err := cepp.EncodeResultFor(1, method, result)
	must(t, err)
	return "*" + string(method) + "*)\n" + before + "printf %s " + shellQuote(string(reply)) + "\n;;\n"
}

func installHostFixture(t *testing.T, meta cepp.PluginMetadata, cases string) (registry.Registration, *Store) {
	t.Helper()
	pkg := filepath.Join(t.TempDir(), "host-package")
	script := "IFS= read -r request\ncase \"$request\" in\n" +
		hostFixtureReply(t, cepp.MethodHandshake, meta, "") +
		hostFixtureReply(t, cepp.MethodValidateConfig, cepp.ValidateConfigResult{Config: meta.DefaultConfig}, "") +
		cases + "*) exit 13;;\nesac\n"
	writePackage(t, pkg, meta, script)
	store := newTestStore(t)
	record, err := store.Install(t.Context(), pkg)
	must(t, err)
	return store.Registration(record), store
}
