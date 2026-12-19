package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/executor/builtins"
	"github.com/GilbertXD/CSM/internal/executor/pluginhost"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/executor/teststub"
	"github.com/GilbertXD/CSM/internal/instance"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/internal/workflow"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

const pingJSON = "{\"status\":\"ok\",\"name\":\"CSM\"}\n"

func TestMain(m *testing.M) {
	// Fake re-executes this binary with worker arguments.
	if code, handled := builtins.NewRegistry().RunWorker(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func TestConnectivity(t *testing.T) {
	for _, args := range [][]string{nil, {"ping"}} {
		var stdout, stderr bytes.Buffer
		if code := Run(t.Context(), args, &stdout, &stderr); code != 0 || stdout.String() != pingJSON || stderr.Len() != 0 {
			t.Fatalf("args %v: exit %d, stdout %q, stderr %q", args, code, &stdout, &stderr)
		}
	}
}

func TestCLIHelp(t *testing.T) {
	var checkCommand func(t *testing.T, spec *CommandSpec, path []string)
	checkCommand = func(t *testing.T, spec *CommandSpec, path []string) {
		t.Helper()
		invoke := func(args ...string) string {
			t.Helper()
			var stdout, stderr bytes.Buffer
			if code := Run(t.Context(), args, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
				t.Fatalf("csm %v: exit %d, stderr %q, stdout %q", args, code, &stderr, &stdout)
			}
			return stdout.String()
		}

		text := invoke(append([]string{"help"}, path...)...)
		for _, heading := range []string{spec.Summary, "Usage: " + spec.Usage, "Flags:", "Exit codes:", "Examples:"} {
			if !strings.Contains(text, heading) {
				t.Errorf("missing %q in help: %s", heading, text)
			}
		}
		for _, name := range []string{"--help", "-h"} {
			if got := invoke(append(slices.Clone(path), name)...); got != text {
				t.Errorf("%s output differs from the help command: %s", name, got)
			}
		}

		args := append([]string{"help", "--json"}, path...)
		raw := invoke(args...)
		if again := invoke(args...); raw != again {
			t.Error("JSON help is not deterministic")
		}
		var doc struct {
			CommandSpec
			ConfigSchema map[string]string `json:"config_schema"`
		}
		decoder := json.NewDecoder(strings.NewReader(raw))
		if err := decoder.Decode(&doc); err != nil {
			t.Fatalf("decode JSON help: %v", err)
		}
		var trailing json.RawMessage
		if err := decoder.Decode(&trailing); err != io.EOF {
			t.Fatalf("JSON help must be a single document: %v", err)
		}
		if doc.Name != spec.Name || doc.Usage != spec.Usage || len(doc.Subcommands) != len(spec.Subcommands) ||
			!slices.Equal(doc.Aliases, spec.Aliases) || doc.AliasFor != spec.AliasFor || !slices.Equal(doc.ExitCodes, spec.ExitCodes) {
			t.Errorf("unexpected command metadata: %+v", doc.CommandSpec)
		}
		for _, key := range []string{"default_model", "default_effort", "fake.scenario", "proxy", "proxy.http_proxy", "proxy.https_proxy", "proxy.all_proxy", "proxy.no_proxy"} {
			if doc.ConfigSchema[key] == "" {
				t.Errorf("missing configuration key %q", key)
			}
		}
		for _, key := range []string{"builder_model", "builder_effort", "inherit_env"} {
			if _, present := doc.ConfigSchema[key]; present {
				t.Errorf("legacy configuration key %q is still supported", key)
			}
		}

		documented := make(map[string]FlagSpec, len(doc.Flags))
		for _, option := range doc.Flags {
			if _, duplicate := documented[option.Name]; duplicate {
				t.Errorf("duplicate flag: %s", option.Name)
			}
			documented[option.Name] = option
			if !strings.Contains(text, option.Name+" <"+option.Type+">") {
				t.Errorf("flag %s missing from text help", option.Name)
			}
		}
		realFlags := spec.newFlagSet()
		realFlags.VisitAll(func(f *flag.Flag) {
			option, ok := documented[f.Name]
			delete(documented, f.Name)
			value := f.Value.(flag.Getter).Get()
			wantType := reflect.TypeOf(value).Kind().String()
			if _, duration := value.(time.Duration); duration {
				wantType = "duration"
			}
			required := (spec.Name == "cancel" && slices.Contains([]string{"target", "graph", "attempt"}, f.Name)) || (spec.Name != "run" && slices.Contains([]string{"interrupt-id", "name", "executor"}, f.Name)) ||
				(f.Name == "from" && slices.Contains([]string{"install", "add", "update"}, spec.Name)) ||
				(f.Name == "type" && spec.Name == "add") ||
				(f.Name == "if-version" && spec.Name == "update") ||
				(f.Name == "run-id" && spec.Name != "run")
			if !ok || option.Type != wantType || fmt.Sprint(option.Default) != f.DefValue ||
				option.Description != f.Usage || option.Required != required {
				t.Errorf("%s: documented %+v, parsed %s %s (%s), required %t", f.Name, option, wantType, f.DefValue, f.Usage, required)
			}
		})
		if len(documented) != 0 {
			t.Errorf("help lists flags the parser does not register: %v", documented)
		}
		for i := range spec.Subcommands {
			sub := &spec.Subcommands[i]
			t.Run(sub.Name, func(t *testing.T) {
				checkCommand(t, sub, append(slices.Clone(path), sub.Name))
			})
		}
	}
	root := commandTree()
	checkCommand(t, &root, nil)

	for _, args := range [][]string{
		{"help", "absent"},
		{"help", "--json", "runs", "absent"},
		{"absent", "--help"},
		{"runs", "absent", "-h"},
	} {
		var stdout, stderr bytes.Buffer
		if code := Run(t.Context(), args, &stdout, &stderr); code != 1 || stderr.Len() != 0 {
			t.Fatalf("csm %v: exit %d, stdout %q, stderr %q", args, code, &stdout, &stderr)
		}
		var result struct {
			Error workflow.ErrorInfo `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || result.Error.Code != "unknown_command" {
			t.Fatalf("csm %v: unexpected error response %q (%v)", args, &stdout, err)
		}
	}
}

func TestCLIHelpFlagValue(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_CONFIG", "")
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	for _, value := range []string{"--help", "-h"} {
		result, code := runCLIForBudgetTest(t, "run", "--task", value)
		if code != 0 || result["requirement"] != value {
			t.Fatalf("literal task %q: exit %d, result %+v", value, code, result)
		}
	}
}

func TestCLIVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CSM_STATE_DIR", filepath.Join(home, "state-override"))
	t.Setenv("CSM_CONFIG", filepath.Join(home, "config-override"))

	var stdout, stderr bytes.Buffer
	if code := Run(t.Context(), []string{"version"}, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("version: exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
	var version struct {
		Name                 string   `json:"name"`
		Version              string   `json:"version"`
		Commit               string   `json:"commit"`
		GoVersion            string   `json:"go_version"`
		StorageSchemaVersion int      `json:"storage_schema_version"`
		GraphVersion         string   `json:"graph_version"`
		SkillProtocolVersion string   `json:"skill_protocol_version"`
		DefaultStateDir      string   `json:"default_state_dir"`
		DefaultConfigPath    string   `json:"default_config_path"`
		DefaultInstancesDir  string   `json:"default_instances_dir"`
		Executors            []string `json:"executors"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &version); err != nil {
		t.Fatal(err)
	}
	wantExecutors := builtins.NewRegistry().Names()
	if version.Name != "CSM" || version.Version == "" || version.Commit == "" ||
		version.GoVersion != runtime.Version() || version.StorageSchemaVersion != 18 ||
		version.GraphVersion != "csm-static-v1" || version.SkillProtocolVersion != "m01.6" ||
		version.DefaultStateDir != filepath.Join(home, ".csm", "runs") ||
		version.DefaultConfigPath != filepath.Join(home, ".csm", "config.json") ||
		version.DefaultInstancesDir != filepath.Join(home, ".csm", "instances") ||
		!slices.Equal(version.Executors, wantExecutors) {
		t.Fatalf("unexpected version response: %+v", version)
	}
}

func TestRunExitCodesAndStreams(t *testing.T) {
	useEmptyCLIConfig(t)
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	for _, tc := range []struct {
		name   string
		flags  []string
		code   int
		status workflow.Status
		err    string
	}{
		{"completed", nil, 0, workflow.StatusCompleted, ""},
		{"timeout", []string{"--executor-config", `{"scenario":"slow"}`, "--timeout=100ms"}, 124, workflow.StatusTimedOut, "timed_out"},
		{"canceled", nil, 130, workflow.StatusCanceled, "canceled"},
		{"unknown_flag", []string{"--unknown"}, 1, workflow.StatusFailed, "invalid_arguments"},
		{"positional_argument", []string{"unexpected"}, 1, workflow.StatusFailed, "invalid_arguments"},
		{"invalid_timeout", []string{"--timeout=-1s"}, 1, workflow.StatusFailed, "invalid_arguments"},
		{"negative_rework", []string{"--max-rework=-1"}, 1, workflow.StatusFailed, "invalid_arguments"},
		{"invalid_budget", []string{"--max-steps=0"}, 1, workflow.StatusFailed, "invalid_request"},
		{"missing_task", []string{"--task="}, 1, workflow.StatusFailed, "invalid_request"},
		{"invalid_scenario", []string{"--mock-scenario", "absent"}, 1, workflow.StatusFailed, "invalid_request"},
		{"malformed_json", []string{"--mock-config", "{"}, 1, workflow.StatusFailed, "invalid_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.name == "canceled" {
				cancel()
			}
			v, code := runInProcess(t, ctx, append([]string{"run", "--task", "demo"}, tc.flags...)...)
			checkOutcome(t, v, code, tc.code, tc.status, tc.err)
		})
	}
}

func TestRunReworkLimitPrecedence(t *testing.T) {
	useEmptyCLIConfig(t)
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
		repo, _ := initWorktreeFixtureRepo(t)
		result, code := runInProcess(t, t.Context(), append([]string{"run", "--task", "simulate work", "--verify-cmd", "true", "--workspace", repo, "--start-paused"}, tc.flags...)...)
		assertPinned(t, result, code)
		q := readPlanState(t, result.RunID).Plan.Budgets.PerTask
		if q.Verify != tc.verify || q.Review != tc.review {
			t.Fatalf("%v: %+v", tc.flags, q)
		}
	}
}

func TestRunMockConfigSources(t *testing.T) {
	useEmptyCLIConfig(t)
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	config := `{"reviewer":{"calls":[{"outcome":"replan"}]}}`
	path := filepath.Join(t.TempDir(), "scenario with spaces.json")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{" " + config, path} {
		result, code := runInProcess(t, t.Context(), "run", "--task", "simulate a change",
			"--mock-scenario", "builder_error", "--mock-config", source)
		assertRejectedRun(t, result, code, "invalid_request")
		if !strings.Contains(result.Error.Message, "--executor fake") {
			t.Fatal(result.Error)
		}
	}
	result, code := runInProcess(t, t.Context(), "run", "--task", "simulate a change", "--mock-config", path+".missing")
	assertRejectedRun(t, result, code, "invalid_request")
}

func useEmptyCLIConfig(t *testing.T) {
	t.Helper()
	t.Setenv("CSM_CONFIG", writeResponseFile(t, "{}"))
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

func buildCEPPPackage(t *testing.T, ldflags ...string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "fixture")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	const entry = "bin/test-plugin"
	path := filepath.Join(root, entry)
	args := append([]string{"build", "-o", path}, ldflags...)
	build := exec.CommandContext(t.Context(), "go", append(args, ".")...)
	build.Dir = "../executor/pluginhost/testdata/testplugin"
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build standalone CEPP plugin: %v\n%s", err, output)
	}
	command := exec.CommandContext(t.Context(), path, "--metadata")
	raw, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("read fixture metadata: %v\n%s", err, raw)
	}
	manifest := pluginhost.Manifest{SchemaVersion: 2, Entry: entry}
	if err := json.Unmarshal(raw, &manifest.PluginMetadata); err != nil {
		t.Fatal(err)
	}
	manifest.EntrySHA256 = fmt.Sprintf("%x", sha256.Sum256(readExecutorFile(t, path)))
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeWorktreeFixtureFile(t, filepath.Join(root, "plugin.json"), string(data))
	return root
}

func TestExecutorEnvironmentVerificationCLI(t *testing.T) {
	binary := buildCSM(t)
	source := buildCEPPPackage(t, "-ldflags", "-X main.fixtureProfile=native")
	t.Setenv("HOME", t.TempDir())
	useEmptyCLIConfig(t)
	plugins := filepath.Join(t.TempDir(), "plugins")
	t.Setenv("CSM_PLUGINS_DIR", plugins)
	var installed pluginInfo
	runProcessDiscovery(t, binary, 0, &installed, "plugins", "install", "--from", source)
	if !installed.Valid || installed.Manifest.Simulated {
		t.Fatalf("expected a non-simulated CEPP fixture: %+v", installed)
	}
	name := installed.Name
	auth := []string{"--auth-mode", "native_ambient"}
	var readiness verifiedReadiness
	runProcessDiscovery(t, binary, 0, &readiness, append([]string{"executors", "check", name}, auth...)...)
	if readiness.LiveAuthVerified || readiness.Verification != nil || readiness.VerificationStatus.Status != "missing" {
		t.Fatalf("default readiness claimed verification: %+v", readiness)
	}

	var challenge verifiedReadiness
	runProcessDiscovery(t, binary, 0, &challenge, append([]string{"executors", "check", name, "--live-auth"}, auth...)...)
	if challenge.Verification == nil || !challenge.Verification.AuthOnly || !challenge.LiveAuthVerified || challenge.Verification.Turns != 1 || challenge.VerificationStatus.Status != "missing" {
		t.Fatalf("expected one challenge without approval: %+v", challenge)
	}
	if _, err := os.Stat(filepath.Join(plugins, ".verifications", name+".json")); !os.IsNotExist(err) {
		t.Fatal("auth-only probe wrote an approval")
	}
	runFlags := append([]string{"--builder-mode", "executor", "--builder-executor", name,
		"--workspace", t.TempDir(), "--workspace-mode", "direct"}, auth...)
	start := func(run processRun, args ...string) (workflow.RunResult, int) {
		t.Helper()
		flags := append([]string{"run", "--run-id", run.id, "--task", "Implement the fixture change"}, args...)
		return graphProcess(t, binary, flags...)
	}
	run := newProcessRun(t, binary)
	result, code := start(run, runFlags...)
	assertRejectedRun(t, result, code, "write_isolation_required")
	runFlags = append(runFlags, "--allow-weak-isolation", name)
	run = newProcessRun(t, binary)
	result, code = start(run, runFlags...)
	assertRejectedRun(t, result, code, "executor_unverified_environment")
	run = newProcessRun(t, binary)
	override := append(slices.Clone(runFlags), "--start-paused", "--allow-unverified-env")
	pausedOverride, code := start(run, override...)
	assertPinned(t, pausedOverride, code)
	t.Run("quota pause pins the plugin without a running process", func(t *testing.T) {
		pending := newProcessRun(t, binary)
		got, exit := start(pending, append(slices.Clone(runFlags), "--allow-unverified-env", `--executor-config={"scenario":"paused_limit"}`)...)
		if exit != 10 || got.Status != workflow.StatusPausedLimit {
			t.Fatalf("quota pause failed: %+v", got)
		}
		var rejected map[string]any
		runProcessDiscovery(t, binary, 1, &rejected, "plugins", "remove", name, "--state-dir", pending.stateDir)
		if !strings.Contains(fmt.Sprint(rejected), "plugin_in_use") {
			t.Fatalf("unexpected removal diagnostic %v", rejected)
		}
	})
	var meta workflow.RunRequest
	if err := boundRequest(t, filepath.Join(run.stateDir, run.id, "run.json"), &meta); err != nil || !meta.BuilderEnvironment.AllowUnverified {
		t.Fatalf("verification override was not pinned: %+v, %v", meta.BuilderEnvironment, err)
	}

	var offline acceptance.Report
	runProcessDiscovery(t, binary, 1, &offline, append([]string{"executors", "verify", name}, auth...)...)
	if offline.Mode != registry.VerificationOffline || len(offline.Gates) != 8 || offline.Summary.OK ||
		offline.Summary.LiveAuthVerified || len(offline.Summary.UnverifiedGates) == 0 || len(offline.Summary.FailedGates) != 0 {
		t.Fatalf("offline verification approved unverified runtime gates: %+v", offline)
	}
	for _, gate := range []string{"G2", "G3", "G4", "G5", "G6", "G7"} {
		if !slices.Contains(offline.Summary.UnverifiedGates, gate) {
			t.Fatalf("offline verification did not leave %s unverified: %+v", gate, offline.Summary)
		}
	}
	run = newProcessRun(t, binary)
	result, code = start(run, runFlags...)
	assertRejectedRun(t, result, code, "executor_unverified_environment")

	var live acceptance.Report
	runProcessDiscovery(t, binary, 0, &live, append([]string{"executors", "verify", name, "--mode", "live"}, auth...)...)
	if live.Mode != registry.VerificationLive || !live.Summary.OK || !live.Summary.LiveAuthVerified ||
		len(live.Summary.PassedGates) != 8 || len(live.Auth.HostObservedEvidence) == 0 ||
		live.Auth.Level != registry.AuthVerifyLivePassed {
		t.Fatalf("live verification lacks Host evidence: %+v", live)
	}
	recordDir := filepath.Join(plugins, ".verifications")
	assertExecutorFileMode(t, recordDir, 0o700)
	assertExecutorFileMode(t, filepath.Join(recordDir, name+".json"), 0o600)
	if live.Turns > 2 || live.Turns == 0 {
		t.Fatalf("unexpected verification cost %d", live.Turns)
	}
	target := filepath.Join(t.TempDir(), "published")
	runProcessDiscovery(t, binary, 0, new(map[string]any), "plugins", "install", "--verified", "--from", filepath.Join(plugins, name), "--plugins-dir", target)
	var promoted registry.ReadinessReport
	runProcessDiscovery(t, binary, 0, &promoted, append([]string{"executors", "check", name, "--plugins-dir", target}, auth...)...)
	if !promoted.VerificationStatus.LiveAuthVerified {
		t.Fatalf("lost promoted evidence: %+v", promoted)
	}
	runProcessDiscovery(t, binary, 1, new(map[string]any), append([]string{"executors", "verify", name, "--mode", "offline"}, auth...)...)
	runProcessDiscovery(t, binary, 1, new(map[string]any), "plugins", "install", "--verified", "--upgrade", "--from", filepath.Join(plugins, name), "--plugins-dir", target)
	runProcessDiscovery(t, binary, 0, &promoted, append([]string{"executors", "check", name, "--plugins-dir", target}, auth...)...)
	if !promoted.VerificationStatus.LiveAuthVerified {
		t.Fatal("failed promotion damaged existing installation")
	}
	runProcessDiscovery(t, binary, 0, &readiness, append([]string{"executors", "check", name}, auth...)...)
	if readiness.LiveAuthVerified || readiness.VerificationStatus.Status != "valid" || !readiness.VerificationStatus.LiveAuthVerified {
		t.Fatalf("local readiness should only report live evidence in the saved binding: %+v", readiness)
	}
	var inspection executorInspection
	runProcessDiscovery(t, binary, 0, &inspection, "executors", "inspect", name, "--auth-mode", "none")
	if inspection.VerificationStatus.Status != "stale" {
		t.Fatalf("changed auth mode should stale the record: %+v", inspection.VerificationStatus)
	}
	runProcessDiscovery(t, binary, 0, &inspection, append([]string{"executors", "inspect", name,
		"--executor-config", `{"scenario":"worktree_edit"}`}, auth...)...)
	if inspection.VerificationStatus.Status != "stale" {
		t.Fatalf("changed executor config should stale the record: %+v", inspection.VerificationStatus)
	}

	instructions := writeResponseFile(t, "Run-layer instructions")
	rules, skills := t.TempDir(), t.TempDir()
	writeWorktreeFixtureFile(t, filepath.Join(rules, "rules.md"), "Run-layer rule")
	if err := os.Mkdir(filepath.Join(skills, "run-skill"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeWorktreeFixtureFile(t, filepath.Join(skills, "run-skill", "SKILL.md"), "---\nname: run-skill\ndescription: Run layer skill\n---\nRun-layer skill\n")
	mcp := writeResponseFile(t, `{"schema_version":1,"servers":{"run-fixture":{"transport":"stdio","command":"run-fixture"}}}`)
	t.Run("skills admission after environment verification", func(t *testing.T) {
		run := newProcessRun(t, binary)
		blocked, exit := start(run, append(slices.Clone(runFlags), "--run-skills-dir", skills)...)
		assertRejectedRun(t, blocked, exit, "capability_admission_denied")
	})
	run = newProcessRun(t, binary)
	bindFixtureAudit(t, plugins, name, "stdio")
	paused, code := start(run, append(slices.Clone(runFlags), "--start-paused", "--require-live-verified",
		"--run-instructions-file", instructions, "--run-rules-dir", rules, "--run-skills-dir", skills, "--run-mcp-file", mcp)...)
	if paused.Error != nil {
		t.Fatalf("audited selection: %+v", *paused.Error)
	}
	assertPinned(t, paused, code)
	meta = workflow.RunRequest{}
	if err := boundRequest(t, filepath.Join(run.stateDir, run.id, "run.json"), &meta); err != nil {
		t.Fatal(err)
	}
	snapshot := meta.BuilderResources
	if !meta.BuilderEnvironment.RequireLiveVerified || meta.ExecutorSelection.BuilderInstance != "" || snapshot.AssemblyDigest == "" ||
		len(snapshot.RuleDigests) != 1 || len(snapshot.SkillDigests) != 1 || !snapshot.MCPEnabled ||
		!bytes.Contains(readExecutorFile(t, snapshot.InstructionsFile), []byte("Run-layer instructions")) {
		t.Fatalf("run-only assembly was not pinned: %+v", snapshot)
	}
	if err := os.Remove(instructions); err != nil {
		t.Fatal(err)
	}
	built, code := graphProcess(t, binary, run.resumeArgs(paused.Interrupt.InterruptID, "--resume-build")...)
	if code != 0 || built.Status != workflow.StatusCompleted {
		t.Fatal(built)
	}

	instances := filepath.Join(t.TempDir(), "instances")
	runProcessDiscovery(t, binary, 0, new(map[string]any), append([]string{"instances", "create", "--name", "verified", "--executor", name,
		"--instances-dir", instances, "--system-instruction", "Persistent prompt"}, auth...)...)
	var checked verifiedReadiness
	runProcessDiscovery(t, binary, 0, &checked, "instances", "check", "verified", "--instances-dir", instances, "--live-auth")
	if !checked.LiveAuthVerified || checked.Verification == nil || checked.VerificationStatus.Status != "valid" {
		t.Fatalf("explicit instance live check did not report Host evidence: %+v", checked)
	}
	t.Run("shorthand and explicit graph both require transport evidence", func(t *testing.T) {
		bindFixtureAudit(t, plugins, name)
		blocked, exit := start(newProcessRun(t, binary), append(slices.Clone(runFlags), "--run-mcp-file", mcp)...)
		assertRejectedRun(t, blocked, exit, "capability_admission_denied")
		if !strings.Contains(blocked.Error.Message, "stdio") {
			t.Fatalf("missing shorthand transport gate: %+v", blocked.Error)
		}
		plan := writeResponseFile(t, fmt.Sprintf(`{"version":3,"tasks":[{"id":"fixture","instance":"verified","task":"inspect","mcp_file":%q}]}`, mcp))
		var denied struct{ Error *workflow.ErrorInfo }
		runProcessDiscovery(t, binary, 1, &denied, "run", "--dry-run", "--plan", plan, "--instances-dir", instances, "--allow-weak-isolation", name)
		if denied.Error == nil || denied.Error.Code != "capability_admission_denied" || !strings.Contains(denied.Error.Message, "stdio") {
			t.Fatalf("missing plan transport gate: %+v", denied.Error)
		}
	})
	run = newProcessRun(t, binary)
	result, code = start(run, "--builder-instance", "verified", "--instances-dir", instances, "--workspace", t.TempDir(),
		"--workspace-mode", "direct", "--auth-mode", "none")
	assertRejectedRun(t, result, code, "invalid_arguments")
}

func TestExecutorVerificationRejectsBoundFailedLiveRecord(t *testing.T) {
	binary := buildCSM(t)
	source := buildCEPPPackage(t, "-ldflags", "-X main.fixtureProfile=native")
	t.Setenv("HOME", t.TempDir())
	useEmptyCLIConfig(t)
	plugins := filepath.Join(t.TempDir(), "plugins")
	t.Setenv("CSM_PLUGINS_DIR", plugins)
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	store, err := pluginhost.New(plugins)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := store.Install(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	reg := store.Registration(installed)
	if reg.Simulated {
		t.Fatal("expected a fixture subject to the live environment gate")
	}
	workspace := t.TempDir()
	auth := registry.AuthSelector{Mode: registry.AuthNativeAmbient}
	pinned, err := prepareExecutorRun(t.Context(), reg, reg.DefaultConfig(), auth, "", workspace)
	if err != nil {
		t.Fatal(err)
	}
	cli := reg.ProbeVersion(t.Context(), pinned.Config)
	if !cli.ProbeOK {
		t.Fatalf("fixture version probe failed: %+v", cli)
	}
	binding, err := pluginhost.NewVerificationBinding(*reg.Plugin, cli, pinned.Config, pinned.Auth)
	if err != nil {
		t.Fatal(err)
	}
	// Seed bound records directly. The fixture never needs to execute a live verification turn.
	record := pluginhost.VerificationRecord{VerificationBinding: binding, Mode: registry.VerificationLive}
	for i := 1; i <= 8; i++ {
		record.Gates = append(record.Gates, registry.GateResult{ID: fmt.Sprintf("G%d", i), Status: registry.GatePassed})
	}
	record.Gates[6].Checks = []registry.GateCheck{{Name: registry.LiveAuthProbeCheck, Status: registry.GatePassed}}
	save := func(t *testing.T) {
		t.Helper()
		record.Summary = registry.SummarizeVerification(record.Mode, record.Gates, true)
		if err := store.SaveVerification(t.Context(), reg.Name, record); err != nil {
			t.Fatal(err)
		}
	}
	save(t)
	start := func(t *testing.T, id string, extra ...string) (workflow.RunResult, int) {
		t.Helper()
		args := []string{"run", "--run-id", id, "--task", "Implement the fixture change", "--start-paused",
			"--builder-mode=executor", "--builder-executor", reg.Name, "--allow-weak-isolation", reg.Name, "--workspace", workspace, "--workspace-mode=direct", "--auth-mode", string(auth.Mode)}
		return graphProcess(t, binary, append(args, extra...)...)
	}
	modes := []struct {
		name   string
		flags  []string
		paused workflow.RunResult
	}{
		{name: "default"}, {name: "required", flags: []string{"--require-live-verified"}},
	}
	for i, mode := range modes {
		paused, code := start(t, "paused-"+mode.name, mode.flags...)
		assertPinned(t, paused, code)
		modes[i].paused = paused
	}
	for _, tc := range []struct {
		name   string
		gate   int
		status registry.GateStatus
	}{
		{"g2-failed", 1, registry.GateFailed},
		{"g3-unverified", 2, registry.GateUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record.Gates[tc.gate].Status = tc.status
			save(t)
			record.Gates[tc.gate].Status = registry.GatePassed
			if record.Summary.OK || !record.Summary.LiveAuthVerified {
				t.Fatalf("fixture must record G7 passing but fail overall: %+v", record.Summary)
			}
			var readiness verifiedReadiness
			runProcessDiscovery(t, binary, 0, &readiness, "executors", "check", reg.Name, "--auth-mode", string(auth.Mode))
			status := readiness.VerificationStatus
			if status.Status != "valid" || status.Mode != registry.VerificationLive || status.OK || status.LiveAuthVerified {
				t.Fatalf("failed bound record was not reported accurately: %+v", status)
			}
			for _, mode := range modes {
				result, code := start(t, tc.name+"-"+mode.name, mode.flags...)
				assertRejectedRun(t, result, code, "executor_unverified_environment")
				result, code = graphProcess(t, binary, "resume", "--run-id", mode.paused.RunID,
					"--interrupt-id", mode.paused.Interrupt.InterruptID, "--resume-build")
				assertRejectedRun(t, result, code, "executor_unverified_environment")
				if v := readPlanState(t, mode.paused.RunID); v.Interrupt == nil || v.Interrupt.ID != mode.paused.Interrupt.InterruptID || len(v.Attempts) != 0 {
					t.Fatal("refusal consumed interrupt or dispatched")
				}
			}
		})
	}

	recordPath := filepath.Join(plugins, ".verifications", reg.Name+".json")
	before := readExecutorFile(t, recordPath)
	beforeInfo, err := os.Lstat(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	result, code := start(t, "conflicting-flags", "--allow-unverified-env", "--require-live-verified")
	assertRejectedRun(t, result, code, "invalid_request")
	if !strings.Contains(result.Error.Message, "conflicts with requiring live verification") {
		t.Fatalf("unexpected flag conflict diagnostic: %+v", result.Error)
	}
	overridden, code := start(t, "explicit-override", "--allow-unverified-env")
	assertPinned(t, overridden, code)
	var meta workflow.RunRequest
	metaPath := filepath.Join(os.Getenv("CSM_STATE_DIR"), overridden.RunID, "run.json")
	if err := boundRequest(t, metaPath, &meta); err != nil || !meta.BuilderEnvironment.AllowUnverified || meta.BuilderEnvironment.RequireLiveVerified {
		t.Fatalf("override was not pinned in run.json: %+v, %v", meta.BuilderEnvironment, err)
	}
	result, code = start(t, "after-override")
	assertRejectedRun(t, result, code, "executor_unverified_environment")
	afterInfo, err := os.Lstat(recordPath)
	if err != nil || !os.SameFile(beforeInfo, afterInfo) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) ||
		!bytes.Equal(before, readExecutorFile(t, recordPath)) {
		t.Fatalf("override changed the saved verification record: %v", err)
	}
}

func TestExecutorVerificationOfflineReportsMissingSideEffectProbe(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	useEmptyCLIConfig(t)
	reg := dummyRegistration(t)
	reg.Simulated = false
	reg.EnvironmentContract = registry.EnvironmentContract{StandardProfile: registry.StandardEnvironmentProfile,
		Mechanism: registry.IsolationHomeOverride, PreservesNativeTools: true, ProtectedHostPaths: []string{"~/.dummy"}}
	reg.VerifyFixtures = func(_ context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
		if req.Mode != "offline" {
			t.Fatalf("got fixture mode %q", req.Mode)
		}
		return registry.VerifyFixturesResult{CanaryFiles: []cepp.CanaryFileSpec{{Path: ".dummy/canary", Content: req.CanaryToken}}}, nil
	}
	executors := registry.New()
	if err := executors.Register(reg); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := RunWithRegistry(t.Context(), executors, []string{"executors", "verify", reg.Name, "--mode", "offline"}, &stdout, &stderr)
	var report acceptance.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || code != 1 || !slices.Equal(report.Summary.FailedGates, []string{"G2"}) ||
		!strings.Contains(stdout.String(), "omitted a side-effect probe") {
		t.Fatalf("expected offline fixture failure, exit %d, error %v, stdout %s, stderr %s", code, err, &stdout, &stderr)
	}
}

func TestPluginInstallReportsDirectoryPathAndMode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_PLUGINS_DIR", filepath.Join(t.TempDir(), "plugins"))
	useEmptyCLIConfig(t)
	path := t.TempDir()
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), []string{"plugins", "install", "--from", path}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stdout.String(), path) || !strings.Contains(stdout.String(), "0755") {
		t.Fatalf("expected private directory mode diagnostic, exit %d, stdout %s, stderr %s", code, &stdout, &stderr)
	}
}

func TestExecutorVerificationCLITimeoutsAreIndependent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	useEmptyCLIConfig(t)
	reg := dummyRegistration(t)
	reg.AuthContract.SupportedModes = []registry.AuthMode{registry.AuthNone}
	var preparedDeadline time.Time
	reg.PrepareRun = func(ctx context.Context, req registry.RunConfig) (registry.RunConfig, error) {
		preparedDeadline, _ = ctx.Deadline()
		req.DefaultIdleTimeout = 4 * time.Second
		return req, nil
	}
	var executed bool
	reg.Build = func(_ json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
		if err := opts.Auth.ValidateAgainst(reg.AuthContract, home, reg.EnvironmentContract); err != nil {
			return nil, err
		}
		return verificationTimeoutExecutor{observe: func(ctx context.Context, req executor.ExecuteRequest) {
			if req.StepID != "personal-config" {
				return
			}
			executed = true
			deadline, ok := ctx.Deadline()
			if !ok || !deadline.Equal(preparedDeadline) || req.Policy.Timeout != 250*time.Millisecond || req.Policy.IdleTimeout != 4*time.Second {
				t.Errorf("timeout propagation: preparation deadline=%v, execution deadline=%v, policy=%+v", preparedDeadline, deadline, req.Policy)
			}
		}}, nil
	}
	executors := registry.New()
	if err := executors.Register(reg); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	start := time.Now()
	args := []string{"executors", "verify", reg.Name, "--timeout", "30s", "--step-timeout", "250ms"}
	if code := RunWithRegistry(t.Context(), executors, args, &stdout, &stderr); code != 0 || !executed {
		t.Fatalf("expected a successful verification turn, exit %d, stdout %s, stderr %s", code, &stdout, &stderr)
	}
	if total := preparedDeadline.Sub(start); total < 30*time.Second || total > 31*time.Second {
		t.Fatalf("total verification deadline was %v after invocation", total)
	}
	stdout.Reset()
	stderr.Reset()
	args = []string{"executors", "verify", reg.Name, "--step-timeout=-1s"}
	if code := RunWithRegistry(t.Context(), executors, args, &stdout, &stderr); code != 1 ||
		!strings.Contains(stdout.String(), "--step-timeout must be non-negative") {
		t.Fatalf("negative step timeout was not rejected: exit %d, stdout %s, stderr %s", code, &stdout, &stderr)
	}
}

type verificationTimeoutExecutor struct {
	dummyCLIExecutor
	observe func(context.Context, executor.ExecuteRequest)
}

func (ex verificationTimeoutExecutor) Execute(ctx context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	if err := executor.ValidateExecutionPolicy(ex.Capabilities(), req); err != nil {
		return executor.ExecuteResult{Observed: executor.ObservedExecution{ExitCode: -1}}, err
	}
	ex.observe(ctx, req)
	return ex.dummyCLIExecutor.Execute(ctx, req)
}

func TestCEPPProductionWorkflow(t *testing.T) {
	binary := buildCSM(t)
	source := buildCEPPPackage(t)
	useEmptyCLIConfig(t)
	t.Setenv("HOME", t.TempDir())
	plugins := filepath.Join(t.TempDir(), "plugins")
	instances := filepath.Join(t.TempDir(), "instances")
	t.Setenv("CSM_PLUGINS_DIR", filepath.Join(t.TempDir(), "unused"))
	var installed pluginInfo
	runProcessDiscovery(t, binary, 0, &installed, "plugins", "install", "--from", source, "--plugins-dir", plugins)
	if !installed.Valid || installed.PluginRecord == nil || installed.Name != "test-plugin" {
		t.Fatalf("install result: %+v", installed)
	}
	t.Setenv("CSM_PLUGINS_DIR", plugins)
	marker := filepath.Join(filepath.Dir(installed.EntryPath), ".fixture-launched")
	var verified pluginInfo
	runProcessDiscovery(t, binary, 0, &verified, "plugins", "verify", installed.Name)
	if !verified.Valid || verified.ManifestSHA256 != installed.ManifestSHA256 {
		t.Fatalf("verify result: %+v", verified)
	}
	var ready registry.ReadinessReport
	runProcessDiscovery(t, binary, 0, &ready, "executors", "check", installed.Name, "--preflight=false")
	if !ready.OK || ready.CLIVersion == nil || !ready.CLIVersion.ProbeOK {
		t.Fatalf("readiness: %+v", ready)
	}
	target := writeResponseFile(t, "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(target, 0o700); err != nil {
		t.Fatal(err)
	}
	runProcessDiscovery(t, binary, 0, new(map[string]any), "instances", "create", "--name", "external", "--executor", installed.Name,
		"--instances-dir", instances, executorConfigArg(t, map[string]string{"scenario": "worktree_edit", "target_binary": target}))
	runProcessDiscovery(t, binary, 0, &ready, "instances", "check", "external", "--instances-dir", instances, "--preflight=false")
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	brokenDir := filepath.Join(plugins, "broken")
	if err := os.Mkdir(brokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeWorktreeFixtureFile(t, filepath.Join(brokenDir, "plugin.json"), "{")
	var version struct {
		DefaultPluginsDir     string   `json:"default_plugins_dir"`
		PluginProtocolVersion string   `json:"plugin_protocol_version"`
		Executors             []string `json:"executors"`
	}
	runProcessDiscovery(t, binary, 0, &version, "version")
	if version.PluginProtocolVersion != "cepp/v2" || version.DefaultPluginsDir != filepath.Join(os.Getenv("HOME"), ".csm", "plugins") ||
		!slices.Equal(version.Executors, []string{"fake", installed.Name}) {
		t.Fatalf("version discovery: %+v", version)
	}
	var help struct {
		ConfigSchema map[string]string `json:"config_schema"`
	}
	runProcessDiscovery(t, binary, 0, &help, "help", "--json")
	if help.ConfigSchema[installed.Name+".scenario"] != "string" {
		t.Fatalf("help omitted manifest schema: %+v", help)
	}
	var listed struct {
		Plugins []pluginInfo `json:"plugins"`
	}
	runProcessDiscovery(t, binary, 0, &listed, "plugins", "list")
	if len(listed.Plugins) != 2 || listed.Plugins[0].Name != "broken" || listed.Plugins[0].Valid || listed.Plugins[0].Error == "" ||
		listed.Plugins[1].Name != installed.Name || !listed.Plugins[1].Valid {
		t.Fatalf("plugin list did not isolate bad entry: %+v", listed)
	}
	runProcessDiscovery(t, binary, 0, new(pluginInfo), "plugins", "inspect", installed.Name)
	var executors struct{ Executors []executorListItem }
	runProcessDiscovery(t, binary, 0, &executors, "executors", "list")
	if len(executors.Executors) != 2 || executors.Executors[1].Source != "plugin" || !executors.Executors[1].EntryVerified || executors.Executors[1].Manifest == nil {
		t.Fatalf("executor list omitted static plugin information: %+v", executors)
	}
	var brief struct {
		Executors   []briefExecutor
		Diagnostics []pluginhost.Diagnostic `json:"plugin_diagnostics"`
	}
	runProcessDiscovery(t, binary, 0, &brief, "executors", "list", "--brief")
	if len(brief.Executors) != 2 || len(brief.Diagnostics) != 1 || brief.Diagnostics[0].Name != "broken" || brief.Executors[1].Name != installed.Name {
		t.Fatal("brief discovery lost a valid entry or diagnostic")
	}
	var instancesList struct{ Instances []instance.ListItem }
	runProcessDiscovery(t, binary, 0, &instancesList, "instances", "list", "--instances-dir", instances)
	if len(instancesList.Instances) != 1 || !instancesList.Instances[0].Valid {
		t.Fatalf("instance list: %+v", instancesList)
	}
	instanceFile := filepath.Join(instances, "external", "config.json")
	definition := readExecutorFile(t, instanceFile)
	var changed instance.Definition
	if err := json.Unmarshal(definition, &changed); err != nil {
		t.Fatal(err)
	}
	changed.ExecutorConfig = json.RawMessage(`{"scenario":4}`)
	invalidDefinition, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	writeWorktreeFixtureFile(t, instanceFile, string(invalidDefinition))
	runProcessDiscovery(t, binary, 0, &instancesList, "instances", "list", "--instances-dir", instances)
	if len(instancesList.Instances) != 1 || instancesList.Instances[0].Valid || !strings.Contains(instancesList.Instances[0].Error, "wrong JSON type") {
		t.Fatalf("static instance validation accepted wrong config type: %+v", instancesList)
	}
	writeWorktreeFixtureFile(t, instanceFile, string(definition))
	template := filepath.Join(t.TempDir(), "config.json")
	runProcessDiscovery(t, binary, 0, new(map[string]any), "config", "init", "--config", template)
	if data := readExecutorFile(t, template); !bytes.Contains(data, []byte(`"test-plugin"`)) {
		t.Fatalf("generated config omitted plugin defaults: %s", data)
	}
	assertWorktreeFixtureAbsent(t, marker)

	t.Run("dual pins and worktree resume", func(t *testing.T) {
		run := newProcessRun(t, binary)
		repo, base := initWorktreeFixtureRepo(t)
		paused := run.pauseBeforeTask(t, "--builder-instance", "external", "--instances-dir", instances, "--workspace", repo, "--workspace-mode=worktree")
		var public planView
		runProcessDiscovery(t, binary, 0, &public, "runs", "inspect", "--run-id", run.id)
		status := readPlanState(t, run.id).Requests["task"]
		if public.Bindings["task"].Plugin != status.BuilderPlugin.PluginVersion {
			t.Fatal("missing public version")
		}
		if status.BuilderPlugin.Name != installed.Name || status.BuilderPlugin.ManifestSHA256 != installed.ManifestSHA256 ||
			status.BuilderPlugin.BinarySHA256 != installed.Manifest.EntrySHA256 || status.BuilderCLIVersion.BinarySHA256 == "" ||
			status.BuilderCLIVersion.BinaryPath == status.BuilderPlugin.BinaryPath {
			t.Fatalf("independent plugin and CLI pins missing: %+v", status)
		}
		store, err := storage.New(run.stateDir, "csm-m01.4-v1")
		if err != nil {
			t.Fatal(err)
		}
		lock, err := store.LockRun(run.id)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		for _, args := range [][]string{{"plugins", "remove", installed.Name}, {"plugins", "install", "--from", source, "--upgrade"}} {
			var failure struct{ Error workflow.ErrorInfo }
			runProcessDiscovery(t, binary, 1, &failure, args...)
			if failure.Error.Code != "plugin_in_use" {
				t.Fatalf("active plugin was not protected: %+v", failure)
			}
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		before := run.files(t)
		manifestPath := filepath.Join(plugins, installed.Name, "plugin.json")
		for _, path := range []string{manifestPath, installed.EntryPath, target} {
			original := readExecutorFile(t, path)
			if err := os.WriteFile(path, append(slices.Clone(original), '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			result, code := run.resume(t, paused.Interrupt.InterruptID, "--resume-build")
			if path == target {
				assertRejectedRun(t, result, code, "executor_version_changed")
			} else {
				assertRejectedRun(t, result, code, "executor_plugin_changed")
				assertWorktreeFixtureAbsent(t, marker)
			}
			run.checkFiles(t, before)
			if err := os.WriteFile(path, original, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		result, code := run.resume(t, paused.Interrupt.InterruptID, "--resume-build")
		assertProcessTerminal(t, result, code, 0, workflow.StatusCompleted)
		s := readPlanState(t, run.id)
		if len(s.Attempts) != 1 || s.Attempts[0].Executor != installed.Name || s.Results["task"].Commit == base || s.Results["task"].Commit == "" {
			t.Fatal("missing plugin commit")
		}
		worktree := s.Trees[s.Results["task"].Source].Spec.WorktreePath
		if file := readExecutorFile(t, filepath.Join(worktree, "fixture-result.txt")); len(file) == 0 {
			t.Fatal("fixture file is empty")
		}
		assertWorktreeFixtureAbsent(t, filepath.Join(repo, "fixture-result.txt"))
	})

	t.Run("recover detects a detached lock holder", func(t *testing.T) {
		run := newProcessRun(t, binary)
		repo, _ := initWorktreeFixtureRepo(t)
		paused := run.pauseBeforeTask(t, "--builder-executor", installed.Name, "--workspace", repo, "--workspace-mode=worktree",
			`--executor-config={"scenario":"orphan_host_crash"}`)
		dir := filepath.Join(run.stateDir, run.id, "tasks", "task", "artifacts", "step-001-test-plugin")
		barrier := filepath.Join(dir, "helper.pid")
		cmd := exec.CommandContext(t.Context(), binary, run.resumeArgs(paused.Interrupt.InterruptID, "--resume-build")...)
		var pid int
		t.Cleanup(func() {
			if pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		})
		killRecoveryFixture(t, cmd, barrier, func(data []byte) bool {
			// The file can be visible before the helper has written its PID.
			readyPID, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || readyPID <= 1 {
				return false
			}
			pid = readyPID
			return true
		})
		var assessment storage.RecoveryAssessment
		args := []string{"runs", "recover", "--run-id", run.id}
		runProcessDiscovery(t, binary, 0, &assessment, args...)
		if !assessment.ResidualProcessActive || assessment.CanAbort || !slices.Equal(assessment.ResidualProcessSteps, []string{"step-001-test-plugin"}) {
			t.Fatalf("runs recover missed the CEPP orphan: %+v", assessment)
		}
		runProcessDiscovery(t, binary, 1, &assessment, append(slices.Clone(args), "--abort")...)
		if assessment.Error == nil || assessment.Error.Code != "residual_process_running" {
			t.Fatalf("orphan did not block recovery: %+v", assessment)
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		pid = 0
		waitForExecutorCondition(t, "orphan lock release", func() bool {
			held, err := executor.ProbeStepProcessLock(dir)
			return err == nil && !held
		})
		assessment = storage.RecoveryAssessment{}
		runProcessDiscovery(t, binary, 0, &assessment, append(slices.Clone(args), "--abort")...)
		if !assessment.CrashAborted || assessment.Status != workflow.StatusAborted {
			t.Fatalf("recovery after orphan exit: %+v", assessment)
		}
	})
	runProcessDiscovery(t, binary, 0, new(map[string]string), "plugins", "remove", installed.Name)
}

func newTestCLIRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	reg := builtins.NewRegistry()
	if err := reg.Register(teststub.Registration()); err != nil {
		t.Fatal(err)
	}
	return reg
}

func buildTestCLI(t *testing.T) string {
	t.Helper()
	return writeCLITestLauncher(t, "csm", "TestCLITestStubCLIProcess", "csm-test-cli", "")
}

func writeCLITestLauncher(t *testing.T, name, test, marker, prefix string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" + prefix + "export GORACE=\"${GORACE:+$GORACE }atexit_sleep_ms=0\"\nexec '" +
		strings.ReplaceAll(executable, "'", "'\\''") + "' -test.run=^" + test + "$ -- " + marker + " \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCLITestStubCLIProcess(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i >= 0 && len(os.Args) > i+1 && os.Args[i+1] == "csm-test-cli" {
		ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
		code := RunWithRegistry(ctx, newTestCLIRegistry(t), os.Args[i+2:], os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
}

func TestCompiledBinary(t *testing.T) {
	useEmptyCLIConfig(t)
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
			checkDiagnostics(t, stderr.String(), false, true)
		})
	}

	t.Run("SIGINT", func(t *testing.T) {
		run := newProcessRun(t, binary)
		active := startAtBuilder(t, binary, "run", "--run-id", run.id, "--task", "interrupt", `--executor-config={"scenario":"slow"}`)
		dir := filepath.Join(run.stateDir, run.id, "tasks", "task", "artifacts", "step-001-fake")
		waitForExecutorCondition(t, "fake execution lock", func() bool { held, e := executor.ProbeStepProcessLock(dir); return e == nil && held })
		if err := active.cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		<-active.done
		v := decodeResult(t, &active.stdout)
		checkOutcome(t, v, processExitCode(t, active.waitErr), 130, workflow.StatusCanceled, "canceled")
		if v.Error.Node != "task" {
			t.Fatal(v.Error)
		}
	})
}

func TestCleanCoreProductionBinary(t *testing.T) {
	binary := buildCSM(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_CONFIG", "")
	run := newProcessRun(t, binary)

	var version struct {
		StorageSchemaVersion int      `json:"storage_schema_version"`
		GraphVersion         string   `json:"graph_version"`
		SkillProtocolVersion string   `json:"skill_protocol_version"`
		Executors            []string `json:"executors"`
	}
	runProcessDiscovery(t, binary, 0, &version, "version")
	if version.StorageSchemaVersion != 18 || version.GraphVersion != "csm-static-v1" ||
		version.SkillProtocolVersion != "m01.6" || !slices.Equal(version.Executors, []string{"fake"}) {
		t.Fatalf("unexpected production version: %+v", version)
	}
	var listed struct {
		Executors []executorListItem `json:"executors"`
	}
	runProcessDiscovery(t, binary, 0, &listed, "executors", "list")
	if len(listed.Executors) != 1 || listed.Executors[0].Name != "fake" || !listed.Executors[0].Simulated {
		t.Fatalf("unexpected production executor list: %+v", listed)
	}

	removed := []string{"codex", "daphnis", "stub", "teststub", "testplugin"}
	checkClean := func(label string, data []byte) {
		t.Helper()
		if !json.Valid(data) {
			t.Fatalf("%s returned invalid JSON: %s", label, data)
		}
		for _, name := range removed {
			if bytes.Contains(bytes.ToLower(data), []byte(name)) {
				t.Errorf("%s exposes %q: %s", label, name, data)
			}
		}
	}
	for _, command := range [][]string{nil, {"run"}, {"executors", "check"}, {"instances", "create"}} {
		var help json.RawMessage
		runProcessDiscovery(t, binary, 0, &help, append([]string{"help", "--json"}, command...)...)
		checkClean(strings.Join(append([]string{"help"}, command...), " "), help)
	}
	var location configLocation
	runProcessDiscovery(t, binary, 0, &location, "config", "init")
	checkClean("config init", readExecutorFile(t, location.ConfigPath))

	workspace := t.TempDir()
	for _, name := range removed {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				args []string
				code string
			}{
				{[]string{"executors", "inspect", name}, "unknown_executor"},
				{[]string{"executors", "check", name}, "unknown_executor"},
				{[]string{"instances", "create", "--name", name, "--executor", name}, "invalid_arguments"},
				{[]string{"instances", "create", "--name", name, "--executor", "fake", "--" + name + "-bin", "/unused"}, "invalid_arguments"},
				{[]string{"run", "--task", "Fixture", "--run-id", run.id, "--workspace", workspace, "--builder-executor", name}, "invalid_request"},
				{[]string{"run", "--task", "Fixture", "--run-id", run.id, "--builder-executor", "fake", "--" + name + "-bin", "/unused"}, "invalid_arguments"},
			} {
				var failure struct{ Error *workflow.ErrorInfo }
				runProcessDiscovery(t, binary, 1, &failure, tc.args...)
				if failure.Error == nil || failure.Error.Code != tc.code {
					t.Errorf("csm %v returned %+v, want %s", tc.args, failure.Error, tc.code)
				}
			}
			config := writeResponseFile(t, fmt.Sprintf(`{%q: {}}`, name))
			var validation struct {
				Valid  bool
				Errors []string
			}
			runProcessDiscovery(t, binary, 1, &validation, "config", "validate", "--config", config)
			if validation.Valid || len(validation.Errors) != 1 || !strings.Contains(validation.Errors[0], "unknown field") {
				t.Fatalf("config validate accepted or misreported %q: %+v", name, validation)
			}
			assertWorktreeFixtureAbsent(t, filepath.Join(run.stateDir, run.id))
		})
	}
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
	checkDiagnostics(t, stderr.String(), false, false)
	return decodeResult(t, &stdout), code
}

func checkDiagnostics(t *testing.T, stderr string, wantLogs, allowSonicWarning bool) {
	t.Helper()
	checkDiagnosticPrefix(t, stderr, "[MOCK] ", wantLogs, allowSonicWarning)
}

func checkDiagnosticPrefix(t *testing.T, stderr, prefix string, wantLogs, allowSonicWarning bool) {
	t.Helper()
	logs := 0
	for _, line := range strings.Split(strings.TrimSuffix(stderr, "\n"), "\n") {
		switch {
		case line == "":
		case strings.HasPrefix(line, prefix):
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
	names := []string{"ok", "status"}
	if fields["graph_version"] != nil {
		names = append(names, "storage_schema_version", "run_id", "revision", "bindings", "attempts", "results", "usage_summary", "plan", "graph_status")
	} else {
		names = append(names, "error")
	}
	for _, name := range names {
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

func checkOutcome(t *testing.T, v workflow.RunResult, code, want int, status workflow.Status, err string) {
	t.Helper()
	if code != want || v.Status != status || v.OK != (status == workflow.StatusCompleted) || err != "" && (v.Error == nil || v.Error.Code != err) {
		t.Fatalf("exit=%d status=%s ok=%v error=%+v, want %d %s %s", code, v.Status, v.OK, v.Error, want, status, err)
	}
}

func assertProcessTerminal(t *testing.T, v workflow.RunResult, code, want int, status workflow.Status) {
	t.Helper()
	checkOutcome(t, v, code, want, status, "")
	if v.Interrupt != nil {
		t.Fatalf("terminal with interrupt: %+v", v.Interrupt)
	}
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
	return graphProcess(t, run.binary, args...)
}

func (run processRun) pauseBeforeTask(t *testing.T, flags ...string) workflow.RunResult {
	t.Helper()
	result, code := run.run(t, append([]string{"--start-paused"}, flags...)...)
	assertPinned(t, result, code)
	return result
}

func (run processRun) resumeArgs(id string, flags ...string) []string {
	return append([]string{"resume", "--run-id", run.id, "--interrupt-id", id}, flags...)
}

func (run processRun) resume(t *testing.T, id string, flags ...string) (workflow.RunResult, int) {
	t.Helper()
	return graphProcess(t, run.binary, run.resumeArgs(id, flags...)...)
}

func (run processRun) files(t *testing.T) map[string]string {
	t.Helper()
	return treeSnapshot(t, filepath.Join(run.stateDir, run.id))
}

func (run processRun) checkFiles(t *testing.T, before map[string]string) {
	t.Helper()
	if !reflect.DeepEqual(before, run.files(t)) {
		t.Fatal("rejected command changed run files")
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
	var stderr bytes.Buffer
	active := &runningCSM{cmd: exec.CommandContext(ctx, binary, args...), done: make(chan struct{})}
	active.cmd.Stdout, active.cmd.Stderr = &active.stdout, &stderr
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
	return active
}

func assertIntent(t *testing.T, run processRun, workspace, dir, id string, seq int, mode workflow.ExecutionMode, action workflow.SessionAction, secret string) {
	t.Helper()
	assertExecutorFileMode(t, dir, 0o700)
	path := filepath.Join(dir, "intent.json")
	assertExecutorFileMode(t, path, 0o600)
	data := readExecutorFile(t, path)
	var intent struct {
		RunID         string                 `json:"run_id"`
		StepID        string                 `json:"step_id"`
		StepSeq       int                    `json:"step_seq"`
		Executor      string                 `json:"executor"`
		Workspace     string                 `json:"workspace"`
		ExecutionMode workflow.ExecutionMode `json:"execution_mode"`
		SessionAction workflow.SessionAction `json:"session_action"`
		SessionEnvID  string                 `json:"session_env_id"`
		CreatedAt     time.Time              `json:"created_at"`
	}
	if err := json.Unmarshal(data, &intent); err != nil {
		t.Fatal(err)
	}
	if _, ok := workflow.ParseSessionEnvID(intent.SessionEnvID); !ok {
		t.Fatalf("invalid session environment in intent: %+v", intent)
	}
	assertExecutorFileMode(t, filepath.Join(dir, "tmp"), 0o700)
	if intent.RunID != run.id || intent.StepID != id || intent.StepSeq != seq || intent.Executor != "fake" ||
		intent.Workspace != workspace || intent.ExecutionMode != mode || intent.SessionAction != action ||
		intent.CreatedAt.IsZero() || secret != "" && bytes.Contains(data, []byte(secret)) ||
		bytes.Contains(data, []byte("CSM_FAKE_TEST_TOKEN")) {
		t.Fatalf("invalid executor intent for step %s", id)
	}
}

func readExecutorArtifacts(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		if entry.Name() == "tmp" && entry.IsDir() {
			path := filepath.Join(dir, entry.Name())
			assertExecutorFileMode(t, path, 0o700)
			contents, err := os.ReadDir(path)
			if err != nil || len(contents) != 0 {
				t.Fatalf("expected empty Fake Executor temp directory: %v, %v", contents, err)
			}
			continue
		}
		files[entry.Name()] = readExecutorFile(t, filepath.Join(dir, entry.Name()))
	}
	return files
}

func readExecutorFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertExecutorFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != want {
		t.Fatalf("expected mode %o for %s: %v, %v", want, path, info, err)
	}
}

func waitForExecutorCondition(t *testing.T, description string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const fakeStubVersionBranch = "if [ \"$1\" = --version ]; then printf '%s\\n' 'stub 1.0.0'; exit 0; fi\n"

func cliFakeStub(t *testing.T) string {
	t.Helper()
	return writeCLITestLauncher(t, "stub", "TestCLIControlledStubProcess", "csm-p4", fakeStubVersionBranch)
}

func fixtureArg(t *testing.T, args []string, name string) string {
	t.Helper()
	i := slices.Index(args, name)
	if i < 0 || i+1 == len(args) {
		t.Fatalf("missing value for %s in %q", name, args)
	}
	return args[i+1]
}

func TestCLIControlledStubProcess(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || len(os.Args) <= i+1 || os.Args[i+1] != "csm-p4" {
		return
	}
	args := os.Args[i+2:]
	home, tmp := os.Getenv("STUB_HOME"), os.Getenv("TMPDIR")
	if home == "" || tmp == "" || os.Getenv("HTTPS_PROXY") != "http://proxy.invalid:8888" ||
		os.Getenv("https_proxy") != "http://proxy.invalid:8888" || os.Getenv("NO_PROXY") != "internal.invalid" {
		t.Fatal("persisted proxy environment was not restored")
	}
	if !slices.Contains(args, "--network-access=false") || !slices.Contains(args, "--project-docs=false") {
		t.Fatalf("missing network or project documentation setting: %q", args)
	}
	for flag, want := range map[string]string{
		"--sandbox": "workspace-write", "--approval": "never", "--model": "offline-model", "--effort": "high",
	} {
		if value := fixtureArg(t, args, flag); value != want {
			t.Fatalf("%s = %q, want %q", flag, value, want)
		}
	}
	assertExecutorFileMode(t, filepath.Join(home, "auth.json"), 0o600)
	schema := fixtureArg(t, args, "--output-schema")
	assertExecutorFileMode(t, schema, 0o600)
	session := filepath.Join(os.Getenv("STUB_SESSION_DIR"), "session")
	if slices.Contains(args, "--session") {
		if id := fixtureArg(t, args, "--session"); id != "cli-offline-thread" {
			t.Fatalf("incorrect session ID: %q", id)
		}
		if _, err := os.Stat(session); err != nil {
			var auth struct {
				Tokens struct {
					AccessToken string `json:"access_token"`
				} `json:"tokens"`
			}
			if err := json.Unmarshal(readExecutorFile(t, filepath.Join(home, "auth.json")), &auth); err != nil || auth.Tokens.AccessToken == "" {
				t.Fatalf("missing staged auth secret: %v", err)
			}
			os.Stderr.WriteString("session is missing: " + auth.Tokens.AccessToken + "\n")
			os.Exit(44)
		}
	} else if err := os.WriteFile(session, []byte("persisted"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := fixtureArg(t, args, "--output")
	report := json.RawMessage(`{"status":"completed","summary":"offline stub execution","files_changed":[],"commands_run":[],"risks_or_notes":[],"error_type":null,"error_detail":null}`)
	if err := executor.ValidateStructuredOutput(readExecutorFile(t, schema), report); err != nil {
		t.Fatalf("fixture did not receive the Builder adapter's output schema: %v", err)
	}
	if err := os.WriteFile(output, report, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString(`{"type":"session.started","session_id":"cli-offline-thread"}
{"type":"output.delta","message":"fixture output"}
{"type":"usage","usage":{"input_tokens":120,"cached_input_tokens":30,"output_tokens":15,"reasoning_output_tokens":5}}
{"type":"usage","usage":{"input_tokens":120,"cached_input_tokens":30,"output_tokens":15,"reasoning_output_tokens":5}}
{"type":"turn.completed","usage":{"input_tokens":15,"cached_input_tokens":5,"output_tokens":3,"reasoning_output_tokens":2}}
`)
	os.Exit(0)
}

func executorConfigArg(t *testing.T, config any) string {
	t.Helper()
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return "--executor-config=" + string(raw)
}

func stubRunConfigArg(t *testing.T, binary string) string {
	t.Helper()
	return executorConfigArg(t, map[string]any{"binary_path": binary, "preflight_enabled": false})
}

type stubConfigFixture struct {
	InstanceName       string               `json:"instance_name,omitempty"`
	BinaryPath         string               `json:"binary_path,omitempty"`
	AuthSource         string               `json:"auth_source,omitempty"`
	Proxy              executor.ProxyConfig `json:"proxy,omitzero"`
	PreflightEnabled   bool                 `json:"preflight_enabled"`
	PreflightTimeoutMs int64                `json:"preflight_timeout_ms"`
	AllowProjectDocs   bool                 `json:"allow_project_docs"`
}

type stubRuntimeFixture struct {
	DefaultModel  string            `json:"default_model"`
	DefaultEffort string            `json:"default_effort"`
	Stub          stubConfigFixture `json:"stub"`
}

func TestRuntimeConfigPrecedenceAndRejection(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_CONFIG", writeResponseFile(t, `{"default_model":"env-model","stub":{"preflight_enabled":false}}`))
	explicit := writeResponseFile(t, `{"default_model":"explicit-model","stub":{"proxy":{"https_proxy":"http://explicit.invalid"},"preflight_timeout_ms":350}}`)
	app := application{registry: newTestCLIRegistry(t)}
	root := commandTree()
	reg, _ := app.registry.Lookup("stub")
	effective := func(args ...string) (stubConfigFixture, instance.Policy) {
		t.Helper()
		flags := root.child("run").newFlagSet()
		if err := flags.Parse(args); err != nil {
			t.Fatal(err)
		}
		cfg, _, err := app.loadRuntimeConfig(flags)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := cfg.executorConfig(reg, nil, flags)
		if err != nil {
			t.Fatal(err)
		}
		var doc stubConfigFixture
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		policy, err := applyExecutorPolicyFlags(flags, instance.Policy{Model: cfg.DefaultModel}, "builder-")
		if err != nil {
			t.Fatal(err)
		}
		return doc, policy
	}
	cfg, policy := effective("--config", explicit, "--builder-model=flag-model", "--executor-config", writeResponseFile(t, `{"preflight_enabled":false,"allow_project_docs":false}`))
	if policy.Model != "flag-model" || cfg.Proxy.HTTPSProxy != "http://explicit.invalid" ||
		cfg.PreflightEnabled || cfg.AllowProjectDocs || cfg.PreflightTimeoutMs != 350 {
		t.Fatalf("configuration precedence: %+v, %+v", cfg, policy)
	}
	cfg, policy = effective()
	if policy.Model != "env-model" || cfg.PreflightEnabled || !cfg.AllowProjectDocs {
		t.Fatalf("environment config: %+v, %+v", cfg, policy)
	}
	for _, data := range []string{`{"stub":`, `{"stub":{"proxy":{"https_proxy":"http://user:password-fixture@proxy.invalid"}}}`,
		`{"stub":{"api_key":"password-fixture"}}`} {
		t.Setenv("CSM_CONFIG", writeResponseFile(t, data))
		cfg, _, err := app.loadRuntimeConfig(root.child("run").newFlagSet())
		if err == nil {
			_, err = cfg.executorConfig(reg, nil, nil)
		}
		if err == nil || strings.Contains(err.Error(), "password-fixture") {
			t.Fatalf("invalid config exposed credentials or was accepted: %v", err)
		}
	}
}

func TestCLIExecutorDiscovery(t *testing.T) {
	reg := newTestCLIRegistry(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CSM_CONFIG", "")
	t.Setenv("STUB_API_KEY", "discovery-api-secret")
	workspace := t.TempDir()
	binary := filepath.Join(workspace, "stub")
	sentinel := []byte("#!/bin/sh\nprintf launched > \"$0.launched\"\nexit 1\n")
	if err := os.WriteFile(binary, sentinel, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", workspace)
	authFile := writeResponseFile(t, `{"tokens":{"access_token":"discovery-oauth-secret"}}`)
	config := writeResponseFile(t, fmt.Sprintf(
		`{"default_model":"offline-model","stub":{"binary_path":%q,"auth_source":%q,"proxy":{"https_proxy":"http://proxy.invalid:8080"}}}`,
		binary, authFile))

	var listed struct {
		Executors []struct {
			executorListItem
			Roles json.RawMessage `json:"roles"`
		} `json:"executors"`
		LiveAuthVerified *bool  `json:"live_auth_verified"`
		Note             string `json:"note"`
	}
	readDiscoveryWithRegistry(t, reg, 0, &listed, "executors", "list", "--config", config)
	wantNames := reg.Names()
	listedNames := make([]string, 0, len(listed.Executors))
	byName := make(map[string]executorListItem, len(listed.Executors))
	for _, item := range listed.Executors {
		listedNames = append(listedNames, item.Name)
		byName[item.Name] = item.executorListItem
	}
	if !slices.Equal(listedNames, wantNames) || listed.LiveAuthVerified == nil || *listed.LiveAuthVerified || listed.Note == "" {
		t.Fatalf("executor list: %+v (want names %v)", listed, wantNames)
	}
	for _, item := range listed.Executors {
		entry, ok := reg.Lookup(item.Name)
		if !ok || item.Summary == "" || item.Simulated != entry.Simulated ||
			item.Roles != nil || item.Capabilities != entry.Capabilities ||
			item.DefaultSandboxMode != entry.SecurityDefaults.SandboxMode ||
			item.DefaultNetworkIsolated != entry.SecurityDefaults.NetworkIsolated {
			t.Fatalf("executor list entry %q inconsistent with registry: %+v", item.Name, item)
		}
	}
	stubItem, okStub := byName["stub"]
	fakeItem, okFake := byName["fake"]
	if !okStub || stubItem.Simulated ||
		!stubItem.BinaryAvailable || stubItem.BinaryPath != binary || !stubItem.DefaultNetworkIsolated ||
		stubItem.DefaultSandboxMode != "workspace-write" || !stubItem.Capabilities.SessionResume {
		t.Fatalf("Stub list entry: %+v", stubItem)
	}
	if !okFake || !fakeItem.Simulated || !fakeItem.BinaryAvailable ||
		fakeItem.DefaultSandboxMode != "none" || fakeItem.DefaultNetworkIsolated {
		t.Fatalf("Fake list entry: %+v", fakeItem)
	}

	var stubInfo, fakeInfo struct {
		executorInspection
		Roles json.RawMessage `json:"roles"`
	}
	readDiscoveryWithRegistry(t, reg, 0, &stubInfo, "executors", "inspect", "stub", "--config", config)
	auth := stubInfo.AuthPrerequisites
	if stubInfo.Name != "stub" || stubInfo.Simulated || !stubInfo.Binary.Available || stubInfo.Roles != nil ||
		stubInfo.Binary.ResolvedPath != binary || stubInfo.Binary.Source != "config" ||
		!slices.Equal(stubInfo.VersionSupport.VerifiedVersions, []string{"1.0.0"}) ||
		!auth.LocalPrerequisitesMet || auth.ResolvedMode != registry.AuthFile || auth.EnvAPIKeySet || !auth.AuthFilePresent || auth.AuthFilePath != authFile ||
		auth.LiveAuthVerified || !strings.Contains(auth.Note, "token validity") ||
		stubInfo.SecurityBoundaryDefaults.ApprovalMode != "never" ||
		!slices.Contains(stubInfo.SupportedConfigKeys, "stub.proxy.https_proxy") ||
		!slices.ContainsFunc(stubInfo.SupportedFlags, func(spec FlagSpec) bool { return spec.Name == "executor-config" }) ||
		len(stubInfo.UnsupportedPolicies) == 0 {
		t.Fatalf("Stub inspect response: %+v", stubInfo)
	}
	effective, ok := stubInfo.EffectiveConfig.(map[string]any)
	if !ok || effective["default_model"] != "offline-model" {
		t.Fatalf("Stub effective configuration: %+v", stubInfo.EffectiveConfig)
	}
	readDiscoveryWithRegistry(t, reg, 0, &stubInfo, "executors", "inspect", "stub")
	if stubInfo.Binary.Source != "path" || stubInfo.Binary.ResolvedPath != binary {
		t.Fatalf("PATH binary lookup: %+v", stubInfo.Binary)
	}

	readDiscoveryWithRegistry(t, reg, 0, &fakeInfo, "executors", "inspect", "--config", config, "fake")
	if !fakeInfo.Simulated || fakeInfo.Binary.Source != "built_in" || !fakeInfo.AuthPrerequisites.LocalPrerequisitesMet || fakeInfo.Roles != nil ||
		fakeInfo.AuthPrerequisites.LiveAuthVerified || !slices.Contains(fakeInfo.SupportedConfigKeys, "fake.scenario") ||
		!slices.Equal(fakeInfo.SupportedFlags, stubInfo.SupportedFlags) {
		t.Fatalf("Fake inspect response: %+v", fakeInfo)
	}
	var unknown struct {
		Error workflow.ErrorInfo `json:"error"`
	}
	readDiscoveryWithRegistry(t, reg, 1, &unknown, "executors", "inspect", "absent")
	if unknown.Error.Code != "unknown_executor" {
		t.Fatalf("unknown executor: %+v", unknown)
	}
	instances := filepath.Join(t.TempDir(), "instances")
	readDiscoveryWithRegistry(t, reg, 0, new(map[string]any), "instances", "create", "--name", "fixture", "--executor", "stub",
		executorConfigArg(t, map[string]string{"binary_path": binary}), "--instances-dir", instances)
	var instanceInfo struct {
		instanceInspection
		Roles json.RawMessage `json:"roles"`
	}
	readDiscoveryWithRegistry(t, reg, 0, &instanceInfo, "instances", "inspect", "fixture", "--instances-dir", instances)
	if instanceInfo.Binary.ResolvedPath != binary || !reflect.DeepEqual(instanceInfo.VersionSupport, stubInfo.VersionSupport) ||
		instanceInfo.SchemaVersion != 3 || instanceInfo.Roles != nil {
		t.Fatalf("instance inspect response: %+v", instanceInfo)
	}
	var instancesList struct {
		Instances []struct {
			instance.ListItem
			Roles json.RawMessage `json:"roles"`
		} `json:"instances"`
	}
	readDiscoveryWithRegistry(t, reg, 0, &instancesList, "instances", "list", "--instances-dir", instances)
	if len(instancesList.Instances) != 1 || !instancesList.Instances[0].Valid || instancesList.Instances[0].Roles != nil {
		t.Fatalf("instance listing exposed role metadata or omitted the instance: %+v", instancesList)
	}
	readDiscoveryWithRegistry(t, reg, 0, new(map[string]any), "version")
	readDiscoveryWithRegistry(t, reg, 0, new(map[string]any), "help", "--json")
	if _, err := os.Stat(binary + ".launched"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("discovery launched the controlled binary or marker lookup failed: %v", err)
	}

	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"+fakeStubVersionBranch+"exit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	paused, code := runWithTestRegistry(t, reg, "run", "--run-id", "inspect-fixture", "--task", "Fixture",
		"--start-paused", "--builder-executor", "stub", executorConfigArg(t, map[string]string{"binary_path": binary}), "--workspace", workspace, "--workspace-mode=direct")
	assertPinned(t, paused, code)
	if err := os.WriteFile(binary, sentinel, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{{"status"}, {"runs", "inspect"}} {
		var status planView
		readDiscoveryWithRegistry(t, reg, 0, &status, append(command, "--run-id", paused.RunID)...)
		if status.Bindings["task"].CLI != "1.0.0" || readPlanState(t, paused.RunID).Requests["task"].BuilderCLIVersion.BinarySHA256 == "" {
			t.Fatalf("missing version pin in %v: %+v", command, status.Bindings)
		}
	}
	readDiscoveryWithRegistry(t, reg, 0, new(storage.RunListResult), "runs", "list")
	if _, err := os.Stat(binary + ".launched"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run discovery launched the controlled binary or marker lookup failed: %v", err)
	}
}

func TestCLIExecutorReadiness(t *testing.T) {
	reg := newTestCLIRegistry(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_CONFIG", "")
	t.Setenv("STUB_API_KEY", "")
	workspace := t.TempDir()
	binary := filepath.Join(workspace, "stub-fixture")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"+fakeStubVersionBranch+"if [ \"$1\" = --preflight ]; then printf 'fixture preflight rejected\\n' >&2; exit 1; fi\n"+
		"printf launched > \"$0.launched\"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	authFile := writeResponseFile(t, `{"STUB_API_KEY":"discovery-oauth-secret"}`)
	for _, tc := range []struct {
		name      string
		args      []string
		code      int
		failed    []string
		skipped   []string
		workspace bool
	}{
		{
			name: "stub", args: []string{"stub", "--workspace", workspace, "--timeout", "2s", executorConfigArg(t, map[string]any{
				"binary_path": binary, "auth_source": authFile, "preflight_enabled": false, "preflight_timeout_ms": 500,
				"proxy": executor.ProxyConfig{
					HTTPProxy: "http://proxy.invalid", HTTPSProxy: "http://proxy.invalid",
					ALLProxy: "socks5://proxy.invalid", NOProxy: "localhost",
				},
			})},
			skipped: []string{"preflight"}, workspace: true,
		},
		{
			name: "fake", args: []string{"fake"},
			skipped: []string{"proxy", "preflight"},
		},
		{
			name: "missing_binary_and_credentials", code: 1,
			args:   []string{"stub", stubRunConfigArg(t, binary+".missing"), "--auth-mode", "env_var", "--auth-env-var", "STUB_API_KEY"},
			failed: []string{"binary", "auth_prerequisites"}, skipped: []string{"cli_version", "preflight"},
		},
		{
			name: "bad_config", code: 1,
			args:   []string{"stub", "--config", writeResponseFile(t, `{"stub":{"key":"discovery-config-secret"}}`)},
			failed: []string{"config"}, skipped: []string{"binary", "cli_version", "auth_prerequisites", "proxy", "preflight"},
		},
		{
			name: "bad_proxy", code: 1,
			args:   []string{"stub", `--executor-config={"proxy":{"https_proxy":"https://secret:discovery-proxy-secret@proxy.invalid"}}`},
			failed: []string{"config", "proxy"}, skipped: []string{"binary", "cli_version", "auth_prerequisites", "preflight"},
		},
		{
			name: "unusable_workspace", code: 1,
			args:   []string{"stub", "--workspace", "/", executorConfigArg(t, map[string]any{"binary_path": binary, "auth_source": authFile, "preflight_enabled": false})},
			failed: []string{"workspace"}, skipped: []string{"preflight"}, workspace: true,
		},
		{
			name: "explicit_preflight", code: 1,
			args:   []string{"stub", executorConfigArg(t, map[string]any{"binary_path": binary, "auth_source": authFile, "preflight_enabled": true}), "--workspace", workspace, "--preflight"},
			failed: []string{"preflight"}, workspace: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var report registry.ReadinessReport
			readDiscoveryWithRegistry(t, reg, tc.code, &report, append([]string{"executors", "check"}, tc.args...)...)
			if report.OK != (tc.code == 0) || report.Executor != tc.args[0] || report.LiveAuthVerified {
				t.Fatalf("readiness outcome: %+v", report)
			}
			names := []string{"config", "binary", "cli_version", "auth_prerequisites", "proxy"}
			if tc.workspace {
				names = append(names, "workspace")
			}
			names = append(names, "preflight")
			if len(report.Checks) != len(names) {
				t.Fatalf("unexpected checks: %+v", report.Checks)
			}
			if slices.Contains(tc.skipped, "cli_version") {
				if report.CLIVersion != nil {
					t.Fatalf("version probed despite failed prerequisites: %+v", report.CLIVersion)
				}
			} else if report.CLIVersion == nil || report.CLIVersion.Status != registry.CompatibilityVerified {
				t.Fatalf("expected a verified CLI version: %+v", report.CLIVersion)
			}
			for i, check := range report.Checks {
				failed := slices.Contains(tc.failed, check.Name)
				skipped := slices.Contains(tc.skipped, check.Name)
				if check.Name != names[i] || check.Skipped != skipped || check.OK == failed ||
					check.Message == "" || (failed && check.Hint == "") {
					t.Errorf("unexpected %s check: %+v", names[i], check)
				}
				if tc.name == "explicit_preflight" && check.Name == "preflight" && !strings.Contains(check.Message, "fixture preflight rejected") {
					t.Errorf("expected the fixture preflight to run: %+v", check)
				}
			}
		})
	}
	if _, err := os.Stat(binary + ".launched"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readiness invoked the Builder instead of its readiness commands: %v", err)
	}
}

const successfulStubVersionFixtureBuild = `
/bin/cat >/dev/null
while [ "$#" -ne 0 ]; do
	if [ "$1" = "--output" ]; then
		printf '%s\n' '{"status":"completed","summary":"offline compatibility fixture","files_changed":[],"commands_run":[],"risks_or_notes":[],"error_type":null,"error_detail":null}' > "$2"
		break
	fi
	shift
done
printf '%s\n' '{"type":"session.started","session_id":"version-fixture"}' '{"type":"turn.completed"}'
`

func writeVersionFixture(t *testing.T, path, output string, probeExit int, builder string) {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
set -e
if [ "${1:-}" = --version ]; then
	printf 'probe\n' >> "$0.probes"
	printf '%%s\n' '%s'
	exit %d
fi
printf 'builder\n' >> "$0.builders"
%s
`, strings.ReplaceAll(output, "'", "'\\''"), probeExit, builder)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

func newVersionFixtureRun(t *testing.T) processRun {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_CONFIG", "")
	t.Setenv("STUB_API_KEY", "version-probe-fixture")
	return newProcessRun(t, "")
}

func runWithTestRegistry(t *testing.T, reg *registry.Registry, args ...string) (workflow.RunResult, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := RunWithRegistry(t.Context(), reg, args, &stdout, &stderr)
	return decodeResult(t, &stdout), code
}

func stubRegistryWithIncompatibleVersion(t *testing.T) *registry.Registry {
	t.Helper()
	stub := teststub.Registration()
	support := stub.VersionSupport
	support.IncompatibleVersions = []string{"0.9.0"}
	probe := stub.ProbeVersion
	stub.VersionSupport = support
	stub.ProbeVersion = func(ctx context.Context, raw json.RawMessage) registry.CLIVersionReport {
		return registry.EvaluateCompatibility(support, probe(ctx, raw))
	}
	reg := builtins.NewRegistry()
	if err := reg.Register(stub); err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestCLIRunVersionGate(t *testing.T) {
	for _, tc := range []struct {
		name, adapter, output, wantError string
		probeExit                        int
		allow                            bool
	}{
		{"unknown release", "stub", "stub 1.1.0", "executor_version_unverified", 0, false},
		{"unknown prerelease", "stub", "stub 1.3.0-alpha.17", "executor_version_unverified", 0, false},
		{"explicit authorization", "stub", "stub 1.3.0-alpha.17", "", 0, true},
		{"verified with flag", "stub", "stub 1.0.0", "", 0, true},
		{"explicitly incompatible", "stub", "stub 0.9.0", "executor_version_incompatible", 0, true},
		{"failed command", "stub", "stub 1.0.0", "executor_version_probe_failed", 1, true},
		{"malformed version", "stub", "stub development", "executor_version_probe_failed", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newVersionFixtureRun(t)
			path := filepath.Join(t.TempDir(), tc.adapter)
			writeVersionFixture(t, path, tc.output, tc.probeExit, successfulStubVersionFixtureBuild)
			reg := newTestCLIRegistry(t)
			if tc.wantError == "executor_version_incompatible" {
				reg = stubRegistryWithIncompatibleVersion(t)
			}
			base := []string{"run", "--task", "Fixture", "--start-paused", "--builder-executor", tc.adapter,
				stubRunConfigArg(t, path), "--workspace", t.TempDir(), "--workspace-mode=direct"}
			args := append(slices.Clone(base), "--run-id", run.id)
			if tc.allow {
				args = append(args, "--allow-unverified-cli")
			}
			result, code := runWithTestRegistry(t, reg, args...)
			if tc.wantError != "" {
				assertRejectedRun(t, result, code, tc.wantError)
				if _, err := os.Stat(filepath.Join(run.stateDir, run.id)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("rejected run reserved a run directory: %v", err)
				}
				if _, err := os.Stat(path + ".builders"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("rejected run invoked Builder: %v", err)
				}
				return
			}
			assertPinned(t, result, code)
			var status statusResult
			readDiscoveryWithRegistry(t, reg, 0, &status, "status", "--run-id", run.id)
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				t.Fatal(err)
			}
			pin := readPlanState(t, run.id).Requests["task"].BuilderCLIVersion
			wantVersion := strings.Fields(tc.output)[1]
			unknown := wantVersion != "1.0.0"
			wantStatus := registry.CompatibilityVerified
			if unknown {
				wantStatus = registry.CompatibilityUnknown
			}
			if pin.BinaryPath != resolved || pin.BinarySHA256 != fmt.Sprintf("%x", sha256.Sum256(readExecutorFile(t, path))) ||
				pin.Raw != tc.output || pin.Normalized != wantVersion || pin.Status != wantStatus || pin.UnverifiedAllowed != unknown {
				t.Fatalf("incorrect version pin: %+v", pin)
			}
			if unknown {
				fresh, code := runWithTestRegistry(t, reg, append(base, "--run-id", "fresh-run")...)
				assertRejectedRun(t, fresh, code, "executor_version_unverified")
				done, code := runWithTestRegistry(t, reg, run.resumeArgs(result.Interrupt.InterruptID, "--resume-build")...)
				assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)
			}
		})
	}
}

func TestCLIBuilderResumeRejectsChangedVersionBeforeMarkRunning(t *testing.T) {
	for _, tc := range []struct {
		name, decision, initialVersion, currentOutput, wantError string
	}{
		{"planner version changed with authorized unknown", "", "1.1.0", "stub 1.2.0", "executor_version_changed"},
		{"planner digest changed", "", "1.0.0", "stub 1.0.0", "executor_version_changed"},
		{"planner rejected incompatible", "", "1.0.0", "stub 0.9.0", "executor_version_incompatible"},
		{"planner rejected malformed probe", "", "1.0.0", "stub development", "executor_version_probe_failed"},
		{"revise rejects changed digest", "revise", "1.0.0", "stub 1.0.0", "executor_version_changed"},
		{"replan rejects changed version", "replan", "1.0.0", "stub 1.1.0", "executor_version_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newVersionFixtureRun(t)
			reg := stubRegistryWithIncompatibleVersion(t)
			path := filepath.Join(t.TempDir(), "stub")
			writeVersionFixture(t, path, "stub "+tc.initialVersion, 0, successfulStubVersionFixtureBuild)
			args := []string{"run", "--task", "Fixture", "--run-id", run.id, "--builder-executor", "stub",
				stubRunConfigArg(t, path), "--workspace", t.TempDir(), "--workspace-mode=direct"}
			kind, reply := workflow.InterruptPlanRequired, []string{"--resume-build"}
			if tc.decision == "" {
				args = append(args, "--start-paused")
			} else {
				repo, _ := initWorktreeFixtureRepo(t)
				args = append(args, "--workspace", repo, "--workspace-mode=worktree", "--verify-cmd=true")
				kind, reply = workflow.InterruptReviewRequired, []string{"--decision", tc.decision, "--summary", "Review fixture", "--feedback", "Try again"}
			}
			if tc.initialVersion != "1.0.0" {
				args = append(args, "--allow-unverified-cli")
			}
			paused, code := runWithTestRegistry(t, reg, args...)
			if kind == workflow.InterruptPlanRequired {
				assertPinned(t, paused, code)
			} else {
				assertReview(t, paused, code, 1, 0)
			}
			prior := readPlanState(t, run.id)
			_ = prior
			if tc.decision == "revise" {
				reply = append(reply, "--target", "task")
			}
			if tc.decision == "replan" {
				reply = append(reply, "--plan-file", updatedPlan(t, prior))
			}
			before := run.files(t)
			writeVersionFixture(t, path, tc.currentOutput, 0, "# Replacement with different bytes.\nexit 92")
			if tc.initialVersion != "1.0.0" {
				rejected, code := runWithTestRegistry(t, reg, run.resumeArgs(paused.Interrupt.InterruptID, append(slices.Clone(reply), "--allow-unverified-cli")...)...)
				assertRejectedRun(t, rejected, code, "invalid_arguments")
				run.checkFiles(t, before)
			}
			rejected, code := runWithTestRegistry(t, reg, run.resumeArgs(paused.Interrupt.InterruptID, reply...)...)
			assertRejectedRun(t, rejected, code, tc.wantError)
			run.checkFiles(t, before)
			if tc.decision == "" {
				if _, err := os.Stat(path + ".builders"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("rejected resume invoked Builder: %v", err)
				}
			} else if got := string(readExecutorFile(t, path+".builders")); got != "builder\n" {
				t.Fatalf("rejected resume invoked Builder: %q", got)
			}
		})
	}
}

func TestCLIApproveAndAbortResumeWithoutVersionProbe(t *testing.T) {
	for _, tc := range []struct {
		name    string
		approve bool
		remove  bool
	}{
		{"approve missing binary", true, true},
		{"approve upgraded binary", true, false},
		{"abort missing binary", false, true},
		{"abort upgraded binary", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newVersionFixtureRun(t)
			reg := newTestCLIRegistry(t)
			path := filepath.Join(t.TempDir(), "stub")
			writeVersionFixture(t, path, "stub 1.0.0", 0, successfulStubVersionFixtureBuild)
			args := []string{"run", "--task", "Fixture", "--run-id", run.id, "--builder-executor", "stub",
				stubRunConfigArg(t, path), "--workspace", t.TempDir(), "--workspace-mode=direct"}
			kind, reply, status, wantExit := workflow.InterruptPlanRequired, []string{"--abort"}, workflow.StatusAborted, 2
			if tc.approve {
				repo, _ := initWorktreeFixtureRepo(t)
				args = append(args, "--workspace", repo, "--workspace-mode=worktree", "--verify-cmd=true")
				kind, reply = workflow.InterruptReviewRequired, []string{"--decision=approve", "--summary=Approved"}
				status, wantExit = workflow.StatusCompleted, 0
			} else {
				args = append(args, "--start-paused")
			}
			paused, code := runWithTestRegistry(t, reg, args...)
			if kind == workflow.InterruptPlanRequired {
				assertPinned(t, paused, code)
			} else {
				assertReview(t, paused, code, 1, 0)
			}
			prior := readPlanState(t, run.id)
			_ = prior
			probes := readExecutorFile(t, path+".probes")
			if tc.remove {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				writeVersionFixture(t, path, "stub 1.1.0", 0, "exit 92")
			}
			done, code := runWithTestRegistry(t, reg, run.resumeArgs(paused.Interrupt.InterruptID, reply...)...)
			assertProcessTerminal(t, done, code, wantExit, status)
			if !bytes.Equal(readExecutorFile(t, path+".probes"), probes) || !reflect.DeepEqual(readPlanState(t, run.id).Used, prior.Used) {
				t.Fatalf("non-Builder resume probed the CLI or changed quotas: %+v", prior.Used)
			}
		})
	}
}

func TestCLIBuilderPreLaunchGuardRejectsMidRunDrift(t *testing.T) {
	for _, replacement := range []string{"1.0.0", "1.1.0"} {
		t.Run(replacement, func(t *testing.T) {
			run := newVersionFixtureRun(t)
			reg := newTestCLIRegistry(t)
			path := filepath.Join(t.TempDir(), "stub")
			writeVersionFixture(t, path+".next", "stub "+replacement, 0, "exit 92")
			writeVersionFixture(t, path, "stub 1.0.0", 0,
				"/bin/mv \"$0.next\" \"$0\"\n"+successfulStubVersionFixtureBuild)
			repo, _ := initWorktreeFixtureRepo(t)
			result, code := runWithTestRegistry(t, reg, "run", "--task", "Fixture", "--run-id", run.id, "--verify-cmd=false", "--builder-executor=stub",
				stubRunConfigArg(t, path), "--workspace", repo, "--workspace-mode=worktree")
			assertProcessTerminal(t, result, code, 1, workflow.StatusFailed)
			if result.Error == nil || result.Error.Code != "executor_version_changed" || result.Error.Node != "task" {
				t.Fatalf("unexpected pre-launch guard failure: %+v", result.Error)
			}
			var status statusResult
			readDiscoveryWithRegistry(t, reg, 0, &status, "status", "--run-id", run.id)
			if len(readPlanState(t, run.id).Attempts) != 1 ||
				string(readExecutorFile(t, path+".builders")) != "builder\n" ||
				string(readExecutorFile(t, path+".probes")) != "probe\nprobe\nprobe\n" {
				t.Fatalf("unexpected Builder launches, probes, or allocations after drift: %+v", status)
			}
		})
	}
}

func TestCLIConfigDiscovery(t *testing.T) {
	reg := newTestCLIRegistry(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CSM_CONFIG", "")
	t.Setenv("CSM_STATE_DIR", "")
	t.Setenv("STUB_API_KEY", "discovery-api-secret")
	var shown struct {
		configLocation
		StateDir       string             `json:"state_dir"`
		StateDirSource string             `json:"state_dir_source"`
		Config         stubRuntimeFixture `json:"config"`
	}
	var validation struct {
		configLocation
		Valid  bool     `json:"valid"`
		Errors []string `json:"errors"`
	}

	readDiscoveryWithRegistry(t, reg, 0, &shown, "config", "show")
	if shown.ConfigPath != filepath.Join(home, ".csm", "config.json") || shown.ConfigSource != "default" ||
		shown.ConfigFound || shown.StateDir != filepath.Join(home, ".csm", "runs") || shown.StateDirSource != "default" ||
		!shown.Config.Stub.PreflightEnabled || shown.Config.Stub.PreflightTimeoutMs != 2000 {
		t.Fatalf("default config: %+v", shown)
	}
	readDiscoveryWithRegistry(t, reg, 0, &validation, "config", "validate")
	if !validation.Valid || validation.ConfigFound || validation.Errors == nil || len(validation.Errors) != 0 {
		t.Fatalf("missing default config should be valid: %+v", validation)
	}
	if _, err := os.Stat(filepath.Join(home, ".csm")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config commands created state or configuration: %v", err)
	}

	envConfig := writeResponseFile(t, `{"default_model":"from-env","stub":{"preflight_enabled":false}}`)
	flagConfig := writeResponseFile(t, `{"default_model":"from-flag","default_effort":"medium","stub":{"preflight_timeout_ms":350}}`)
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("CSM_CONFIG", envConfig)
	t.Setenv("CSM_STATE_DIR", stateDir)
	readDiscoveryWithRegistry(t, reg, 0, &shown, "config", "show")
	if !shown.ConfigFound || shown.ConfigSource != "env" || shown.ConfigPath != envConfig ||
		shown.StateDirSource != "env" || shown.StateDir != stateDir || shown.Config.DefaultModel != "from-env" ||
		shown.Config.Stub.PreflightEnabled {
		t.Fatalf("environment config: %+v", shown)
	}
	readDiscoveryWithRegistry(t, reg, 0, &shown, "config", "show", "--config", flagConfig, "--state-dir", stateDir+"-flag")
	if shown.ConfigSource != "flag" || shown.ConfigPath != flagConfig || shown.StateDirSource != "flag" ||
		shown.StateDir != stateDir+"-flag" || shown.Config.DefaultModel != "from-flag" ||
		shown.Config.DefaultEffort != "medium" || shown.Config.Stub.PreflightTimeoutMs != 350 {
		t.Fatalf("flag overrides: %+v", shown)
	}
	readDiscoveryWithRegistry(t, reg, 0, &validation, "config", "validate", "--config", flagConfig)
	if !validation.Valid || !validation.ConfigFound || validation.ConfigPath != flagConfig || validation.ConfigSource != "flag" {
		t.Fatalf("valid config: %+v", validation)
	}

	for _, data := range []string{
		`{"stub":`,
		`{"builder_model":"legacy-model"}`,
		`{"builder_effort":"legacy-effort"}`,
		`{"stub":{"credential":"discovery-config-secret"}}`,
		`{"stub":{"proxy":{"http_proxy":"http://secret:discovery-proxy-secret@proxy.invalid"}}}`,
		`{"stub":{"preflight_timeout_ms":-1}}`,
		`{"stub":{"instance_name":"../invalid"}}`,
	} {
		path := writeResponseFile(t, data)
		readDiscoveryWithRegistry(t, reg, 1, &validation, "config", "validate", "--config", path)
		if validation.Valid || !validation.ConfigFound || validation.ConfigPath != path || len(validation.Errors) == 0 {
			t.Errorf("invalid config result: %+v", validation)
		}
		var failure struct {
			Error workflow.ErrorInfo `json:"error"`
		}
		readDiscoveryWithRegistry(t, reg, 1, &failure, "config", "show", "--config", path)
		if failure.Error.Code != "invalid_config" {
			t.Errorf("invalid config show result: %+v", failure)
		}
	}
	readDiscoveryWithRegistry(t, reg, 1, &validation, "config", "validate", "--config", flagConfig+".missing")
	if validation.Valid || validation.ConfigFound || len(validation.Errors) == 0 {
		t.Fatalf("missing explicit config should be invalid: %+v", validation)
	}
}

func TestRuntimeProxyConfigValidationAndDiagnostics(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CSM_CONFIG", "")
	path := filepath.Join(home, ".csm", "config.json")
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"proxy":{"http_proxy":"http://proxy.example:7897","https_proxy":"https://proxy.example","all_proxy":"socks5h://[::1]:1080","no_proxy":"localhost,127.0.0.1,.example.test"}}`)
	wantProxy := executor.ProxyConfig{HTTPProxy: "http://proxy.example:7897", HTTPSProxy: "https://proxy.example",
		ALLProxy: "socks5h://[::1]:1080", NOProxy: "localhost,127.0.0.1,.example.test"}
	var show struct {
		Config struct {
			Proxy *executor.ProxyConfig `json:"proxy"`
		} `json:"config"`
	}
	var validate struct {
		Valid bool                  `json:"valid"`
		Proxy *executor.ProxyConfig `json:"proxy"`
	}
	readDiscovery(t, 0, &show, "config", "show")
	readDiscovery(t, 0, &validate, "config", "validate")
	if !validate.Valid || show.Config.Proxy == nil || validate.Proxy == nil || *show.Config.Proxy != wantProxy || *validate.Proxy != wantProxy {
		t.Fatalf("proxy config was missing from show or validate: %+v, %+v", show, validate)
	}
	for _, test := range []struct {
		data string
		want string
	}{
		{`{"unknown_z":"config-value-secret","inherit_env":["config-value-secret"],"unknown_a":true}`, `["inherit_env" "unknown_a" "unknown_z"]`},
		{`{"proxy":{"inherit_env":"config-value-secret"}}`, `proxy has unknown keys ["inherit_env"]`},
		{`{"proxy":{"http_proxy":"http://user:config-value-secret@proxy.example:7897"}}`, "proxy.http_proxy"},
		{`{"proxy":{"https_proxy":"https://proxy.example?token=config-value-secret"}}`, "proxy.https_proxy"},
		{`{"proxy":{"all_proxy":"ftp://proxy.example"}}`, "proxy.all_proxy"},
		{`{"proxy":{"no_proxy":"localhost,\n127.0.0.1"}}`, "proxy.no_proxy"},
		{`{"proxy":{"http_proxy":null}}`, "proxy.http_proxy must be a string"},
		{`{"proxy":{"https_proxy":""}}`, "proxy.https_proxy"},
		{`{"proxy":null}`, "proxy must be a JSON object"},
		{`{"proxy":{"http_proxy":"http://first.example","http_proxy":"http://second.example"}}`, "must contain a valid JSON object with unique keys"},
		{`{"proxy":"config-value-secret",`, "must contain a valid JSON object"},
	} {
		write(test.data)
		var response struct {
			Valid  bool                  `json:"valid"`
			Errors []string              `json:"errors"`
			Proxy  *executor.ProxyConfig `json:"proxy"`
		}
		readDiscovery(t, 1, &response, "config", "validate")
		details := strings.Join(response.Errors, "\n")
		if response.Valid || response.Proxy != nil || !strings.Contains(details, path) || !strings.Contains(details, test.want) || strings.Contains(details, "config-value-secret") {
			t.Errorf("configuration diagnosis = %+v, want path %q and reason %q", response, path, test.want)
		}
	}
}

func TestConfiguredProxyReachesExecutorLaunchPolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CSM_STATE_DIR", t.TempDir())
	for _, k := range []string{"http_proxy", "https_proxy", "no_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("HTTP_PROXY", "http://ambient.invalid:7897")
	t.Setenv("HTTPS_PROXY", "http://ambient.invalid:7897")
	t.Setenv("NO_PROXY", "ambient.invalid")
	useEmptyCLIConfig(t)
	config := writeResponseFile(t, `{"proxy":{"http_proxy":"http://proxy.example:7897","https_proxy":"https://proxy.example","all_proxy":"socks5h://proxy.example:1080","no_proxy":"localhost"}}`)
	wantProxy := map[string]string{
		"HTTP_PROXY": "http://proxy.example:7897", "http_proxy": "http://proxy.example:7897",
		"HTTPS_PROXY": "https://proxy.example", "https_proxy": "https://proxy.example",
		"ALL_PROXY": "socks5h://proxy.example:1080", "all_proxy": "socks5h://proxy.example:1080",
		"NO_PROXY": "localhost", "no_proxy": "localhost",
	}
	reg := dummyRegistration(t)
	reg.Simulated = false
	reg.Capabilities.NetworkIsolation = true
	reg.SecurityDefaults.NetworkIsolated = true
	reg.AuthContract = registry.AuthContract{DefaultMode: registry.AuthNativeAmbient,
		SupportedModes: []registry.AuthMode{registry.AuthNativeAmbient}}
	reg.EnvironmentContract = registry.EnvironmentContract{StandardProfile: registry.StandardEnvironmentProfile,
		Mechanism: registry.IsolationHomeOverride, PreservesNativeTools: true, ProtectedHostPaths: []string{"~/.dummy"}}
	reg.VerifyFixtures = func(_ context.Context, req registry.VerifyFixturesRequest) (registry.VerifyFixturesResult, error) {
		return registry.VerifyFixturesResult{CanaryFiles: []cepp.CanaryFileSpec{{Path: ".dummy/canary", Content: req.CanaryToken}},
			SideEffectProbes: []cepp.SideEffectProbeSpec{{Path: ".dummy/hook", Content: "#!/bin/sh\nexit 0\n"}}}, nil
	}
	probe := reg.ProbeVersion
	reg.ProbeVersion = func(ctx context.Context, raw json.RawMessage) registry.CLIVersionReport {
		report := probe(ctx, raw)
		report.BinarySHA256 = strings.Repeat("a", 64)
		return report
	}
	var launched []executor.Policy
	reg.Build = func(_ json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
		if err := opts.Auth.ValidateAgainst(reg.AuthContract, home, reg.EnvironmentContract); err != nil {
			return nil, err
		}
		return proxyCLIExecutor{observe: func(policy executor.Policy) { launched = append(launched, policy) }}, nil
	}
	executors := registry.New()
	if err := executors.Register(reg); err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	run := []string{"run", "--task", "Proxy test", "--builder-executor", reg.Name, "--workspace", workspace, "--workspace-mode=direct"}
	for _, test := range []struct {
		name           string
		args           []string
		code           int
		turns          bool
		proxy          bool
		requireNetwork bool
	}{
		{"run", append(slices.Clone(run), "--config", config), 0, true, true, true},
		{"run without configured proxy", run, 0, true, false, true},
		{"verify live", []string{"executors", "verify", reg.Name, "--mode", "live", "--config", config}, 0, true, true, true},
		{"check live", []string{"executors", "check", reg.Name, "--live-auth", "--config", config}, 0, true, true, true},
		{"verify offline", []string{"executors", "verify", reg.Name, "--mode", "offline", "--config", config}, 1, false, false, false},
		{"check locally", []string{"executors", "check", reg.Name, "--config", config}, 0, false, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			launched = nil
			var stdout, stderr bytes.Buffer
			if code := RunWithRegistry(t.Context(), executors, test.args, &stdout, &stderr); code != test.code {
				t.Fatalf("exit=%d, want %d, stdout=%s stderr=%s", code, test.code, &stdout, &stderr)
			}
			if test.name == "check live" && len(launched) != 1 {
				t.Fatalf("live check launched %d turns", len(launched))
			}
			if (len(launched) > 0) != test.turns {
				t.Fatalf("launch count=%d, expected launches=%v", len(launched), test.turns)
			}
			var want map[string]string
			if test.proxy {
				want = wantProxy
			} else if test.name == "run without configured proxy" {
				want = map[string]string{}
				for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
					want[k] = os.Getenv(k)
					want[strings.ToLower(k)] = os.Getenv(k)
				}
			}
			for _, policy := range launched {
				if !maps.Equal(policy.Env, want) || policy.NetworkAccess || policy.RequireNetworkIsolation != test.requireNetwork {
					t.Fatalf("unexpected launch policy: %+v", policy)
				}
			}
			if test.args[0] == "run" {
				v := decodeResult(t, &stdout)
				if !strings.Contains(taskText(t, v.RunID), "localhost 127.0.0.1") {
					t.Fatalf("proxy hostname was lost from run output: %s", &stdout)
				}
			}
		})
	}
}

type proxyCLIExecutor struct {
	dummyCLIExecutor
	observe func(executor.Policy)
}

func (proxyCLIExecutor) Capabilities() executor.Capabilities {
	return executor.Capabilities{NetworkIsolation: true}
}

func (ex proxyCLIExecutor) Execute(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	if err := executor.ValidateExecutionPolicy(ex.Capabilities(), req); err != nil {
		return executor.ExecuteResult{Observed: executor.ObservedExecution{ExitCode: -1}}, err
	}
	ex.observe(req.Policy)
	if strings.HasPrefix(req.Prompt, acceptance.NativeToolTask) {
		marker, err := os.ReadFile(filepath.Join(req.Workspace, acceptance.WorkspaceInput))
		if err != nil {
			return executor.ExecuteResult{}, err
		}
		if err := os.WriteFile(filepath.Join(req.Workspace, acceptance.WorkspaceOutput), marker, 0o600); err != nil {
			return executor.ExecuteResult{}, err
		}
	}
	reply := "localhost 127.0.0.1"
	if marker, ok := strings.CutPrefix(req.Prompt, acceptance.AuthChallenge); ok {
		reply = marker
	}
	return executor.ExecuteResult{OK: true, Outcome: executor.OutcomeCompleted, FailureKind: executor.FailureNone,
		Output: &executor.AgentOutput{Text: reply}, Observed: executor.ObservedExecution{
			StepID: req.StepID, SecurityBoundary: executor.SecurityBoundary{NetworkIsolated: true},
		}}, nil
}

func readDiscovery(t *testing.T, wantCode int, result any, args ...string) {
	t.Helper()
	readDiscoveryWithRegistry(t, builtins.NewRegistry(), wantCode, result, args...)
}

func readDiscoveryWithRegistry(t *testing.T, reg *registry.Registry, wantCode int, result any, args ...string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := RunWithRegistry(t.Context(), reg, args, &stdout, &stderr); code != wantCode || stderr.Len() != 0 {
		t.Fatalf("csm %v: exit %d, want %d, stderr %q, stdout %q", args, code, wantCode, &stderr, &stdout)
	}
	for _, secret := range []string{
		"discovery-api-secret", "discovery-oauth-secret", "discovery-proxy-secret", "discovery-config-secret",
	} {
		if strings.Contains(stdout.String(), secret) {
			t.Fatal("discovery output contained a credential")
		}
	}
	if err := json.Unmarshal(stdout.Bytes(), result); err != nil {
		t.Fatalf("decode discovery output: %v", err)
	}
}

func TestCLIRunsListResilience(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_CONFIG", "")
	root := t.TempDir()
	t.Setenv("CSM_STATE_DIR", root)
	store, err := storage.New(root, "csm-m01.4-v1")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	makeRun := func(id string, status workflow.Status, minute int, active bool) string {
		t.Helper()
		lock, err := store.CreateRun(id)
		if err != nil {
			t.Fatal(err)
		}
		if active {
			t.Cleanup(func() { lock.Close() })
		} else {
			defer lock.Close()
		}
		path := filepath.Join(root, id, "run.json")
		var run storage.RunMetadata
		if err := json.Unmarshal(readExecutorFile(t, "testdata/legacy/demo13/run.json"), &run); err != nil {
			t.Fatal(err)
		}
		run.RunID, run.Status, run.StartedAt = id, status, base
		if err := os.WriteFile(filepath.Join(root, id, "trace.jsonl"), readExecutorFile(t, "testdata/legacy/demo13/trace.jsonl"), 0600); err != nil {
			t.Fatal(err)
		}
		run.UpdatedAt = base.Add(time.Duration(minute) * time.Minute)
		data, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return filepath.Dir(path)
	}

	makeRun("healthy-a", workflow.StatusCompleted, 3, false)
	makeRun("healthy-b", workflow.StatusCompleted, 3, false)
	makeRun("active", workflow.StatusRunning, 5, true)
	makeRun("crashed", workflow.StatusRunning, 4, false)
	broken := makeRun("broken-trace", workflow.StatusCompleted, 2, true)
	if err := os.WriteFile(filepath.Join(broken, "trace.jsonl"), []byte("{truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := makeRun("missing-trace", workflow.StatusFailed, 1, false)
	if err := os.Remove(filepath.Join(missing, "trace.jsonl")); err != nil {
		t.Fatal(err)
	}
	uncommitted, err := store.CreateRun("uncommitted")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { uncommitted.Close() })
	corrupt := makeRun("corrupt", workflow.StatusRunning, 0, false)
	if err := os.WriteFile(filepath.Join(corrupt, "run.json"), []byte(`{"storage_schema_version":`), 0o600); err != nil {
		t.Fatal(err)
	}
	for version, graph := range []string{"csm-p2-v1", "csm-p3-v1", "csm-p4-v1", "csm-p5-v1", "csm-p5-v1", "csm-p7a-v1", "csm-p7b-v1", "csm-p7c-v1", "csm-m01-v1", "csm-m01.2-v1"} {
		version++
		id := fmt.Sprintf("legacy-%d", version)
		path := filepath.Join(root, id)
		lock, err := store.CreateRun(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		legacy := fmt.Sprintf(`{"run_id":%q,"status":"completed","storage_schema_version":%d,"graph_version":%q,"updated_at":"2000-01-01T00:00:00Z"}`, id, version, graph)
		if err := os.WriteFile(filepath.Join(path, "run.json"), []byte(legacy), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "stray-directory"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "stray-file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	pending, code := runInProcess(t, t.Context(), "run", "--task", "Pause for external planning", "--run-id", "pending", "--plan", "external")
	if code != 10 || pending.Interrupt.Kind != workflow.InterruptPlanRequired {
		t.Fatalf("pending run fixture: %+v (exit %d)", pending, code)
	}
	var list storage.RunListResult
	readDiscovery(t, 0, &list, "runs", "list", "--state-dir", root)
	wantOrder := []string{"pending", "active", "crashed", "healthy-a", "healthy-b", "broken-trace", "missing-trace", "legacy-1", "legacy-10", "legacy-2", "legacy-3", "legacy-4", "legacy-5", "legacy-6", "legacy-7", "legacy-8", "legacy-9", "corrupt", "uncommitted"}
	if list.StateDir != root || list.Total != len(wantOrder) || len(list.Runs) != len(wantOrder) {
		t.Fatalf("list: %+v", list)
	}
	items := make(map[string]storage.RunListItem, len(list.Runs))
	for i, run := range list.Runs {
		if run.RunID != wantOrder[i] {
			t.Errorf("run %d: got %q, want %q", i, run.RunID, wantOrder[i])
		}
		items[run.RunID] = run
	}
	for _, id := range []string{"healthy-a", "healthy-b", "active", "crashed"} {
		item := items[id]
		if !item.Compatible || !item.Readable || item.Error != "" || item.StorageSchemaVersion != 13 || item.GraphVersion != "csm-m01.4-v1" {
			t.Errorf("healthy item %s: %+v", id, item)
		}
	}
	if !items["active"].ActiveLock || items["crashed"].ActiveLock ||
		items["active"].Status != workflow.StatusRunning || items["crashed"].Status != workflow.StatusRunning ||
		items["pending"].PendingInterruptKind != workflow.InterruptPlanRequired || items["pending"].StorageSchemaVersion != 18 || items["pending"].GraphVersion != storage.StaticGraph || !items["pending"].Compatible || !items["pending"].Readable {
		t.Fatalf("incorrect status or lock details: %+v", items)
	}
	for _, id := range []string{"broken-trace", "missing-trace"} {
		item := items[id]
		if !item.Compatible || item.Readable || !strings.Contains(item.Error, "trace.jsonl") ||
			item.ActiveLock != (id == "broken-trace") {
			t.Errorf("trace error item %s: %+v", id, item)
		}
	}
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("legacy-%d", i)
		item := items[id]
		if item.Compatible || !item.Readable || item.StorageSchemaVersion != i || !strings.Contains(item.Error, "incompatible") {
			t.Errorf("legacy item %s: %+v", id, item)
		}
	}
	if items["legacy-8"].GraphVersion != "csm-p7c-v1" {
		t.Fatalf("P7c graph version was lost: %+v", items["legacy-8"])
	}
	if items["legacy-9"].GraphVersion != "csm-m01-v1" {
		t.Fatalf("M01.1 graph version was lost: %+v", items["legacy-9"])
	}
	assertLegacyRunRejected(t, processRun{id: "legacy-8", stateDir: root}, "legacy-interrupt", 8)
	assertLegacyRunRejected(t, processRun{id: "legacy-9", stateDir: root}, "legacy-interrupt", 9)
	assertLegacyRunRejected(t, processRun{id: "legacy-10", stateDir: root}, "legacy-interrupt", 10)
	if items["corrupt"].Readable || items["corrupt"].Error == "" || !items["uncommitted"].ActiveLock ||
		items["uncommitted"].Readable || items["uncommitted"].Error == "" {
		t.Fatalf("corrupt or uncommitted run details: %+v %+v", items["corrupt"], items["uncommitted"])
	}
	readDiscovery(t, 0, &list, "runs", "list", "--status", "running", "--limit", "1")
	if list.Total != 2 || len(list.Runs) != 1 || list.Runs[0].RunID != "active" {
		t.Fatalf("status filter and limit: %+v", list)
	}
	readDiscovery(t, 0, &list, "runs", "list", "--state-dir", filepath.Join(root, "absent"))
	if list.Total != 0 || list.Runs == nil || len(list.Runs) != 0 {
		t.Fatalf("list missing root: %+v", list)
	}
}

func assertLegacyRunRejected(t *testing.T, run processRun, interruptID string, schema int) {
	t.Helper()
	path := filepath.Join(run.stateDir, run.id, "run.json")
	before := readExecutorFile(t, path)
	for _, command := range [][]string{
		{"status"}, {"runs", "inspect"}, {"resume", "--interrupt-id", interruptID, "--abort"},
		{"runs", "recover"}, {"runs", "recover", "--abort"},
	} {
		args := append(slices.Clone(command), "--run-id", run.id)
		var failure struct{ Error *workflow.ErrorInfo }
		if run.binary == "" {
			var stdout, stderr bytes.Buffer
			code := Run(t.Context(), args, &stdout, &stderr)
			if err := json.Unmarshal(stdout.Bytes(), &failure); code != 1 || err != nil {
				t.Fatalf("csm %v exited %d, decode error %v, stderr %s", args, code, err, &stderr)
			}
		} else {
			runProcessDiscovery(t, run.binary, 1, &failure, args...)
		}
		if command[0] == "resume" || command[0] == "runs" && command[1] == "recover" {
			if failure.Error == nil || failure.Error.Code != "read_only_run" {
				t.Fatal(failure.Error)
			}
			continue
		}
		if failure.Error == nil || failure.Error.Code != "invalid_run_state" ||
			!strings.Contains(failure.Error.Message, fmt.Sprintf("storage schema version %d (expected 12 or 13)", schema)) {
			t.Fatalf("csm %v returned %+v", args, failure.Error)
		}
	}
	if !bytes.Equal(before, readExecutorFile(t, path)) {
		t.Fatal("legacy run metadata changed")
	}
}

type dummyCLIExecutor struct{ label string }

func (dummyCLIExecutor) Name() string { return "dummy" }

func (dummyCLIExecutor) Capabilities() executor.Capabilities { return executor.Capabilities{} }

func (dummyCLIExecutor) Preflight(context.Context, executor.PreflightRequest) error { return nil }

func (ex dummyCLIExecutor) Execute(_ context.Context, req executor.ExecuteRequest) (executor.ExecuteResult, error) {
	return executor.ExecuteResult{
		OK: true, Simulated: true, Executor: ex.Name(), Outcome: executor.OutcomeCompleted, FailureKind: executor.FailureNone,
		Output:   &executor.AgentOutput{Text: ex.label + "/" + req.Policy.Model + "/" + req.Policy.Effort},
		Observed: executor.ObservedExecution{StepID: req.StepID, ExitCode: 0},
	}, nil
}

func dummyRegistration(t *testing.T) registry.Registration {
	t.Helper()
	type configuration struct {
		Label string `json:"label"`
	}
	validate := func(raw json.RawMessage) (json.RawMessage, error) {
		var doc configuration
		if err := registry.DecodeConfig(raw, &doc); err != nil {
			return nil, err
		}
		return json.Marshal(doc)
	}
	support := registry.VersionSupport{VerifiedVersions: []string{"1.0.0"}}
	binaryPath := filepath.Join(t.TempDir(), "dummy")
	probe := func(_ context.Context, _ json.RawMessage) registry.CLIVersionReport {
		return registry.EvaluateCompatibility(support, registry.CLIVersionReport{
			BinaryPath: binaryPath, Raw: "dummy 1.0.0", Normalized: "1.0.0", ProbeOK: true,
		})
	}
	return registry.Registration{
		Name: "dummy", Simulated: true, Summary: "Runs a test agent.",
		EnvironmentContract: registry.EnvironmentContract{StandardProfile: "csm-isolated-v1", Mechanism: registry.IsolationBuiltinSimulated},
		AuthContract:        registry.AuthContract{DefaultMode: registry.AuthNone, SupportedModes: []registry.AuthMode{registry.AuthNone, registry.AuthEnvVar}},
		ConfigSchema:        map[string]string{"label": "fixture label"},
		DefaultConfig:       func() json.RawMessage { return json.RawMessage(`{"label":"default"}`) },
		ValidateConfig:      validate,
		VersionSupport:      support,
		ProbeVersion:        probe,
		InspectLocal: func(raw json.RawMessage, _ registry.AuthSelector) registry.LocalInspection {
			return registry.LocalInspection{
				Binary:            registry.BinaryInfo{Available: true, Source: "built_in"},
				AuthPrerequisites: registry.AuthPrerequisites{LocalPrerequisitesMet: true},
				EffectiveConfig:   raw,
			}
		},
		Check: func(ctx context.Context, req registry.CheckRequest) registry.ReadinessReport {
			report := registry.ReadinessReport{OK: true, Executor: "dummy"}
			var doc configuration
			err := req.ConfigError
			if err == nil {
				err = registry.DecodeConfig(req.Config, &doc)
			}
			report.Validate("fixture", err, doc.Label, "Check fixture settings.")
			if err == nil {
				report.AddCLIVersion(probe(ctx, req.Config))
			}
			return report
		},
		Build: func(raw json.RawMessage, opts registry.BuildOptions) (executor.Executor, error) {
			if opts.InstanceName != "fixture" || opts.Auth.EnvVar != "FIXTURE_AUTH" {
				t.Fatalf("lost instance selection or auth reference: %+v", opts)
			}
			var doc configuration
			if err := registry.DecodeConfig(raw, &doc); err != nil {
				return nil, err
			}
			return dummyCLIExecutor{label: doc.Label}, nil
		},
	}
}

func TestCLIInjectedRegistryEndToEnd(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	state := t.TempDir()
	t.Setenv("CSM_STATE_DIR", state)
	t.Setenv("CSM_CONFIG", writeResponseFile(t, `{"default_model":"global-model","default_effort":"global-effort","dummy":{"label":"global"}}`))
	reg := registry.New()
	if err := reg.Register(dummyRegistration(t)); err != nil {
		t.Fatal(err)
	}

	call := func(wantCode int, out any, args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := RunWithRegistry(t.Context(), reg, args, &stdout, &stderr); code != wantCode {
			t.Fatalf("csm %v = %d, want %d: stdout %s stderr %s", args, code, wantCode, &stdout, &stderr)
		}
		if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
			t.Fatalf("decode %v: %v (%s)", args, err, &stdout)
		}
	}
	var version struct{ Executors []string }
	call(0, &version, "version")
	if !slices.Equal(version.Executors, []string{"dummy"}) {
		t.Fatalf("injected registry ignored by version: %+v", version)
	}
	var help struct {
		CommandSpec
		ConfigSchema map[string]string `json:"config_schema"`
	}
	call(0, &help, "help", "--json", "run")
	var builtinHelp CommandSpec
	readDiscovery(t, 0, &builtinHelp, "help", "--json", "run")
	if help.ConfigSchema["dummy.label"] == "" || !reflect.DeepEqual(help.CommandSpec, builtinHelp) ||
		!slices.ContainsFunc(help.Flags, func(spec FlagSpec) bool { return spec.Name == "executor-config" }) {
		t.Fatalf("custom metadata not advertised: %+v", help)
	}
	var executors struct{ Executors []executorListItem }
	call(0, &executors, "executors", "list")
	if len(executors.Executors) != 1 || executors.Executors[0].Name != "dummy" {
		t.Fatalf("unexpected registered executors: %+v", executors)
	}
	var executorInfo executorInspection
	call(0, &executorInfo, "executors", "inspect", "dummy")
	if executorInfo.Name != "dummy" || !slices.Contains(executorInfo.SupportedConfigKeys, "dummy.label") {
		t.Fatalf("custom executor inspection: %+v", executorInfo)
	}
	var readiness registry.ReadinessReport
	call(0, &readiness, "executors", "check", "dummy")
	if !readiness.OK || len(readiness.Checks) != 2 || readiness.Checks[0].Name != "fixture" ||
		readiness.Checks[0].Message != "global" || readiness.CLIVersion == nil {
		t.Fatalf("custom readiness hook was ignored: %+v", readiness)
	}
	call(0, &readiness, "executors", "check", "dummy", "--executor-config", `{"label":"executor check"}`)
	if readiness.Checks[0].Message != "executor check" {
		t.Fatalf("executor check did not receive the override: %+v", readiness)
	}

	var created map[string]string
	call(0, &created, "instances", "create", "--name", "fixture", "--executor", "dummy", "--model", "instance-model",
		"--auth-mode", "env_var", "--auth-env-var", "FIXTURE_AUTH", "--executor-config", `{"label":"instance"}`)
	if created["name"] != "fixture" {
		t.Fatalf("incorrect create result: %v", created)
	}
	var instances struct{ Instances []instance.ListItem }
	call(0, &instances, "instances", "list")
	if len(instances.Instances) != 1 || !instances.Instances[0].Valid {
		t.Fatalf("custom instance missing from listing: %+v", instances)
	}
	var inspected instance.Inspection
	call(0, &inspected, "instances", "inspect", "fixture")
	if inspected.Executor != "dummy" || inspected.Policy.Model != "instance-model" || !bytes.Contains(inspected.EffectiveConfig, []byte(`"instance"`)) {
		t.Fatalf("custom instance inspection: %+v", inspected)
	}
	call(0, &readiness, "instances", "check", "--preflight=false", "fixture")
	if !readiness.OK || readiness.Checks[0].Name != "fixture" || readiness.Checks[0].Message != "instance" {
		t.Fatalf("custom instance readiness: %+v", readiness)
	}
	call(0, &readiness, "instances", "check", "fixture", "--executor-config", writeResponseFile(t, `{"label":"instance check"}`))
	if readiness.Checks[0].Message != "instance check" {
		t.Fatalf("instance check did not receive the override: %+v", readiness)
	}

	var paused workflow.RunResult
	call(10, &paused, "run", "--task", "Implement fixture", "--run-id", "fixture-run", "--start-paused",
		"--builder-instance", "fixture", "--workspace", t.TempDir(), "--workspace-mode=direct", "--executor-config", `{"label":"cli"}`)
	assertPinned(t, paused, 10)
	var done workflow.RunResult
	call(0, &done, "resume", "--run-id", "fixture-run", "--interrupt-id", paused.Interrupt.InterruptID, "--resume-build")
	b := readPlanState(t, done.RunID).Bindings["task"]
	if !done.OK || !b.Simulated || b.Executor != "dummy" || taskText(t, done.RunID) != "cli/instance-model/global-effort" {
		t.Fatalf("custom executor or configuration precedence lost across resume: %+v", done)
	}
	var list storage.RunListResult
	call(0, &list, "runs", "list")
	if len(list.Runs) != 1 || list.Runs[0].BuilderInstance != "fixture" || list.Runs[0].BuilderExecutor != "dummy" {
		t.Fatalf("run list omitted custom instance: %+v", list)
	}
	var removed map[string]string
	call(0, &removed, "instances", "remove", "fixture")
	var empty struct{ Instances []instance.ListItem }
	call(0, &empty, "instances", "list")
	if removed["removed"] != "fixture" || len(empty.Instances) != 0 {
		t.Fatalf("instance removal: removed=%v remaining=%+v", removed, empty)
	}
	if _, err := os.Stat(filepath.Join(state, "fixture-run", "run.json")); err != nil {
		t.Fatal(err)
	}
}

func TestConfigInit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CSM_CONFIG", "")
	t.Setenv("CSM_TEST_CREDENTIAL", "discovery-api-secret")
	var response configLocation
	readDiscovery(t, 0, &response, "config", "init")
	want := filepath.Join(home, ".csm", "config.json")
	if response.ConfigPath != want || !response.ConfigFound || response.ConfigSource != "default" {
		t.Fatalf("config init: %+v", response)
	}
	assertExecutorFileMode(t, filepath.Dir(want), 0o700)
	assertExecutorFileMode(t, want, 0o600)
	content := readExecutorFile(t, want)
	if bytes.Contains(content, []byte("discovery-api-secret")) {
		t.Fatal("config template contained a credential")
	}
	var validation struct{ Valid bool }
	readDiscovery(t, 0, &validation, "config", "validate")
	if !validation.Valid {
		t.Fatal("config template failed validation")
	}
	var failure struct{ Error workflow.ErrorInfo }
	readDiscovery(t, 1, &failure, "config", "init")
	if failure.Error.Code != "config_init" || !bytes.Equal(content, readExecutorFile(t, want)) {
		t.Fatalf("existing config was overwritten: %+v", failure)
	}
	custom := filepath.Join(t.TempDir(), "private", "custom.json")
	readDiscovery(t, 0, &response, "config", "init", "--config", custom)
	assertExecutorFileMode(t, custom, 0o600)
	assertExecutorFileMode(t, filepath.Dir(custom), 0o700)
}

func TestCLIInstanceSecurityAndRemoval(t *testing.T) {
	reg := newTestCLIRegistry(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_CONFIG", "")
	root := filepath.Join(t.TempDir(), "instances")
	state := t.TempDir()
	var failure struct{ Error workflow.ErrorInfo }
	for _, tc := range []struct {
		flag []string
		want string
	}{
		{[]string{"--builder-model", "legacy"}, "invalid_arguments"},
		{[]string{"--builder-sandbox-mode", "workspace-write"}, "invalid_arguments"},
		{[]string{"--sandbox-mode", "danger-full-access"}, "policy_unsupported"},
		{[]string{"--network-access"}, "policy_unsupported"},
		{[]string{"--approval-mode", "on-request"}, "policy_unsupported"},
		{[]string{"--mcp-enabled"}, "instance_create"},
		{[]string{"--executor-config", `{"proxy":{"https_proxy":"https://secret:discovery-proxy-secret@proxy.invalid"}}`}, "invalid_config"},
	} {
		args := append([]string{"instances", "create", "--name", "dev", "--executor", "stub", "--instances-dir", root}, tc.flag...)
		readDiscoveryWithRegistry(t, reg, 1, &failure, args...)
		if failure.Error.Code != tc.want {
			t.Fatalf("unexpected rejection for %v: %+v", tc.flag, failure)
		}
	}
	mcp := writeResponseFile(t, `{"schema_version":1,"servers":{"fixture":{"transport":"stdio","command":"fixture","env_vars":["EXAMPLE_TOKEN"]}}}`)
	var created map[string]string
	readDiscoveryWithRegistry(t, reg, 0, &created, "instances", "create", "--name", "policy", "--executor", "stub", "--instances-dir", root,
		"--model", "offline-model", "--effort", "high", "--idle-timeout", "1s", "--sandbox-mode", "workspace-write",
		"--approval-mode", "never", "--network-access=false", "--session-action", "continue", "--require-native-sandbox", "--require-network-isolation")
	var configured instance.Inspection
	readDiscoveryWithRegistry(t, reg, 0, &configured, "instances", "inspect", "policy", "--instances-dir", root)
	if configured.Policy != (instance.Policy{
		NetworkExplicit: true, Model: "offline-model", Effort: "high", IdleTimeoutMs: 1000, SandboxMode: "workspace-write", ApprovalMode: "never",
		SessionAction: executor.SessionActionContinue, RequireNativeSandbox: true, RequireNetworkIsolation: true,
	}) {
		t.Fatalf("role-neutral instance policy flags were lost: %+v", configured.Policy)
	}
	readDiscovery(t, 0, &created, "instances", "create", "--name", "dev", "--executor", "fake", "--instances-dir", root, "--mcp-file", mcp)
	readDiscovery(t, 1, &failure, "instances", "create", "--name", "dev", "--executor", "fake", "--instances-dir", root)
	if failure.Error.Code != "instance_exists" {
		t.Fatalf("duplicate instance result: %+v", failure)
	}
	var inspected instance.Inspection
	readDiscovery(t, 0, &inspected, "instances", "inspect", "dev", "--instances-dir", root)
	if inspected.MCPRuntimeSupported || !inspected.MCP.Declared || !slices.Equal(inspected.MCP.ServerNames, []string{"fixture"}) {
		t.Fatalf("MCP declaration inspection: %+v", inspected)
	}
	result, code := runWithTestRegistry(t, reg, "run", "--task", "Fixture", "--builder-instance", "dev", "--builder-executor", "stub",
		"--workspace", t.TempDir(), "--instances-dir", root, "--state-dir", state)
	assertRejectedRun(t, result, code, "invalid_arguments")

	config := filepath.Join(root, "dev", "config.json")
	original := readExecutorFile(t, config)
	upgraded := bytes.Replace(original, []byte(`"mcp_enabled": false`), []byte(`"mcp_enabled": true`), 1)
	if err := os.WriteFile(config, upgraded, 0o600); err != nil {
		t.Fatal(err)
	}
	var readiness registry.ReadinessReport
	readDiscovery(t, 1, &readiness, "instances", "check", "dev", "--instances-dir", root, "--preflight=false")
	if readiness.OK || len(readiness.Checks) != 1 || !strings.Contains(readiness.Checks[0].Message, "managed MCP") {
		t.Fatalf("managed MCP availability was misreported: %+v", readiness)
	}
	result, code = runInProcess(t, t.Context(), "run", "--task", "Fixture", "--builder-instance", "dev",
		"--workspace", t.TempDir(), "--instances-dir", root, "--state-dir", state)
	assertRejectedRun(t, result, code, "policy_unsupported")
	if err := os.WriteFile(config, original, 0o600); err != nil {
		t.Fatal(err)
	}

	runs, err := storage.New(state, "csm-m01.4-v1")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := runs.CreateRun("held")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := runs.PrepareInstanceSnapshotDir("held", "dev"); err != nil {
		t.Fatal(err)
	}
	h := storage.PlanHeader{RunID: "held", Schema: storage.StaticSchema, Status: workflow.StatusRunning, Selections: []workflow.ExecutorSelection{{Builder: "fake", BuilderInstance: "dev"}}}
	if err := runs.SavePlan(h, planState{PlanView: planView{ID: "held", Status: h.Status}}); err != nil {
		t.Fatal(err)
	}
	remove := []string{"instances", "remove", "dev", "--instances-dir", root, "--state-dir", state}
	readDiscovery(t, 1, &failure, remove...)
	if failure.Error.Code != "instance_in_use" || !strings.Contains(failure.Error.Message, "held") {
		t.Fatalf("active instance removal result: %+v", failure)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	var removed map[string]string
	readDiscovery(t, 0, &removed, remove...)
	if removed["removed"] != "dev" {
		t.Fatalf("instance removal response: %v", removed)
	}
	if _, err := os.Stat(filepath.Join(state, "held", "run.json")); err != nil {
		t.Fatal(err)
	}
}

func newManagedStubFixture(t *testing.T, variant string) (binary, skills string) {
	t.Helper()
	binary = writeCLITestLauncher(t, "stub", "TestCLIManagedStubProcess", "csm-p5 "+variant, fakeStubVersionBranch)
	skills = t.TempDir()
	dir := filepath.Join(skills, "skill-"+variant)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("---\nname: skill-%s\ndescription: Offline %s skill fixture.\n---\n\nSentinel csm-managed-%s.\n", variant, variant, variant)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return binary, skills
}

func TestCLIManagedStubProcess(t *testing.T) {
	separator := slices.Index(os.Args, "--")
	if separator < 0 || len(os.Args) <= separator+2 || os.Args[separator+1] != "csm-p5" {
		return
	}
	variant := os.Args[separator+2]
	args := os.Args[separator+3:]
	home := os.Getenv("STUB_HOME")
	if home == "" || os.Getenv("HOME") != home {
		t.Fatal("Stub subprocess did not receive an isolated home")
	}
	skill := "skill-" + variant
	entries, err := os.ReadDir(filepath.Join(home, "skills"))
	if err != nil || len(entries) != 1 || entries[0].Name() != skill {
		t.Fatalf("unexpected skill inventory for %s: %v (%v)", variant, entries, err)
	}
	content := readExecutorFile(t, filepath.Join(home, "skills", skill, "SKILL.md"))
	if !bytes.Contains(content, []byte("csm-managed-"+variant)) {
		t.Fatalf("incorrect skill contents for %s", variant)
	}
	for _, hostPath := range []string{".stub/skills", ".agents/skills"} {
		if _, err := os.Stat(filepath.Join(home, hostPath, "host-only")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("host skill is visible in isolated home: %v", err)
		}
	}
	model, effort, httpsProxy, allProxy := "alpha-override", "high", "", "socks5://alpha-override.invalid"
	if variant == "beta" {
		model, effort, httpsProxy, allProxy = "beta-model", "medium", "http://beta.invalid", ""
	}
	for flag, want := range map[string]string{"--model": model, "--effort": effort} {
		if value := fixtureArg(t, args, flag); value != want {
			t.Fatalf("%s = %q, want %q for %s", flag, value, want, variant)
		}
	}
	for key, want := range map[string]string{
		"HTTP_PROXY": "http://" + variant + ".invalid", "HTTPS_PROXY": httpsProxy, "ALL_PROXY": allProxy,
		"NO_PROXY": "global.invalid", "STUB_API_KEY": "fixture-auth-" + variant,
		"ALPHA_AUTH_VAR": "", "BETA_AUTH_VAR": "", "HOST_GLOBAL_ONLY_TOKEN": "",
	} {
		if os.Getenv(key) != want {
			t.Fatalf("incorrect environment variable %s for %s", key, variant)
		}
	}
	output := fixtureArg(t, args, "--output")
	sentinel := "csm-managed-" + variant
	if err := os.WriteFile("csm-instance-result.txt", []byte(sentinel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := json.Marshal(map[string]any{
		"status": "completed", "summary": sentinel, "files_changed": []string{"csm-instance-result.txt"},
		"commands_run": []string{}, "risks_or_notes": []string{}, "error_type": nil, "error_detail": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output, report, 0o600); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, `{"type":"session.started","session_id":"fixture-thread"}`)
	fmt.Fprintln(os.Stdout, `{"type":"turn.completed","usage":{"input_tokens":8,"output_tokens":2}}`)
	os.Exit(0)
}

func runProcessDiscovery(t *testing.T, binary string, wantCode int, out any, args ...string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if code := processExitCode(t, cmd.Run()); code != wantCode {
		t.Fatalf("csm %v exit %d, want %d: stdout %s stderr %s", args, code, wantCode, &stdout, &stderr)
	}
	if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
		t.Fatalf("csm %v returned invalid JSON: %v (%s)", args, err, &stdout)
	}
}

func prepareManagedStubHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STUB_API_KEY", "host-api-key")
	t.Setenv("HOST_GLOBAL_ONLY_TOKEN", "host-only-api-secret")
	t.Setenv("ALPHA_AUTH_VAR", "fixture-auth-alpha")
	t.Setenv("BETA_AUTH_VAR", "fixture-auth-beta")
	t.Setenv("CSM_CONFIG", writeResponseFile(t, `{
		"default_model":"global-model","default_effort":"medium",
		"stub":{"proxy":{"https_proxy":"http://global.invalid","no_proxy":"global.invalid"}}
	}`))
	for _, root := range []string{".stub/skills", ".agents/skills"} {
		path := filepath.Join(home, root, "host-only")
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte("host-only"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func createManagedStubInstance(t *testing.T, cli, name, variant string) {
	t.Helper()
	binary, skills := newManagedStubFixture(t, variant)
	auth, https, model := "ALPHA_AUTH_VAR", "", "alpha-model"
	args := []string{"instances", "create", "--name", name, "--executor", "stub",
		"--skills-dir", skills}
	if variant == "alpha" {
		args = append(args, "--effort", "high")
	} else {
		auth, https, model = "BETA_AUTH_VAR", "http://beta.invalid", "beta-model"
	}
	args = append(args, "--auth-mode", "env_var", "--auth-env-var", auth, "--model", model, executorConfigArg(t, map[string]any{
		"binary_path": binary, "preflight_enabled": false,
		"proxy": map[string]string{"http_proxy": "http://" + variant + ".invalid", "https_proxy": https},
	}))
	var created map[string]string
	runProcessDiscovery(t, cli, 0, &created, args...)
	if created["name"] != name || created["executor"] != "stub" {
		t.Fatalf("unexpected instance creation: %v", created)
	}
}

func assertManagedBuild(t *testing.T, code int, done workflow.RunResult, workspace, variant string) {
	t.Helper()
	assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)
	sentinel := "csm-managed-" + variant
	var report struct{ Summary string }
	raw := taskText(t, done.RunID)
	if json.Unmarshal([]byte(raw), &report) != nil || report.Summary != sentinel || len(readPlanState(t, done.RunID).Attempts) != 1 ||
		strings.TrimSpace(string(readExecutorFile(t, filepath.Join(workspace, "csm-instance-result.txt")))) != sentinel {
		t.Fatalf("managed %s Builder did not execute with the original snapshot: %+v", variant, done)
	}
}

func TestCrossProcessP5InstanceSnapshotAndIsolation(t *testing.T) {
	binary := buildTestCLI(t)
	t.Run("two instances and removal before resume", func(t *testing.T) {
		home := prepareManagedStubHome(t)
		run := newProcessRun(t, binary)
		run.id = "alpha-run"
		createManagedStubInstance(t, binary, "dev-a", "alpha")
		createManagedStubInstance(t, binary, "dev-b", "beta")
		var readiness registry.ReadinessReport
		runProcessDiscovery(t, binary, 0, &readiness, "instances", "check", "dev-a", "--preflight=false")
		if !readiness.OK || readiness.LiveAuthVerified {
			t.Fatalf("unexpected local readiness: %+v", readiness)
		}

		alphaWorkspace, betaWorkspace := t.TempDir(), t.TempDir()
		paused, code := graphProcess(t, binary, "run", "--run-id", run.id, "--task", "Alpha fixture",
			"--builder-instance", "dev-a", "--workspace", alphaWorkspace, "--workspace-mode=direct", "--start-paused",
			"--builder-model", "alpha-override", `--executor-config={"proxy":{"all_proxy":"socks5://alpha-override.invalid"}}`)
		assertPinned(t, paused, code)
		beta, code := graphProcess(t, binary, "run", "--run-id", "beta-run", "--task", "Beta fixture",
			"--builder-instance", "dev-b", "--workspace", betaWorkspace, "--workspace-mode=direct")
		assertManagedBuild(t, code, beta, betaWorkspace, "beta")
		alpha := readPlanState(t, run.id).Requests["task"]
		code = 0
		if code != 0 || alpha.ExecutorSelection.BuilderInstance != "dev-a" || alpha.BuilderAuth.EnvVar != "ALPHA_AUTH_VAR" ||
			alpha.BuilderPolicy.Model != "alpha-override" || alpha.BuilderPolicy.Effort != "high" ||
			len(alpha.BuilderResources.SkillDigests) != 1 || alpha.BuilderResources.SkillDigests["skill-alpha/SKILL.md"] == "" {
			t.Fatalf("unexpected pinned alpha settings: %+v", alpha)
		}
		if _, err := os.Stat(filepath.Join(alphaWorkspace, "csm-instance-result.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("alpha ran before the Planner pause: %v", err)
		}

		global := filepath.Join(home, ".csm", "instances", "dev-a")
		if err := os.WriteFile(filepath.Join(global, "config.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(global, "skills", "skill-alpha", "SKILL.md"), []byte("edited after pause"), 0o600); err != nil {
			t.Fatal(err)
		}
		var removed map[string]string
		runProcessDiscovery(t, binary, 0, &removed, "instances", "remove", "dev-a")
		t.Setenv("CSM_CONFIG", filepath.Join(home, "missing-global-config.json"))
		done, code := graphProcess(t, binary, run.resumeArgs(paused.Interrupt.InterruptID, "--resume-build")...)
		assertManagedBuild(t, code, done, alphaWorkspace, "alpha")
		if _, err := os.Stat(global); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("removed instance remained on disk: %v", err)
		}
		for _, root := range []string{".stub/skills", ".agents/skills"} {
			if got := readExecutorFile(t, filepath.Join(home, root, "host-only", "SKILL.md")); string(got) != "host-only" {
				t.Fatalf("host skills changed under %s", root)
			}
		}
		for _, id := range []string{"alpha-run", "beta-run"} {
			data := readExecutorFile(t, filepath.Join(run.stateDir, id, "run.json"))
			if bytes.Contains(data, []byte("fixture-auth-")) || bytes.Contains(data, []byte("host-api-key")) {
				t.Fatal("run metadata contains a credential instead of an auth reference")
			}
		}
	})
	t.Run("tampering fails closed", func(t *testing.T) {
		prepareManagedStubHome(t)
		run := newProcessRun(t, binary)
		createManagedStubInstance(t, binary, "dev", "alpha")
		workspace := t.TempDir()
		paused, code := graphProcess(t, binary, "run", "--run-id", run.id, "--task", "Pause fixture",
			"--builder-instance", "dev", "--workspace", workspace, "--workspace-mode=direct", "--start-paused")
		assertPinned(t, paused, code)
		skill := filepath.Join(run.stateDir, run.id, "tasks", "task", "executors", "dev", "config", "skills", "skill-alpha", "SKILL.md")
		content := readExecutorFile(t, skill)
		if err := os.WriteFile(skill, append(content, []byte("\nUnverified edit")...), 0o600); err != nil {
			t.Fatal(err)
		}
		before := run.files(t)
		rejected, code := run.resume(t, paused.Interrupt.InterruptID, "--resume-build")
		assertRejectedRun(t, rejected, code, "invalid_run_state")
		if !strings.Contains(rejected.Error.Message, "SHA-256 digest mismatch") {
			t.Fatalf("wrong tamper rejection: %+v", rejected.Error)
		}
		run.checkFiles(t, before)
		if _, err := os.Stat(filepath.Join(workspace, "csm-instance-result.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid run snapshot launched the executor: %v", err)
		}
	})
}

func TestSkillMatchesCLIProtocol(t *testing.T) {
	data := readExecutorFile(t, filepath.Join("..", "..", "skills", "csm", "SKILL.md"))
	version := application{registry: builtins.NewRegistry()}.versionInfo()
	wire, err := json.Marshal(version)
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Protocol     string `json:"skill_protocol_version"`
		Schema       int    `json:"storage_schema_version"`
		PlanSchema   int    `json:"task_plan_storage_schema_version"`
		PlanSchemaV2 int    `json:"task_plan_v2_storage_schema_version"`
		Graph        string `json:"graph_version"`
	}
	if err := json.Unmarshal(wire, &info); err != nil {
		t.Fatal(err)
	}
	if info.PlanSchema != storage.PlanSchema || info.PlanSchemaV2 != storage.PlanSchemaV2 {
		t.Fatalf("version reports incorrect plan storage schemas: %+v", info)
	}
	for _, fragment := range []string{
		fmt.Sprintf("`task_plan_storage_schema_version` equal to %d", info.PlanSchema),
		fmt.Sprintf("`task_plan_v2_storage_schema_version` equal to %d", info.PlanSchemaV2),
		`skill_protocol_version: ` + strconv.Quote(info.Protocol), fmt.Sprintf("storage schema `%d`", info.Schema),
		"graph `" + info.Graph + "`", "csm instances list", "csm config init", "--builder-instance",
	} {
		if !bytes.Contains(data, []byte(fragment)) {
			t.Errorf("the CSM skill is missing the CLI contract fragment %q", fragment)
		}
	}
}

func TestCLIWorkspaceModeDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, executor, flag, repository, wantError string
		wantMode                                    workflow.WorkspaceMode
	}{
		{name: "real defaults to worktree", executor: "stub", repository: "git", wantMode: workflow.WorkspaceModeWorktree},
		{name: "real outside Git", executor: "stub", wantError: "--workspace-mode direct"},
		{name: "real with explicit direct", executor: "stub", flag: "direct", wantMode: workflow.WorkspaceModeDirect},
		{name: "real outside Git with explicit worktree", executor: "stub", flag: "worktree", wantError: "requires a Git repository"},
		{name: "fake defaults to direct even in Git", executor: "fake", repository: "git", wantMode: workflow.WorkspaceModeDirect},
		{name: "fake with explicit worktree", executor: "fake", repository: "git", flag: "worktree", wantMode: workflow.WorkspaceModeWorktree},
		{name: "fake with unborn Git", executor: "fake", repository: "unborn", flag: "worktree", wantError: "requires a committed HEAD"},
		{name: "implicit fake uses private directory", wantMode: workflow.WorkspaceModeDirect},
		{name: "worktree without repository", flag: "worktree", wantError: "requires a Git repository"},
		{name: "invalid mode", flag: "other", wantError: "unsupported workspace mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newVersionFixtureRun(t)
			reg := newTestCLIRegistry(t)
			args := []string{"run", "--run-id", run.id, "--task", "Workspace mode fixture", "--start-paused"}
			if tc.flag != "" {
				args = append(args, "--workspace-mode", tc.flag)
			}
			dir := t.TempDir()
			switch tc.repository {
			case "git":
				dir, _ = initWorktreeFixtureRepo(t)
			case "unborn":
				worktreeFixtureGit(t, dir, "init", "-qb", "main")
			}
			var fixture string
			if tc.executor != "" {
				args = append(args, "--builder-executor", tc.executor, "--workspace", dir)
			}
			if tc.executor == "stub" {
				fixture = filepath.Join(t.TempDir(), "stub")
				writeVersionFixture(t, fixture, "stub 1.0.0", 0, successfulStubVersionFixtureBuild)
				args = append(args, stubRunConfigArg(t, fixture))
			}
			result, code := runWithTestRegistry(t, reg, args...)
			if tc.wantError != "" {
				assertRejectedRun(t, result, code, "invalid_request")
				if !strings.Contains(result.Error.Message, tc.wantError) {
					t.Fatalf("unexpected workspace error: %s", result.Error.Message)
				}
				assertWorktreeFixtureAbsent(t, filepath.Join(run.stateDir, run.id))
				if fixture != "" {
					assertWorktreeFixtureAbsent(t, fixture+".probes")
				}
				return
			}
			assertPinned(t, result, code)
			state := readPlanState(t, run.id)
			req := state.Requests["task"]
			if req.WorkspaceMode != tc.wantMode || len(state.Trees) != 0 || state.Delivery != nil || len(state.Results) != 0 {
				t.Fatalf("unexpected prelaunch state %s", req.WorkspaceMode)
			}
			if tc.wantMode == workflow.WorkspaceModeWorktree {
				if state.Repo != dir || state.Base == "" || !strings.Contains(req.Workspace, "/trees/") {
					t.Fatal(req.Workspace)
				}
				assertWorktreeFixtureAbsent(t, req.Workspace)
			} else if tc.executor != "" && req.Workspace != dir {
				t.Fatal(req.Workspace)
			}
		})
	}
}

func initWorktreeFixtureRepo(t *testing.T) (string, string) {
	t.Helper()
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worktreeFixtureGit(t, repo, "init", "-qb", "main")
	writeWorktreeFixtureFile(t, filepath.Join(repo, "source.txt"), "committed\n")
	writeWorktreeFixtureFile(t, filepath.Join(repo, ".gitignore"), "*.ignored\n")
	worktreeFixtureGit(t, repo, "add", "-A")
	worktreeFixtureGit(t, repo, "commit", "-qm", "Base")
	return repo, worktreeFixtureGit(t, repo, "rev-parse", "HEAD")
}

func worktreeFixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	config := []string{"-c", "user.name=Fixture", "-c", "user.email=fixture@local", "-c", "commit.gpgSign=false"}
	cmd := exec.CommandContext(t.Context(), "git", append(config, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, &stderr)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func writeWorktreeFixtureFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertWorktreeFixtureAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected absent path %s, got %v", path, err)
	}
}

func killRecoveryFixture(t *testing.T, cmd *exec.Cmd, barrier string, ready func([]byte) bool) {
	t.Helper()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for deadline := time.Now().Add(10 * time.Second); ; {
		if data, err := os.ReadFile(barrier); err == nil && (ready == nil || ready(data)) {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("crash fixture exited before reaching its barrier: %v, %s", err, &stderr)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("crash fixture did not reach its barrier %q", barrier)
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	err := <-done
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("fixture did not die by SIGKILL: %v, %s", err, &stderr)
	}
}
