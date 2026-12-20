package fake

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/contracttest"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

func TestFakeWorker(t *testing.T) {
	delimiter := slices.Index(os.Args, "--")
	if delimiter == -1 {
		return
	}
	code, handled := MaybeRunWorker(os.Args[delimiter+1:], os.Stdin, os.Stdout, os.Stderr)
	if !handled {
		t.Fatal("test binary was started without a fake worker command")
	}
	os.Exit(code)
}

func TestFakeExecutorContract(t *testing.T) {
	defaultCaps := New(Config{}).Capabilities()
	if defaultCaps.NativeSandbox || defaultCaps.NetworkIsolation {
		t.Fatalf("default Fake Executor claimed OS security enforcement: %+v", defaultCaps)
	}
	if !defaultCaps.PausedLimit {
		t.Fatal("default Fake Executor must advertise its scripted usage-limit pause")
	}
	osBoundaryProfile := defaultCaps
	osBoundaryProfile.NativeSandbox = true
	osBoundaryProfile.NetworkIsolation = true
	noSessionProfile := defaultCaps
	noSessionProfile.SessionResume = false
	noSessionProfile.InterruptedTurnRecovery = false
	noPauseProfile := defaultCaps
	noPauseProfile.PausedLimit = false
	noSchemaProfile := defaultCaps
	noSchemaProfile.OutputSchema = false
	profiles := []struct {
		name string
		caps *executor.Capabilities
	}{
		{name: "default"},
		{name: "emulated_os_boundary", caps: &osBoundaryProfile},
		{name: "unsupported_sessions", caps: &noSessionProfile},
		{name: "unsupported_limit_pause", caps: &noPauseProfile},
		{name: "unsupported_output_schema", caps: &noSchemaProfile},
	}
	for _, profile := range profiles {
		t.Run(profile.name, func(t *testing.T) {
			t.Parallel()
			contracttest.Run(t, contracttest.SuiteConfig{
				New: func(t *testing.T, scenario contracttest.Scenario) executor.Executor {
					if profile.caps != nil && !profile.caps.PausedLimit && scenario == contracttest.PausedLimit {
						t.Fatal("contract requested a usage-limit pause without the capability")
					}
					cfg := helperConfig(t, string(scenario))
					if scenario == contracttest.MissingBinary {
						cfg.Binary = filepath.Join(t.TempDir(), "no-fake-worker")
						cfg.Scenario = ScenarioHappyPath
					}
					ex := New(cfg)
					ex.capabilityProfile = profile.caps
					return ex
				},
				Configure: configureContractFixture,
			})
		})
	}
}

func helperConfig(t *testing.T, scenario string) Config {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		Binary:   binary,
		Args:     []string{"-test.run=^TestFakeWorker$", "--", WorkerCommand},
		Scenario: scenario,
	}
}

func configureContractFixture(t *testing.T, scenario contracttest.Scenario, req *executor.ExecuteRequest) contracttest.ScenarioHooks {
	t.Helper()
	if req.Policy.Env == nil {
		req.Policy.Env = make(map[string]string)
	}
	// Keep the fixture independent of real credentials and short inherited
	// values that may occur by coincidence in the session digest.
	inherited := make(map[string]string)
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		if ok && name != "" {
			inherited[name] = ""
		}
	}
	for _, name := range executor.NonSensitiveEnvNames(inherited) {
		delete(inherited, name)
	}
	for name := range inherited {
		if _, supplied := req.Policy.Env[name]; !supplied {
			req.Policy.Env[name] = ""
		}
	}
	req.Policy.Env["GORACE"] = "atexit_sleep_ms=0"
	if token := req.Policy.Env[contracttest.CredentialEnv]; token != "" {
		req.Policy.Env[echoTokenEnv] = token
	}
	var hooks contracttest.ScenarioHooks
	switch scenario {
	case contracttest.HappyPath:
		dirs := req.Dirs
		hooks.CheckDirectories = func(t *testing.T) {
			t.Helper()
			if entries, err := os.ReadDir(dirs.InstanceConfigDir); err != nil || len(entries) != 0 {
				t.Fatalf("fake worker changed immutable configuration: %v, %v", entries, err)
			}
			sessions, err := os.ReadDir(dirs.SessionDataDir)
			if err != nil || len(sessions) != 1 || !strings.HasSuffix(sessions[0].Name(), ".json") {
				t.Fatalf("expected one session file in the session directory: %v %v", sessions, err)
			}
			requirePrivateFile(t, filepath.Join(dirs.SessionDataDir, sessions[0].Name()))
			files, err := os.ReadDir(dirs.StepArtifactDir)
			if err != nil || len(files) != 3 {
				t.Fatalf("expected only result and stream logs in step directory: %v %v", files, err)
			}
			for _, file := range []string{outputName, "stdout.log", "stderr.log"} {
				requirePrivateFile(t, filepath.Join(dirs.StepArtifactDir, file))
			}
		}
	case contracttest.Grandchild:
		ready := make(chan struct{})
		var once sync.Once
		req.OnEvent = func(event executor.Event) {
			if event.Message == "fake grandchild ready" && event.EffectiveProgress {
				once.Do(func() { close(ready) })
			}
		}
		hooks.WaitForGrandchild = func(ctx context.Context) error {
			select {
			case <-ready:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		path := filepath.Join(req.Dirs.StepArtifactDir, grandchildFile)
		hooks.CheckGrandchildExited = func(t *testing.T) {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := hooks.WaitForGrandchild(ctx); err != nil {
				t.Fatalf("grandchild never acquired its lock: %v", err)
			}
			requirePrivateFile(t, path)
			checkReleasedLock(t, path)
		}
	}
	return hooks
}

func requirePrivateFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !hostfs.PrivateFile(path, info) {
		t.Fatalf("expected a private regular file at %s: %v %v", path, info, err)
	}
}

func checkReleasedLock(t *testing.T, path string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	deadline := time.Now().Add(time.Second)
	for {
		err := hostfs.Lock(file, hostfs.Exclusive|hostfs.Nonblock)
		if err == nil {
			return
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			t.Fatalf("grandchild still holds the lock: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFakeExecutorReportsSimulation(t *testing.T) {
	workspace := t.TempDir()
	state := t.TempDir()
	dirs := executor.ExecutionDirs{
		InstanceConfigDir: filepath.Join(state, "config"),
		SessionDataDir:    filepath.Join(state, "sessions"),
		StepArtifactDir:   filepath.Join(state, "step"),
	}
	req := executor.ExecuteRequest{
		Workspace: workspace,
		Dirs:      dirs,
		Prompt:    "the worker only hashes this prompt",
		Policy: executor.Policy{
			Timeout: 5 * time.Second,
			Env:     map[string]string{"GORACE": "atexit_sleep_ms=0"},
		},
	}
	got, err := New(helperConfig(t, ScenarioHappyPath)).Execute(t.Context(), req)
	if err != nil || !got.OK || !got.Simulated || got.Executor != Name ||
		got.Observed.SecurityBoundary.NativeSandboxEnforced || got.Observed.SecurityBoundary.NetworkIsolated ||
		got.Observed.SecurityBoundary.SandboxMode != "none" {
		t.Fatalf("inconsistent simulation: %+v, %v", got, err)
	}
	if want := (executor.Usage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30, Known: true}); got.Observed.Usage != want {
		t.Fatalf("observed simulated usage = %+v, want %+v", got.Observed.Usage, want)
	}
	log, err := os.ReadFile(got.Observed.Artifacts.StdoutLog)
	if err != nil || !strings.Contains(string(log), "fake worker produced a result") {
		t.Fatalf("missing worker stdout: %q, %v", log, err)
	}
	session, err := os.ReadFile(sessionPath(dirs.SessionDataDir, got.Observed.Session.SessionID))
	if err != nil || strings.Contains(string(session), req.Prompt) {
		t.Fatalf("invalid stored session: %s %v", session, err)
	}
}

func TestWorkerCommandRequiresRuntimeMarker(t *testing.T) {
	t.Setenv(workerEnv, "")
	if _, handled := MaybeRunWorker([]string{WorkerCommand}, nil, nil, nil); handled {
		t.Fatal("worker command ran without the runtime marker")
	}
}

func TestFakeExecutorRedactsInheritedCredential(t *testing.T) {
	const secret = "inherited-fake-token-2915"
	t.Setenv(echoTokenEnv, secret)
	workspace := t.TempDir()
	state := t.TempDir()
	req := executor.ExecuteRequest{
		Workspace: workspace,
		Dirs: executor.ExecutionDirs{
			InstanceConfigDir: filepath.Join(state, "config"),
			SessionDataDir:    filepath.Join(state, "sessions"),
			StepArtifactDir:   filepath.Join(state, "step"),
		},
		Policy: executor.Policy{
			Timeout: 5 * time.Second,
			Env:     map[string]string{"GORACE": "atexit_sleep_ms=0"},
		},
	}
	got, err := New(helperConfig(t, scenarioCredentialEcho)).Execute(t.Context(), req)
	if err != nil || !got.OK || got.Output == nil {
		t.Fatalf("fake worker failed: %+v, %v", got, err)
	}
	for _, message := range []string{got.Output.Text, got.Observed.StderrTail} {
		if strings.Contains(message, secret) || !strings.Contains(message, "[REDACTED]") {
			t.Fatal("inherited credential was not redacted")
		}
	}
}

func TestFakeWorkerSamplesStructuredOutput(t *testing.T) {
	for _, tc := range []struct {
		name, schema string
		wantMessage  bool
	}{
		{"root union", `{"type":["null","string"]}`, true},
		{"nested array", `{"type":"array","items":{"type":"object","required":["label"],"properties":{"label":{"type":"string"}}}}`, true},
		{"optional string", `{"type":"object","required":["value"],"properties":{"value":{"type":"number"},"notes":{"type":"string"}}}`, true},
		{"required additional property", `{"type":"object","required":["note"],"additionalProperties":{"type":"string"}}`, true},
		{"array with forbidden entries", `{"type":"array","items":false}`, false},
		{"enum combined with type", `{"type":"object","enum":[5,{"code":1}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := json.RawMessage(tc.schema)
			const message = `"simulated agent output"`
			output := sampleJSON(schema, json.RawMessage(message))
			if err := executor.ValidateStructuredOutput(schema, output); err != nil {
				t.Fatalf("sample %s: %v", output, err)
			}
			if strings.Contains(string(output), message) != tc.wantMessage {
				t.Fatalf("sample %s, expected message = %v", output, tc.wantMessage)
			}
		})
	}
}

func TestFakeRejectsManagedResourcesBeforeStarting(t *testing.T) {
	ex := New(Config{Binary: "never-executed"})
	for _, resources := range []executor.ManagedResources{
		{MCPEnabled: true},
		{SkillsDir: "/snapshot/skills"},
		{SkillDigests: map[string]string{"example/SKILL.md": "digest"}},
		{InstructionsFile: "/snapshot/instructions.md"},
		{RulesDir: "/snapshot/rules"},
	} {
		res, err := ex.Execute(t.Context(), executor.ExecuteRequest{Resources: resources})
		var failure *executor.ExecutionError
		if !errors.As(err, &failure) || failure.Kind != executor.FailurePolicyUnsupported ||
			res.Outcome != executor.OutcomePolicyUnsupported || res.Observed.ExitCode != -1 ||
			res.Observed.Artifacts != (executor.Artifacts{}) {
			t.Fatalf("unsupported resources were accepted: %+v (%v)", res, err)
		}
	}
	res, err := ex.Execute(t.Context(), executor.ExecuteRequest{SystemInstruction: "unsupported instruction"})
	if err == nil || res.FailureKind != executor.FailurePolicyUnsupported || res.Observed.ExitCode != -1 {
		t.Fatalf("direct system instruction reached the fake worker: %+v (%v)", res, err)
	}
}

func TestFakeRegistrationContract(t *testing.T) {
	const invalidScenario = "fixture-unknown-scenario"
	const unknownValue = "fixture-unknown-config-value"
	valid := json.RawMessage(`{"scenario":"` + ScenarioSlow + `"}`)
	contracttest.RunRegistration(t, contracttest.RegistrationSuiteConfig{
		Registration: func(*testing.T) registry.Registration { return Registration() },
		ValidConfig:  valid,
		InvalidConfigs: []contracttest.InvalidConfigCase{
			{
				Name: "unknown_scenario", Raw: json.RawMessage(`{"scenario":"` + invalidScenario + `"}`),
				ForbiddenSubstrings: []string{invalidScenario},
			},
			{
				Name: "unknown_field", Raw: json.RawMessage(`{"api_key":"` + unknownValue + `"}`),
				ForbiddenSubstrings: []string{unknownValue},
			},
		},
		OfflineCheckRequest: func(t *testing.T) registry.CheckRequest {
			return registry.CheckRequest{Config: valid, Workspace: t.TempDir(), Preflight: new(false)}
		},
	})
}

func TestFakeCLIVersionProbe(t *testing.T) {
	reg := Registration()
	config := reg.DefaultConfig()
	report := reg.ProbeVersion(t.Context(), config)
	binary := reg.InspectLocal(config, registry.AuthSelector{}).Binary
	if !binary.Available || report.BinaryPath != binary.ResolvedPath || !report.ProbeOK ||
		report.Status != registry.CompatibilityVerified || report.Raw != "csm-fake 1.0.0" || report.Normalized != "1.0.0" {
		t.Fatalf("unexpected built-in CLI version report: %+v", report)
	}
}

func TestFakeRegistryScenario(t *testing.T) {
	reg := Registration()
	for _, raw := range []string{`{"scenario":"unknown"}`, `{"scenario":4}`, `{"api_key":"secret"}`} {
		if _, err := reg.ValidateConfig([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid configuration %s", raw)
		}
	}
	got, err := reg.ValidateConfig(json.RawMessage(`{"scenario":"` + ScenarioSlow + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	ex, err := reg.Build(got, registry.BuildOptions{})
	if err != nil || ex.(*Executor).config.Scenario != ScenarioSlow {
		t.Fatalf("configured scenario failed: %s, %v", got, err)
	}
}

func TestScriptedTransientAndPermanentFaultEvidence(t *testing.T) {
	for _, tc := range []struct {
		scenario  string
		retryable bool
	}{
		{ScenarioTransientAlways, true},
		{ScenarioPermanentAuth, false},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			base := t.TempDir()
			req := executor.ExecuteRequest{
				StepID: "step-001-fake", Workspace: t.TempDir(), Prompt: "fixture",
				Session: executor.SessionRef{Action: executor.SessionActionNew},
				Dirs: executor.ExecutionDirs{
					StepArtifactDir: filepath.Join(base, "step"), InstanceConfigDir: filepath.Join(base, "config"),
					SessionDataDir: filepath.Join(base, "session"),
				},
			}
			got, err := New(helperConfig(t, tc.scenario)).Execute(t.Context(), req)
			var typed *executor.ExecutionError
			if !errors.As(err, &typed) || got.OK || got.FailureKind != executor.FailureEnvError ||
				got.Retryable != tc.retryable || typed.Retryable != tc.retryable {
				t.Fatalf("result = %+v, %v", got, err)
			}
		})
	}
}
