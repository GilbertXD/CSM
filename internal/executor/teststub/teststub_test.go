package teststub

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/contracttest"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func TestStubExecutorContract(t *testing.T) {
	t.Setenv(authEnv, "stub-contract-local-credential")
	for _, profile := range []struct {
		name          string
		disableSchema bool
	}{
		{name: "default"},
		{name: "unsupported_output_schema", disableSchema: true},
	} {
		t.Run(profile.name, func(t *testing.T) {
			contracttest.Run(t, contracttest.SuiteConfig{
				New: func(t *testing.T, scenario contracttest.Scenario) executor.Executor {
					path := filepath.Join(t.TempDir(), "missing")
					if scenario != contracttest.MissingBinary {
						path = fixtureBinary(t, string(scenario), Version)
					}
					ex := fixtureExecutor(t, path, registry.AuthSelector{}).(*stub)
					ex.disableOutputSchema = profile.disableSchema
					return ex
				},
				Configure: configureContract,
			})
		})
	}
}

func configureContract(t *testing.T, scenario contracttest.Scenario, req *executor.ExecuteRequest) contracttest.ScenarioHooks {
	t.Helper()
	switch scenario {
	case contracttest.HappyPath:
		return contracttest.ScenarioHooks{CheckDirectories: func(t *testing.T) {
			t.Helper()
			assertMode(t, filepath.Join(req.Dirs.InstanceConfigDir, "fixture-config"), 0o600)
			assertMode(t, filepath.Join(req.Dirs.SessionDataDir, "contract-session"), 0o600)
			assertMode(t, filepath.Join(req.Dirs.StepArtifactDir, "exec.lock"), 0o600)
			assertMode(t, filepath.Join(req.Dirs.StepArtifactDir, "process.json"), 0o600)
		}}
	case contracttest.Grandchild:
		return configureGrandchild(req)
	default:
		return contracttest.ScenarioHooks{}
	}
}

func configureGrandchild(req *executor.ExecuteRequest) contracttest.ScenarioHooks {
	ready := make(chan struct{})
	var once sync.Once
	req.Policy.Env = map[string]string{"STUB_TEST_ARTIFACT_DIR": req.Dirs.StepArtifactDir}
	req.OnEvent = func(event executor.Event) {
		if event.EffectiveProgress && event.Message == "fixture descendant ready" {
			once.Do(func() { close(ready) })
		}
	}
	waitForReady := func(ctx context.Context) error {
		select {
		case <-ready:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return contracttest.ScenarioHooks{
		WaitForGrandchild: waitForReady,
		CheckGrandchildExited: func(t *testing.T) {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := waitForReady(ctx); err != nil {
				t.Fatalf("descendant never inherited the execution lock: %v", err)
			}
			for {
				active, err := executor.ProbeStepProcessLock(req.Dirs.StepArtifactDir)
				if err != nil {
					t.Fatal(err)
				}
				if !active {
					return
				}
				select {
				case <-ctx.Done():
					t.Fatal("descendant still holds the execution lock")
				case <-time.After(5 * time.Millisecond):
				}
			}
		},
	}
}

func TestStubRegistrationContract(t *testing.T) {
	const selector = "STUB_REGISTRATION_AUTH"
	t.Setenv(selector, "registration-credential-fixture")
	check := func(t *testing.T, version string) registry.CheckRequest {
		return registry.CheckRequest{
			Config:    fixtureConfig(t, fixtureBinary(t, "happy_path", version)),
			Workspace: t.TempDir(), Preflight: new(false),
			Auth: registry.AuthSelector{EnvVar: selector},
		}
	}
	contracttest.RunRegistration(t, contracttest.RegistrationSuiteConfig{
		Registration: func(*testing.T) registry.Registration { return Registration() },
		ValidConfig:  json.RawMessage(`{"instance_name":"fixture","proxy":{"http_proxy":"http://fixture.invalid"}}`),
		InvalidConfigs: []contracttest.InvalidConfigCase{
			{Name: "duplicate", Raw: json.RawMessage(`{"binary_path":"one","binary_path":"two"}`)},
			{Name: "credential_proxy", Raw: json.RawMessage(`{"proxy":{"https_proxy":"http://secret-fixture@proxy.invalid"}}`),
				ForbiddenSubstrings: []string{"secret-fixture"}},
			{Name: "zero_timeout", Raw: json.RawMessage(`{"preflight_timeout_ms":0}`)},
		},
		ValidFlagOverrides: map[string]any{
			"stub-bin": fixtureBinary(t, "happy_path", Version), "stub-https-proxy": "",
			"stub-preflight": false, "stub-preflight-timeout": 500 * time.Millisecond, "stub-disable-project-docs": true,
		},
		InvalidFlagOverrides: []contracttest.InvalidFlagCase{
			{Name: "credential_proxy", Values: map[string]any{"stub-https-proxy": "http://secret-fixture@proxy.invalid"},
				ForbiddenSubstrings: []string{"secret-fixture"}},
		},
		OfflineCheckRequest: func(t *testing.T) registry.CheckRequest { return check(t, Version) },
		AuthSelector:        func(*testing.T) registry.AuthSelector { return registry.AuthSelector{EnvVar: selector} },
		VersionFixtures: map[registry.CompatibilityStatus]func(t *testing.T) registry.CheckRequest{
			registry.CompatibilityUnknown:     func(t *testing.T) registry.CheckRequest { return check(t, "1.1.0") },
			registry.CompatibilityProbeFailed: func(t *testing.T) registry.CheckRequest { return check(t, "development") },
		},
	})
}

func TestStubStagesVerifiedSkillsAndPrivateAuth(t *testing.T) {
	const fileSecret, envSecret = "stub-auth-copy-secret", "stub-selected-env-secret"
	t.Setenv("STUB_SELECTED_AUTH", envSecret)
	t.Setenv(authEnv, "unselected-host-credential")
	t.Setenv("STUB_HOST_ONLY_TOKEN", "unselected-host-token")
	auth := filepath.Join(t.TempDir(), "auth.json")
	writeFixture(t, auth, []byte(`{"tokens":{"access_token":"`+fileSecret+`"}}`), 0o600)
	ex := fixtureExecutor(t, fixtureBinary(t, "isolation", Version), registry.AuthSelector{EnvVar: "STUB_SELECTED_AUTH", AuthSource: auth})
	skills := t.TempDir()
	skill := []byte("verified skill content")
	writeFixture(t, filepath.Join(skills, "SKILL.md"), skill, 0o600)
	req := fixtureRequest(t)
	req.Resources = executor.ManagedResources{SkillsDir: skills, SkillDigests: map[string]string{
		"SKILL.md": fmt.Sprintf("%x", sha256.Sum256(skill)),
	}}
	req.Policy.Env = map[string]string{"STUB_TEST_EXPECTED_ENV": envSecret}
	got, err := ex.Execute(t.Context(), req)
	if err != nil || !got.OK || got.Simulated || got.Output == nil || got.Output.Text != "[REDACTED] [REDACTED]" {
		t.Fatalf("fixture isolation result = %+v, %v", got, err)
	}
	wantUsage := executor.Usage{Known: true, InputTokens: 12, CachedInputTokens: 4, OutputTokens: 3, TotalTokens: 15}
	if got.Observed.Usage != wantUsage {
		t.Fatalf("observed usage = %+v, want %+v", got.Observed.Usage, wantUsage)
	}
	assertMode(t, filepath.Join(req.Dirs.StepArtifactDir, "home", "auth.json"), 0o600)
	assertMode(t, filepath.Join(req.Dirs.StepArtifactDir, "home", "skills", "SKILL.md"), 0o600)
	tampered := fixtureRequest(t)
	tampered.Resources = req.Resources
	writeFixture(t, filepath.Join(skills, "SKILL.md"), []byte("changed after snapshot"), 0o600)
	got, err = ex.Execute(t.Context(), tampered)
	if err == nil || got.FailureKind != executor.FailureEnvError || !strings.Contains(err.Error(), "SHA-256 digest mismatch") {
		t.Fatalf("tampered skill result = %+v, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(tampered.Dirs.StepArtifactDir, "exec.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tampered skill reached the subprocess: %v", err)
	}
}

func TestStubOptionalPreflight(t *testing.T) {
	t.Setenv(authEnv, "preflight-credential-fixture")
	path := fixtureBinary(t, "happy_path", Version)
	reg := Registration()
	raw, err := reg.ApplyFlagOverrides(fixtureConfig(t, path), map[string]any{
		"stub-preflight": false, "stub-preflight-timeout": 250 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := registry.CheckRequest{Config: raw, Workspace: t.TempDir(), Policy: executor.Policy{
		Env: map[string]string{"STUB_TEST_PREFLIGHT": "fail"},
	}}
	disabled := reg.Check(t.Context(), req)
	if check := disabled.Checks[len(disabled.Checks)-1]; !disabled.OK || !check.Skipped || check.Name != "preflight" {
		t.Fatalf("disabled preflight = %+v", disabled)
	}
	req.Preflight = new(true)
	failed := reg.Check(t.Context(), req)
	if check := failed.Checks[len(failed.Checks)-1]; failed.OK || check.Skipped || check.OK ||
		!strings.Contains(check.Message, "fixture preflight target failure") {
		t.Fatalf("failed preflight = %+v", failed)
	}
	req.Policy.Env["STUB_TEST_PREFLIGHT"] = "timeout"
	timed := reg.Check(t.Context(), req)
	if check := timed.Checks[len(timed.Checks)-1]; timed.OK || !strings.Contains(check.Message, "deadline exceeded") {
		t.Fatalf("timed preflight = %+v", timed)
	}
}

func TestStubStopsDescendantAfterFixtureExit(t *testing.T) {
	t.Setenv(authEnv, "stub-exit-local-credential")
	req := fixtureRequest(t)
	hooks := configureGrandchild(&req)
	ex := fixtureExecutor(t, fixtureBinary(t, "exit_with_grandchild", Version), registry.AuthSelector{})
	result, err := ex.Execute(t.Context(), req)
	if err != nil || !result.OK {
		t.Fatalf("fixture exit = %+v, %v", result, err)
	}
	hooks.CheckGrandchildExited(t)
}

func fixtureRequest(t *testing.T) executor.ExecuteRequest {
	t.Helper()
	root := t.TempDir()
	return executor.ExecuteRequest{
		StepID: "step-001", Workspace: t.TempDir(), Prompt: "fixture prompt",
		Dirs: executor.ExecutionDirs{
			InstanceConfigDir: filepath.Join(root, "config"), SessionDataDir: filepath.Join(root, "sessions"),
			StepArtifactDir: filepath.Join(root, "step"),
		},
		Policy: executor.Policy{Timeout: 8 * time.Second},
	}
}

func fixtureConfig(t *testing.T, path string) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(config{BinaryPath: &path})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func fixtureExecutor(t *testing.T, path string, auth registry.AuthSelector) executor.Executor {
	t.Helper()
	ex, err := Registration().Build(fixtureConfig(t, path), registry.BuildOptions{Auth: auth})
	if err != nil {
		t.Fatal(err)
	}
	return ex
}

func fixtureBinary(t *testing.T, scenario, version string) string {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fixture")
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
	--version) printf 'stub %%s\n' '%s'; exit 0 ;;
	--preflight)
		case "$STUB_TEST_PREFLIGHT" in
			fail) printf 'fixture preflight target failure\n' >&2; exit 2 ;;
			timeout) exec /bin/sleep 30 ;;
			*) exit 0 ;;
		esac ;;
esac
export GORACE=atexit_sleep_ms=0
exec '%s' -test.run=^TestStubProcess$ -- stub-fixture '%s' "$@"
`, version, strings.ReplaceAll(binary, "'", "'\\''"), scenario)
	writeFixture(t, path, []byte(script), 0o700)
	return path
}

func assertMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != mode {
		t.Fatalf("expected %o at %s: %v, %v", mode, path, info, err)
	}
}

func writeFixture(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func TestStubProcess(t *testing.T) {
	separator := slices.Index(os.Args, "--")
	if separator < 0 || len(os.Args) <= separator+2 || os.Args[separator+1] != "stub-fixture" {
		return
	}
	scenario := os.Args[separator+2]
	if scenario == "descendant" {
		lock := os.NewFile(3, "exec.lock")
		info, err := lock.Stat()
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("descendant did not inherit a regular execution lock: %v", err)
		}
		fmt.Println(`{"type":"progress","message":"fixture descendant ready"}`)
		writeFixture(t, filepath.Join(os.Getenv("STUB_TEST_ARTIFACT_DIR"), "descendant-ready"), nil, 0o600)
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	flags := flag.NewFlagSet("stub fixture", flag.ExitOnError)
	output := flags.String("output", "", "")
	schema := flags.String("output-schema", "", "")
	sandbox := flags.String("sandbox", "", "")
	network := flags.Bool("network-access", true, "")
	approval := flags.String("approval", "", "")
	session := flags.String("session", "", "")
	flags.Bool("project-docs", true, "")
	flags.String("model", "", "")
	flags.String("effort", "", "")
	if err := flags.Parse(os.Args[separator+3:]); err != nil {
		t.Fatal(err)
	}
	if *sandbox != "workspace-write" || *approval != "never" || *network {
		t.Fatal("fixture policy arguments are inconsistent")
	}
	prompt, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	token := os.Getenv(contracttest.CredentialEnv)
	text := "fixture analysis complete"
	switch scenario {
	case "env_error":
		fmt.Fprintln(os.Stderr, "fixture failed "+token)
		os.Exit(2)
	case "idle_timeout":
		for {
			fmt.Println("ordinary fixture log")
			time.Sleep(20 * time.Millisecond)
		}
	case "cancel_with_grandchild", "exit_with_grandchild":
		startDescendant(t)
		if scenario == "cancel_with_grandchild" {
			time.Sleep(30 * time.Second)
		}
	case "credential_redaction":
		text = token
		fmt.Fprintln(os.Stderr, token)
	case "isolation":
		home := os.Getenv("STUB_HOME")
		if home == "" || os.Getenv("HOME") != home || os.Getenv("STUB_SELECTED_AUTH") != "" ||
			os.Getenv("STUB_HOST_ONLY_TOKEN") != "" || os.Getenv(authEnv) != os.Getenv("STUB_TEST_EXPECTED_ENV") {
			t.Fatal("fixture inherited an unexpected environment")
		}
		for _, path := range []string{home, os.Getenv("TMPDIR"), filepath.Join(home, "skills")} {
			assertMode(t, path, 0o700)
		}
		if got, err := os.ReadFile(filepath.Join(home, "skills", "SKILL.md")); err != nil || string(got) != "verified skill content" {
			t.Fatalf("staged skill = %q, %v", got, err)
		}
		data, err := os.ReadFile(filepath.Join(home, "auth.json"))
		var auth struct {
			Tokens map[string]string `json:"tokens"`
		}
		if err != nil || json.Unmarshal(data, &auth) != nil || auth.Tokens["access_token"] == "" {
			t.Fatal("missing isolated authentication copy")
		}
		text = os.Getenv(authEnv) + " " + auth.Tokens["access_token"]
	}
	if *session == "" {
		*session = "contract-session"
		writeFixture(t, filepath.Join(os.Getenv("STUB_SESSION_DIR"), *session), []byte(fmt.Sprintf("%x", sha256.Sum256(prompt))), 0o600)
	} else {
		data, err := os.ReadFile(filepath.Join(os.Getenv("STUB_SESSION_DIR"), *session))
		if err != nil {
			t.Fatal(err)
		}
		text += " " + string(data)
	}
	writeFixture(t, filepath.Join(os.Getenv("STUB_CONFIG_DIR"), "fixture-config"), nil, 0o600)
	encoder := json.NewEncoder(os.Stdout)
	for _, event := range []map[string]any{
		{"type": "session.started", "session_id": *session},
		{"type": "output.delta", "message": text},
		{"type": "turn.completed", "usage": map[string]int{"input_tokens": 12, "cached_input_tokens": 4, "output_tokens": 3}},
	} {
		if err := encoder.Encode(event); err != nil {
			t.Fatal(err)
		}
	}
	payload := []byte(text)
	if *schema != "" {
		assertMode(t, *schema, 0o600)
		raw, err := os.ReadFile(*schema)
		if err != nil {
			t.Fatal(err)
		}
		payload, err = json.Marshal(map[string]string{"verdict": "accept", "notes": text})
		if err != nil {
			t.Fatal(err)
		}
		if err := executor.ValidateStructuredOutput(raw, payload); err != nil {
			t.Fatalf("fixture did not receive the caller's review schema: %v", err)
		}
	}
	switch scenario {
	case string(contracttest.MalformedOutput):
		payload = nil
		if *schema != "" {
			payload = []byte(`{"verdict":`)
		}
	case string(contracttest.SchemaMismatch):
		payload = []byte(`{"verdict":"accept","notes":42}`)
	}
	writeFixture(t, *output, payload, 0o600)
	os.Exit(0)
}

func startDescendant(t *testing.T) {
	t.Helper()
	lock := os.NewFile(3, "exec.lock")
	defer lock.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStubProcess$", "--", "stub-fixture", "descendant")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{lock}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(os.Getenv("STUB_TEST_ARTIFACT_DIR"), "descendant-ready")
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			return
		}
	}
	t.Fatal("descendant failed to report readiness")
}
