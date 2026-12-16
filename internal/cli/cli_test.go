package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
			required := slices.Contains([]string{"interrupt-id", "name", "executor"}, f.Name) ||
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
		result, code := runInProcess(t, t.Context(), "run", "--task", value)
		if code != 0 || result.State.Requirement != value {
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
		version.GoVersion != runtime.Version() || version.StorageSchemaVersion != 13 ||
		version.GraphVersion != "csm-m01.4-v1" || version.SkillProtocolVersion != "m01.5" ||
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
		checkOutcome(t, result, code, 0, workflow.StatusCompleted, "")
		if result.State.PlanVersion != 2 || result.State.Quotas.ReplanCount != 1 {
			t.Fatalf("config %q did not drive a replan: %+v", source, result.State)
		}
	}
	result, code := runInProcess(t, t.Context(), "run", "--task", "simulate a change", "--mock-config", path+".missing")
	checkOutcome(t, result, code, 1, workflow.StatusFailed, "invalid_mock_config")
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
		return executeWorkflowWithPrefix(t, binary, "[CSM] ", flags...)
	}
	run := newProcessRun(t, binary)
	result, code := start(run, runFlags...)
	assertRejectedRun(t, result, code, "write_isolation_required")
	runFlags = append(runFlags, "--allow-weak-isolation", name)
	run = newProcessRun(t, binary)
	result, code = start(run, runFlags...)
	assertRejectedRun(t, result, code, "executor_unverified_environment")
	run = newProcessRun(t, binary)
	override := append(slices.Clone(runFlags), "--planner-mode=external", "--allow-unverified-env")
	pausedOverride, code := start(run, override...)
	assertProcessPause(t, pausedOverride, code, workflow.InterruptPlanRequired, 1, 0)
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
	var meta storage.RunMetadata
	if err := json.Unmarshal(readExecutorFile(t, filepath.Join(run.stateDir, run.id, "run.json")), &meta); err != nil || !meta.BuilderEnvironment.AllowUnverified {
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
	run = newProcessRun(t, binary)
	blocked, exit := start(run, append(slices.Clone(runFlags), "--run-skills-dir", skills)...)
	assertRejectedRun(t, blocked, exit, "capability_admission_denied")
	run = newProcessRun(t, binary)
	bindFixtureAudit(t, plugins, name)
	paused, code := start(run, append(slices.Clone(runFlags), "--planner-mode=external", "--require-live-verified",
		"--run-instructions-file", instructions, "--run-rules-dir", rules, "--run-skills-dir", skills, "--run-mcp-file", mcp)...)
	if paused.Error != nil {
		t.Fatalf("audited selection: %+v", *paused.Error)
	}
	assertProcessPause(t, paused, code, workflow.InterruptPlanRequired, 1, 0)
	meta = storage.RunMetadata{}
	if err := json.Unmarshal(readExecutorFile(t, filepath.Join(run.stateDir, run.id, "run.json")), &meta); err != nil {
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
	built, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", run.resumeArgs(paused.Interrupt.InterruptID, "--plan-json", externalPlanJSON)...)
	assertProcessTerminal(t, built, code, 0, workflow.StatusCompleted)

	instances := filepath.Join(t.TempDir(), "instances")
	runProcessDiscovery(t, binary, 0, new(map[string]any), append([]string{"instances", "create", "--name", "verified", "--executor", name,
		"--instances-dir", instances, "--system-instruction", "Persistent prompt"}, auth...)...)
	var checked verifiedReadiness
	runProcessDiscovery(t, binary, 0, &checked, "instances", "check", "verified", "--instances-dir", instances, "--live-auth")
	if !checked.LiveAuthVerified || checked.Verification == nil || checked.VerificationStatus.Status != "valid" {
		t.Fatalf("explicit instance live check did not report Host evidence: %+v", checked)
	}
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
		args := []string{"run", "--run-id", id, "--task", "Implement the fixture change", "--planner-mode=external",
			"--builder-mode=executor", "--builder-executor", reg.Name, "--allow-weak-isolation", reg.Name, "--workspace", workspace, "--workspace-mode=direct", "--auth-mode", string(auth.Mode)}
		return executeWorkflowWithPrefix(t, binary, "[CSM] ", append(args, extra...)...)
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
		assertProcessPause(t, paused, code, workflow.InterruptPlanRequired, 1, 0)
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
				result, code = executeWorkflowWithPrefix(t, binary, "[CSM] ", "resume", "--run-id", mode.paused.RunID,
					"--interrupt-id", mode.paused.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
				assertRejected(t, result, code, "executor_unverified_environment")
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
	assertProcessPause(t, overridden, code, workflow.InterruptPlanRequired, 1, 0)
	var meta storage.RunMetadata
	metaPath := filepath.Join(os.Getenv("CSM_STATE_DIR"), overridden.RunID, "run.json")
	if err := json.Unmarshal(readExecutorFile(t, metaPath), &meta); err != nil || !meta.BuilderEnvironment.AllowUnverified || meta.BuilderEnvironment.RequireLiveVerified {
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
		paused := run.pauseAtPlanner(t, "--builder-instance", "external", "--instances-dir", instances, "--workspace", repo, "--workspace-mode=worktree")
		var status statusResult
		runProcessDiscovery(t, binary, 0, &status, "runs", "inspect", "--run-id", run.id)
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
			result, code := run.resume(t, paused.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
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
		result, code := run.resume(t, paused.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
		assertProcessTerminal(t, result, code, 0, workflow.StatusCompleted)
		if result.State.BuildResult == nil || result.State.BuildResult.Executor != installed.Name || result.State.CodeCheckpoint == nil || result.State.CodeCheckpoint.CommitSHA == base {
			t.Fatalf("plugin did not produce a worktree checkpoint: %+v", result.State)
		}
		worktree := filepath.Join(run.stateDir, run.id, "worktree")
		if file := readExecutorFile(t, filepath.Join(worktree, "fixture-result.txt")); len(file) == 0 {
			t.Fatal("fixture file is empty")
		}
		assertWorktreeFixtureAbsent(t, filepath.Join(repo, "fixture-result.txt"))
	})

	t.Run("recover detects a detached lock holder", func(t *testing.T) {
		run := newProcessRun(t, binary)
		repo, _ := initWorktreeFixtureRepo(t)
		paused := run.pauseAtPlanner(t, "--builder-executor", installed.Name, "--workspace", repo, "--workspace-mode=worktree",
			`--executor-config={"scenario":"orphan_host_crash"}`)
		dir := filepath.Join(run.stateDir, run.id, "artifacts", "step-001-test-plugin")
		barrier := filepath.Join(dir, "helper.pid")
		cmd := exec.CommandContext(t.Context(), binary, run.resumeArgs(paused.Interrupt.InterruptID, "--plan-json", externalPlanJSON)...)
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
	if version.StorageSchemaVersion != 13 || version.GraphVersion != "csm-m01.4-v1" ||
		version.SkillProtocolVersion != "m01.5" || !slices.Equal(version.Executors, []string{"fake"}) {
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
	useEmptyCLIConfig(t)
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
		currentSchema := fmt.Sprintf(`"storage_schema_version": %d`, storage.StorageSchemaVersion)
		nextSchema := fmt.Sprintf(`"storage_schema_version": %d`, storage.StorageSchemaVersion+1)
		for _, tc := range []struct {
			name, file, before, after, message string
		}{
			{"checkpoint", "checkpoint.bin", "", "tampered", "checkpoint.bin SHA-256"},
			{"trace", "trace.jsonl", "", "tampered", "trace.jsonl SHA-256"},
			{"storage schema", "run.json", currentSchema, nextSchema, "storage schema version"},
			{"graph version", "run.json", `"graph_version": "csm-m01.4-v1"`, `"graph_version": "other-graph"`, "graph version"},
			{"P2 storage schema", "run.json", currentSchema, `"storage_schema_version": 1`, "storage schema version 1 (expected 12 or 13)"},
			{"P3 storage schema", "run.json", currentSchema, `"storage_schema_version": 2`, "storage schema version 2 (expected 12 or 13)"},
			{"P4 storage schema", "run.json", currentSchema, `"storage_schema_version": 3`, "storage schema version 3 (expected 12 or 13)"},
			{"P5 storage schema", "run.json", currentSchema, `"storage_schema_version": 4`, "storage schema version 4 (expected 12 or 13)"},
			{"P6.5 storage schema", "run.json", currentSchema, `"storage_schema_version": 5`, "storage schema version 5 (expected 12 or 13)"},
			{"M01.2 storage schema", "run.json", currentSchema, `"storage_schema_version": 10`, "storage schema version 10 (expected 12 or 13)"},
			{"P3 graph version", "run.json", `"graph_version": "csm-m01.4-v1"`, `"graph_version": "csm-p3-v1"`, `graph version "csm-p3-v1" (expected "csm-m01.4-v1")`},
			{"P2 graph version", "run.json", `"graph_version": "csm-m01.4-v1"`, `"graph_version": "csm-p2-v1"`, `graph version "csm-p2-v1" (expected "csm-m01.4-v1")`},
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
	return executeWorkflowWithPrefix(t, binary, "[MOCK] ", args...)
}

func executeWorkflowWithPrefix(t *testing.T, binary, prefix string, args ...string) (workflow.RunResult, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := processExitCode(t, cmd.Run())
	checkDiagnosticPrefix(t, stderr.String(), prefix, true, true)
	return decodeResult(t, &stdout), code
}

func assertProcessPause(t *testing.T, result workflow.RunResult, code int, kind workflow.InterruptKind, version, segment int) {
	t.Helper()
	assertProcessPauseSimulation(t, result, code, kind, version, segment, true)
}

func assertProcessPauseSimulation(t *testing.T, result workflow.RunResult, code int, kind workflow.InterruptKind, version, segment int, simulated bool) {
	t.Helper()
	if code != 10 || result.OK || result.Status != workflow.StatusInterrupted || result.Error != nil ||
		result.State.Status != workflow.StatusInterrupted || result.State.Error != nil || !result.Trace.FinishedAt.IsZero() || len(result.Trace.Events) == 0 ||
		result.Interrupt == nil || result.Interrupt.Kind != kind || result.Interrupt.PlanVersion != version ||
		result.Interrupt.InterruptID == "" || result.ResumeCount != segment || result.Simulated != simulated || result.ExecutorMode != "hybrid" {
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

func TestCrossProcessP3(t *testing.T) {
	useEmptyCLIConfig(t)
	binary := buildCSM(t)

	t.Run("executor arguments", func(t *testing.T) {
		workspace := t.TempDir()
		file := writeResponseFile(t, "a file is not a workspace")
		for _, tc := range []struct {
			name, message string
			flags         []string
		}{
			{"missing executor", "executor selection", []string{"--workspace", workspace}},
			{"missing workspace", "workspace is required", []string{"--builder-executor", "fake"}},
			{"nonexistent workspace", "inspect workspace", []string{"--builder-executor", "fake", "--workspace", filepath.Join(workspace, "missing")}},
			{"workspace file", "workspace must be a directory", []string{"--builder-executor", "fake", "--workspace", file}},
			{"unknown executor", "unsupported executor", []string{"--builder-executor", "unknown", "--workspace", workspace}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				run := newProcessRun(t, binary)
				got, code := run.run(t, append([]string{"--builder-mode=executor"}, tc.flags...)...)
				assertRejectedRun(t, got, code, "invalid_request")
				if !strings.Contains(got.Error.Message, tc.message) {
					t.Fatalf("error = %+v, want %q", got.Error, tc.message)
				}
				if _, err := os.Stat(filepath.Join(run.stateDir, run.id)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("invalid request created a run directory: %v", err)
				}
			})
		}
		run := newProcessRun(t, binary)
		got, code := run.run(t, "--builder-mode=mock")
		assertProcessTerminal(t, got, code, 0, workflow.StatusCompleted)
		if got.ExecutorMode != "mock" || !got.Simulated || got.State.BuildResult.Observed != nil {
			t.Fatalf("explicit mock mode changed: %+v", got)
		}
	})

	t.Run("external planner and reviewer with explicit executor session continuation", func(t *testing.T) {
		run := newProcessRun(t, binary)
		workspace := filepath.Join(t.TempDir(), "project workspace")
		if err := os.Mkdir(workspace, 0o700); err != nil {
			t.Fatal(err)
		}
		const secret = "p3-inherited-fixture-credential-a063"
		t.Setenv("CSM_FAKE_TEST_TOKEN", secret)

		start := pauseForExecutor(t, run, workspace, `--executor-config={"scenario":"credential_redaction"}`,
			"--builder-idle-timeout=2s", "--builder-approval-mode=never")
		pendingStatus, code := run.status(t)
		assertExecutorStatus(t, pendingStatus, code, workspace, 1, "")
		if pendingStatus.BuilderSession != nil || pendingStatus.BuilderPolicy.IdleTimeoutMs != 2000 ||
			pendingStatus.BuilderPolicy.ApprovalMode != "never" || pendingStatus.BuilderPolicy.SessionAction != workflow.SessionActionNew {
			t.Fatalf("missing persisted executor policy: %+v", pendingStatus)
		}
		first, code := run.resume(t, start.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
		assertProcessPause(t, first, code, workflow.InterruptReviewRequired, 1, 1)
		stepOne := assertExecutorBuild(t, first, run, "step-001-fake", workflow.ExecutionModeBuild)
		session := first.State.BuilderSession
		if session.Action != workflow.SessionActionNew || session.Executor != "fake" {
			t.Fatalf("first build session = %+v", session)
		}
		firstFiles := readExecutorArtifacts(t, stepOne)
		assertIntent(t, run, workspace, stepOne, "step-001-fake", 1, workflow.ExecutionModeBuild, workflow.SessionActionNew, secret)
		if !bytes.Contains(firstFiles["stdout.log"], []byte(secret)) || !strings.Contains(first.State.BuildResult.Reported.Summary, "[REDACTED]") ||
			strings.Contains(first.State.BuildResult.Reported.Summary, secret) {
			t.Fatal("credential fixture did not demonstrate raw artifact and redacted metadata boundaries")
		}
		firstStatus, code := run.status(t)
		assertExecutorStatus(t, firstStatus, code, workspace, 2, "step-001-fake")
		if !reflect.DeepEqual(firstStatus.BuilderSession, session) || !reflect.DeepEqual(firstStatus.BuilderPolicy, pendingStatus.BuilderPolicy) {
			t.Fatalf("session or policy did not persist across resume: %+v", firstStatus)
		}

		before := run.files(t)
		rejected, code := run.resume(t, first.Interrupt.InterruptID, "--decision=revise", "--summary=Revise", "--builder-session-action=recover_turn")
		assertRejected(t, rejected, code, "invalid_arguments")
		run.checkFiles(t, before)

		instance := filepath.Join(run.stateDir, run.id, "executors", "fake")
		sessionDir := filepath.Join(instance, "sessions", session.EnvID)
		for _, dir := range []string{filepath.Join(instance, "config"), sessionDir} {
			assertExecutorFileMode(t, dir, 0o700)
		}
		savedSessionFile := filepath.Join(sessionDir, session.SessionID+".json")
		assertExecutorFileMode(t, savedSessionFile, 0o600)
		var savedSession struct {
			PromptDigest string `json:"prompt_sha256"`
		}
		if err := json.Unmarshal(readExecutorFile(t, savedSessionFile), &savedSession); err != nil || savedSession.PromptDigest == "" {
			t.Fatalf("missing persisted session prompt digest: %+v, %v", savedSession, err)
		}

		second, code := run.resume(t, first.Interrupt.InterruptID, "--decision=revise", "--summary=Revise", "--feedback=Add a check",
			"--builder-session-action=continue")
		assertProcessPause(t, second, code, workflow.InterruptReviewRequired, 1, 2)
		stepTwo := assertExecutorBuild(t, second, run, "step-002-fake", workflow.ExecutionModeReviewRework)
		assertIntent(t, run, workspace, stepTwo, "step-002-fake", 2, workflow.ExecutionModeReviewRework, workflow.SessionActionContinue, secret)
		if second.State.BuilderSession.SessionID != session.SessionID || second.State.BuilderSession.EnvID != session.EnvID ||
			second.State.BuilderSession.Action != workflow.SessionActionContinue ||
			!bytes.Contains(readExecutorFile(t, filepath.Join(stepTwo, "result.json")), []byte("Persisted prompt SHA-256: "+savedSession.PromptDigest)) {
			t.Fatalf("explicit continuation did not use the persisted session: %+v", second.State.BuilderSession)
		}
		sessionFiles, err := os.ReadDir(sessionDir)
		if err != nil || len(sessionFiles) != 1 || sessionFiles[0].Name() != session.SessionID+".json" {
			t.Fatalf("expected one shared session file, got %v, %v", sessionFiles, err)
		}

		third, code := run.resume(t, second.Interrupt.InterruptID, "--decision=revise", "--summary=Revise again", "--feedback=Add another check")
		assertProcessPause(t, third, code, workflow.InterruptReviewRequired, 1, 3)
		stepThree := assertExecutorBuild(t, third, run, "step-003-fake", workflow.ExecutionModeReviewRework)
		assertIntent(t, run, workspace, stepThree, "step-003-fake", 3, workflow.ExecutionModeReviewRework, workflow.SessionActionNew, secret)
		newSession := third.State.BuilderSession
		if newSession.Action != workflow.SessionActionNew || newSession.SessionID == session.SessionID || newSession.EnvID == session.EnvID {
			t.Fatalf("default rework did not start a fresh session: %+v", newSession)
		}
		assertExecutorFileMode(t, filepath.Join(instance, "sessions", newSession.EnvID, newSession.SessionID+".json"), 0o600)
		assertExecutorFileMode(t, savedSessionFile, 0o600)
		if !reflect.DeepEqual(firstFiles, readExecutorArtifacts(t, stepOne)) {
			t.Fatal("rework changed the first step's artifacts")
		}

		done, code := run.resume(t, third.Interrupt.InterruptID, "--decision=approve", "--summary=Ready")
		assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)
		assertProcessLifecycle(t, done, start, first, second, third)
		if !done.Simulated || done.Disclaimer != done.RoleModes.SimulationDisclaimer() ||
			!reflect.DeepEqual(done.State.BuildResult, third.State.BuildResult) || !done.State.VerifyResult.Simulated {
			t.Fatalf("terminal result lost executor observations or simulation disclosure: %+v", done)
		}
		status, code := run.status(t)
		assertExecutorStatus(t, status, code, workspace, 4, "step-003-fake")
		if status.Status != workflow.StatusCompleted || !reflect.DeepEqual(status.BuilderSession, newSession) ||
			!reflect.DeepEqual(status.BuilderPolicy, pendingStatus.BuilderPolicy) || !reflect.DeepEqual(status.State, done.State) {
			t.Fatalf("committed executor status = %+v", status)
		}
		metadataBytes := readExecutorFile(t, filepath.Join(run.stateDir, run.id, "run.json"))
		var metadata storage.RunMetadata
		if err := json.Unmarshal(metadataBytes, &metadata); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(metadataBytes, []byte(secret)) || bytes.Contains(metadataBytes, []byte("CSM_FAKE_TEST_TOKEN")) ||
			metadata.NextStepSeq != 4 || metadata.LastStepID != "step-003-fake" || !bytes.Contains(metadata.BuilderConfig, []byte(`"credential_redaction"`)) ||
			metadata.StorageSchemaVersion != 13 || metadata.GraphVersion != "csm-m01.4-v1" {
			t.Fatal("run metadata leaked the runtime environment or lost P3 fields")
		}
	})

	t.Run("structured executor failures", func(t *testing.T) {
		for _, tc := range []struct {
			scenario, errorCode string
			flags               []string
			exit                int
			status              workflow.Status
		}{
			{"protocol_error", "protocol_error", nil, 1, workflow.StatusFailed},
			{"env_error", "env_error", nil, 1, workflow.StatusFailed},
			{"paused_limit", "paused_limit", nil, 10, workflow.StatusPausedLimit},
			{"happy_path", "policy_unsupported", []string{"--require-native-sandbox"}, 1, workflow.StatusFailed},
			{"happy_path", "policy_unsupported", []string{"--require-network-isolation"}, 1, workflow.StatusFailed},
			{"idle_timeout", "idle_timeout", []string{"--builder-idle-timeout=300ms"}, 124, workflow.StatusTimedOut},
		} {
			name := tc.errorCode
			if len(tc.flags) > 0 {
				name += tc.flags[0]
			}
			t.Run(name, func(t *testing.T) {
				run := newProcessRun(t, binary)
				workspace := t.TempDir()
				if tc.errorCode == "policy_unsupported" {
					result, code := executeWorkflow(t, binary, "run", "--task", "fixture", "--run-id", run.id, "--state-dir", run.stateDir, "--builder-executor=fake", "--workspace", workspace, "--planner-mode=external", tc.flags[0])
					assertRejectedRun(t, result, code, tc.errorCode)
					if _, err := os.Stat(filepath.Join(run.stateDir, run.id)); !os.IsNotExist(err) {
						t.Fatal("unsupported policy reserved a run")
					}
					return
				}
				start := pauseForExecutor(t, run, workspace, append([]string{executorConfigArg(t, map[string]string{"scenario": tc.scenario})}, tc.flags...)...)
				got, code := run.resume(t, start.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
				if tc.status == workflow.StatusPausedLimit {
					if code != tc.exit || got.Status != tc.status || got.Interrupt == nil ||
						got.Interrupt.Kind != workflow.InterruptBuilderPausedLimit || got.Interrupt.Reason != tc.errorCode ||
						got.Interrupt.PausedLimit == nil || got.State.BuildResult != nil ||
						slices.Contains(got.Trace.NodeSequence, "verifier") {
						t.Fatalf("unexpected Builder pause: %+v", got)
					}
					status, code := run.status(t)
					if code != 0 || status.Status != tc.status || !reflect.DeepEqual(status.Interrupt, got.Interrupt) {
						t.Fatalf("Builder pause status lost metadata: %+v", status)
					}
					return
				}
				assertProcessTerminal(t, got, code, tc.exit, tc.status)
				if got.Error == nil || got.Error.Code != tc.errorCode || got.Error.Node != "builder" ||
					got.State.BuildResult != nil || !got.Simulated {
					t.Fatalf("structured executor error %q was lost: %+v", tc.errorCode, got)
				}
				var found bool
				for _, event := range got.Trace.Events {
					if event.Type == workflow.TraceNodeError && event.Node == "builder" {
						found = event.Status == tc.status && reflect.DeepEqual(event.Error, got.Error)
					}
				}
				if !found || slices.Contains(got.Trace.NodeSequence, "verifier") {
					t.Fatalf("failed executor produced an inconsistent trace: %+v", got.Trace)
				}
				status, code := run.status(t)
				if code != 0 || status.Status != tc.status || !reflect.DeepEqual(status.Error, got.Error) ||
					status.State.BuildResult != nil {
					t.Fatalf("status lost the executor error: %+v", status)
				}

			})
		}
	})

	t.Run("SIGKILL preserves intent and prevents resume", func(t *testing.T) {
		run := newProcessRun(t, binary)
		workspace := t.TempDir()
		start := pauseForExecutor(t, run, workspace, `--executor-config={"scenario":"cancel_with_grandchild"}`)
		active := startAtBuilder(t, binary, run.resumeArgs(start.Interrupt.InterruptID, "--plan-json", externalPlanJSON)...)
		artifact := filepath.Join(run.stateDir, run.id, "artifacts", "step-001-fake")
		waitForExecutorCondition(t, "fake grandchild to start", func() bool {
			data, err := os.ReadFile(filepath.Join(artifact, "stdout.log"))
			return err == nil && strings.Contains(string(data), "fake grandchild ready")
		})
		lock, err := os.OpenFile(filepath.Join(artifact, "grandchild.lock"), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("expected the live grandchild to hold its lock: %v", err)
		}
		live, code := run.status(t)
		assertExecutorStatus(t, live, code, workspace, 2, "step-001-fake")
		if live.Status != workflow.StatusRunning || !live.ActiveLock {
			t.Fatalf("executor run was not active before SIGKILL: %+v", live)
		}
		assertIntent(t, run, workspace, artifact, "step-001-fake", 1, workflow.ExecutionModeBuild, workflow.SessionActionNew, "")
		intent := readExecutorFile(t, filepath.Join(artifact, "intent.json"))

		if err := active.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		<-active.done
		var exitErr *exec.ExitError
		if !errors.As(active.waitErr, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL || active.stdout.Len() != 0 {
			t.Fatalf("expected SIGKILL during executor execution, got %v and %q", active.waitErr, &active.stdout)
		}
		waitForExecutorCondition(t, "the orphaned process group to release the grandchild lock", func() bool {
			err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
				t.Fatal(err)
			}
			return err == nil
		})
		status, code := run.status(t)
		assertExecutorStatus(t, status, code, workspace, 2, "step-001-fake")
		if status.Status != workflow.StatusRunning || status.ActiveLock || status.State.BuildResult != nil {
			t.Fatalf("unexpected abandoned run status: %+v", status)
		}
		before := run.files(t)
		rejected, code := run.resume(t, start.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
		assertRejected(t, rejected, code, "invalid_run_state")
		run.checkFiles(t, before)
		if after := readExecutorFile(t, filepath.Join(artifact, "intent.json")); !bytes.Equal(intent, after) {
			t.Fatal("SIGKILL or rejected resume changed the pre-launch intent")
		}
	})
}

func pauseForExecutor(t *testing.T, run processRun, workspace string, flags ...string) workflow.RunResult {
	t.Helper()
	return run.pauseAtPlanner(t, append([]string{
		"--reviewer-mode=external", "--builder-mode=executor", "--builder-executor=fake", "--workspace", workspace,
	}, flags...)...)
}

func assertExecutorStatus(t *testing.T, status statusResult, code int, workspace string, seq int, stepID string) {
	t.Helper()
	if code != 0 || status.Workspace != workspace || status.ExecutorSelection.Builder != "fake" ||
		status.RoleModes.Builder != workflow.RoleModeExecutor || status.ExecutorMode != "hybrid" ||
		status.BuilderPolicy == nil || status.NextStepSeq != seq || status.LastStepID != stepID ||
		!status.Simulated || status.Disclaimer != status.RoleModes.SimulationDisclaimer() {
		t.Fatalf("executor status exit %d: %+v", code, status)
	}
}

func assertExecutorBuild(t *testing.T, result workflow.RunResult, run processRun, stepID string, mode workflow.ExecutionMode) string {
	t.Helper()
	build := result.State.BuildResult
	if build == nil || build.ExecutionMode != mode || build.Executor != "fake" || !build.Simulated || build.Reported == nil ||
		!build.Reported.Unverified || len(build.Reported.FilesChanged) == 0 || len(build.Reported.CommandsRun) == 0 ||
		build.Observed == nil || build.Observed.Session == nil || build.Observed.Session.SessionID == "" ||
		!reflect.DeepEqual(build.Observed.Session, result.State.BuilderSession) || build.Observed.StepID != stepID ||
		build.Observed.ExitCode != 0 || build.Observed.StdoutBytes == 0 || build.Observed.EffectiveProgressCount == 0 ||
		build.Observed.SecurityBoundary.NativeSandboxEnforced || build.Observed.SecurityBoundary.NetworkIsolated ||
		build.Observed.SecurityBoundary.SandboxMode != "none" || !result.State.VerifyResult.Simulated {
		t.Fatalf("missing or incorrect executor build metadata: %+v", build)
	}
	wantDir := filepath.Join(run.stateDir, run.id, "artifacts", stepID)
	if build.Observed.ArtifactDir != wantDir || !reflect.DeepEqual(result.Interrupt.ReviewerInput.BuildResult, *build) {
		t.Fatalf("artifact path or reviewer input lost builder observation: %+v", build.Observed)
	}
	for _, path := range []string{build.Observed.StdoutLog, build.Observed.StderrLog, build.Observed.OutputFile} {
		if filepath.Dir(path) != wantDir {
			t.Fatalf("observed artifact outside the step directory: %q", path)
		}
		assertExecutorFileMode(t, path, 0o600)
	}
	return wantDir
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

func TestCrossProcessP4(t *testing.T) {
	binary := buildTestCLI(t)
	for _, missingSession := range []bool{false, true} {
		name := "continue"
		if missingSession {
			name = "continue_missing_session"
		}
		t.Run(name, func(t *testing.T) {
			run := newProcessRun(t, binary)
			home, workspace := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("CSM_CONFIG", "")
			t.Setenv("STUB_API_KEY", "csm-p4-offline-api-key")
			authDir := filepath.Join(home, ".stub")
			if err := os.Mkdir(authDir, 0o700); err != nil {
				t.Fatal(err)
			}
			auth := filepath.Join(authDir, "auth.json")
			const authFixture = `{"tokens":{"access_token":"csm-p4-desktop-auth-fixture"}}`
			if err := os.WriteFile(auth, []byte(authFixture), 0o600); err != nil {
				t.Fatal(err)
			}
			cfgDir := filepath.Join(home, ".csm")
			if err := os.Mkdir(cfgDir, 0o700); err != nil {
				t.Fatal(err)
			}
			var cfg stubRuntimeFixture
			cfg.DefaultModel, cfg.DefaultEffort = "offline-model", "high"
			cfg.Stub.InstanceName, cfg.Stub.BinaryPath = "offline-stub", cliFakeStub(t)
			cfg.Stub.AuthSource = auth
			cfg.Stub.Proxy.HTTPSProxy = "http://proxy.invalid:8888"
			cfg.Stub.Proxy.NOProxy = "internal.invalid"
			cfg.Stub.PreflightTimeoutMs = 2400
			cfgPath := filepath.Join(cfgDir, "config.json")
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
				t.Fatal(err)
			}

			args := []string{"run", "--run-id", run.id, "--task", "Execute the offline fixture",
				"--planner-mode=external", "--reviewer-mode=external", "--builder-executor=stub", "--workspace", workspace, "--workspace-mode=direct"}
			var stdout, stderr bytes.Buffer
			cmd := exec.CommandContext(t.Context(), binary, args...)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			code := processExitCode(t, cmd.Run())
			start := decodeResult(t, &stdout)
			assertProcessPause(t, start, code, workflow.InterruptPlanRequired, 1, 0)
			if !strings.Contains(stderr.String(), "[CSM] planner started") || strings.Contains(stderr.String(), "[MOCK]") {
				t.Fatalf("unexpected real executor log prefix: %s", &stderr)
			}
			if err := os.Remove(cfgPath); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CSM_CONFIG", filepath.Join(home, "missing-resume-config.json"))

			resume := func(id string, flags ...string) (workflow.RunResult, int) {
				t.Helper()
				return executeWorkflowWithPrefix(t, binary, "[CSM] ", run.resumeArgs(id, flags...)...)
			}
			first, code := resume(start.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
			assertProcessPause(t, first, code, workflow.InterruptReviewRequired, 1, 1)
			checkBuild := func(result workflow.RunResult, action workflow.SessionAction) {
				t.Helper()
				build := result.State.BuildResult
				if build == nil || build.Simulated || build.Executor != "stub" || build.Observed == nil ||
					build.Observed.Usage != (workflow.TokenUsage{
						InputTokens: 15, CachedInputTokens: 5, UncachedInputTokens: 10, OutputTokens: 3, TotalTokens: 18,
						ReasoningOutputTokens: 2, Known: true,
					}) ||
					build.Observed.Session == nil || build.Observed.Session.SessionID != "cli-offline-thread" || build.Observed.Session.Action != action ||
					result.State.VerifyResult == nil || !result.State.VerifyResult.Simulated ||
					!strings.Contains(result.Disclaimer, "real code execution") || !strings.Contains(result.Disclaimer, "Mock Verifier") {
					t.Fatalf("missing Stub observations or simulation disclosure: %+v", result)
				}
			}
			checkBuild(first, workflow.SessionActionNew)
			status, code := run.status(t)
			var persisted stubConfigFixture
			configErr := json.Unmarshal(status.BuilderConfig, &persisted)
			persisted.AuthSource = status.BuilderAuth.AuthSource
			if code != 0 || configErr != nil || persisted != cfg.Stub ||
				status.ExecutorSelection.BuilderInstance != cfg.Stub.InstanceName || status.BuilderPolicy == nil || status.BuilderPolicy.Model != cfg.DefaultModel || status.BuilderPolicy.Effort != cfg.DefaultEffort {
				t.Fatalf("persisted config did not round-trip (exit %d): %+v", code, status)
			}
			session := filepath.Join(run.stateDir, run.id, "executors", cfg.Stub.InstanceName, "sessions", first.State.BuilderSession.EnvID)
			if missingSession {
				if err := os.Remove(filepath.Join(session, "session")); err != nil {
					t.Fatal(err)
				}
			}

			next, code := resume(first.Interrupt.InterruptID, "--decision=revise", "--summary=Revise the fixture",
				"--feedback=Make a follow-up change", "--builder-session-action=continue")
			if missingSession {
				assertProcessTerminal(t, next, code, 1, workflow.StatusFailed)
				if next.State.BuildResult != nil || next.Error == nil || next.Error.Code != "execution_error" || next.Error.Diagnostics == nil ||
					next.Error.Diagnostics.ExitCode != 44 || next.Error.Diagnostics.StepID != "step-002-stub" ||
					next.Error.Diagnostics.StderrLog == "" || next.Error.Diagnostics.OutputFile != "" ||
					!strings.Contains(next.Error.Diagnostics.StderrTail, "[REDACTED]") ||
					strings.Contains(next.Error.Diagnostics.StderrTail, "csm-p4-desktop-auth-fixture") {
					t.Fatalf("resume diagnostics were lost: %+v", next)
				}
				if _, err := os.Stat(filepath.Join(session, "session")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("failed resume fell back to a new thread")
				}
			} else {
				assertProcessPause(t, next, code, workflow.InterruptReviewRequired, 1, 2)
				checkBuild(next, workflow.SessionActionContinue)
				done, code := resume(next.Interrupt.InterruptID, "--decision=approve", "--summary=Approve the fixture")
				assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)
				checkBuild(done, workflow.SessionActionContinue)
			}
			final, code := run.status(t)
			if code != 0 || final.TokenUsage == nil || final.TokenUsage.LastStep == nil || len(final.TokenUsage.Steps) != 2 {
				t.Fatalf("missing final Stub step usage: %+v (%d)", final.TokenUsage, code)
			}
			usage := final.TokenUsage
			completeness, known := "complete", 2
			if missingSession {
				completeness, known = "partial", 1
			}
			if usage.LastStep.Known == missingSession || usage.LastStep.OK == missingSession ||
				usage.RunTotal.Completeness != completeness || usage.RunTotal.KnownSteps != known ||
				usage.RunTotal.Scope != "executor_only" || !usage.RunTotal.ExcludesExternalRoles ||
				usage.RunTotal.InputTokens != int64(15*known) || usage.RunTotal.CachedInputTokens != int64(5*known) ||
				usage.RunTotal.UncachedInputTokens != int64(10*known) || !usage.RunTotal.UncachedInputKnown ||
				usage.RunTotal.ReasoningOutputTokens != int64(2*known) || usage.RunTotal.TotalTokens != int64(18*known) {
				t.Fatalf("wrong cumulative Stub usage: %+v", usage)
			}
			var meta storage.RunMetadata
			data = readExecutorFile(t, filepath.Join(run.stateDir, run.id, "run.json"))
			if err := json.Unmarshal(data, &meta); err != nil || meta.StorageSchemaVersion != 13 || meta.GraphVersion != "csm-m01.4-v1" ||
				bytes.Contains(data, []byte("csm-p4-offline-api-key")) || bytes.Contains(data, []byte("csm-p4-desktop-auth-fixture")) {
				t.Fatal("invalid persisted Stub metadata or leaked credentials")
			}
			if string(readExecutorFile(t, auth)) != authFixture {
				t.Fatal("host auth.json changed")
			}
		})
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
		"--planner-mode=external", "--builder-executor", "stub", executorConfigArg(t, map[string]string{"binary_path": binary}), "--workspace", workspace, "--workspace-mode=direct")
	assertProcessPause(t, paused, code, workflow.InterruptPlanRequired, 1, 0)
	if err := os.WriteFile(binary, sentinel, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{{"status"}, {"runs", "inspect"}} {
		var status statusResult
		readDiscoveryWithRegistry(t, reg, 0, &status, append(command, "--run-id", paused.RunID)...)
		if status.BuilderCLIVersion.Normalized != "1.0.0" || status.BuilderCLIVersion.BinarySHA256 == "" {
			t.Fatalf("missing version pin in %v: %+v", command, status.BuilderCLIVersion)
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
			base := []string{"run", "--task", "Fixture", "--planner-mode=external", "--builder-executor", tc.adapter,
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
			assertProcessPause(t, result, code, workflow.InterruptPlanRequired, 1, 0)
			var status statusResult
			readDiscoveryWithRegistry(t, reg, 0, &status, "status", "--run-id", run.id)
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				t.Fatal(err)
			}
			pin := status.BuilderCLIVersion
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
				done, code := runWithTestRegistry(t, reg, run.resumeArgs(result.Interrupt.InterruptID, "--plan-json", externalPlanJSON)...)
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
			kind, reply := workflow.InterruptPlanRequired, []string{"--plan-json", externalPlanJSON}
			if tc.decision == "" {
				args = append(args, "--planner-mode=external")
			} else {
				args = append(args, "--reviewer-mode=external")
				kind, reply = workflow.InterruptReviewRequired, []string{"--decision", tc.decision, "--summary", "Review fixture", "--feedback", "Try again"}
			}
			if tc.initialVersion != "1.0.0" {
				args = append(args, "--allow-unverified-cli")
			}
			paused, code := runWithTestRegistry(t, reg, args...)
			assertProcessPause(t, paused, code, kind, 1, 0)
			before := run.files(t)
			writeVersionFixture(t, path, tc.currentOutput, 0, "# Replacement with different bytes.\nexit 92")
			if tc.initialVersion != "1.0.0" {
				rejected, code := runWithTestRegistry(t, reg, run.resumeArgs(paused.Interrupt.InterruptID, append(slices.Clone(reply), "--allow-unverified-cli")...)...)
				assertRejected(t, rejected, code, "invalid_arguments")
				run.checkFiles(t, before)
			}
			rejected, code := runWithTestRegistry(t, reg, run.resumeArgs(paused.Interrupt.InterruptID, reply...)...)
			assertRejected(t, rejected, code, tc.wantError)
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
				args = append(args, "--reviewer-mode=external")
				kind, reply = workflow.InterruptReviewRequired, []string{"--decision=approve", "--summary=Approved"}
				status, wantExit = workflow.StatusCompleted, 0
			} else {
				args = append(args, "--planner-mode=external")
			}
			paused, code := runWithTestRegistry(t, reg, args...)
			assertProcessPause(t, paused, code, kind, 1, 0)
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
			if !bytes.Equal(readExecutorFile(t, path+".probes"), probes) || done.State.Quotas != paused.State.Quotas {
				t.Fatalf("non-Builder resume probed the CLI or changed quotas: %+v", done.State.Quotas)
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
			result, code := runWithTestRegistry(t, reg, "run", "--task", "Fixture",
				"--run-id", run.id, "--mock-scenario=verify_rework", "--builder-executor=stub",
				stubRunConfigArg(t, path), "--workspace", t.TempDir(), "--workspace-mode=direct")
			assertProcessTerminal(t, result, code, 1, workflow.StatusFailed)
			if result.Error == nil || result.Error.Code != "executor_version_changed" || result.Error.Node != "builder" {
				t.Fatalf("unexpected pre-launch guard failure: %+v", result.Error)
			}
			var status statusResult
			readDiscoveryWithRegistry(t, reg, 0, &status, "status", "--run-id", run.id)
			if status.NextStepSeq != 2 || status.LastStepID != "step-001-stub" ||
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
			if test.args[0] == "run" && !strings.Contains(stdout.String(), "localhost 127.0.0.1") {
				t.Fatalf("proxy hostname was lost from run output: %s", &stdout)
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
		run := storage.RunMetadata{RunID: id, Status: status, RoleModes: workflow.DefaultRoleModes()}
		if err := store.Commit(run, workflow.ExecutionTrace{StartedAt: base}); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, id, "run.json")
		if err := json.Unmarshal(readExecutorFile(t, path), &run); err != nil {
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

	pending, code := runInProcess(t, t.Context(), "run", "--task", "Pause for external planning", "--run-id", "pending", "--planner-mode", "external")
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
	for _, id := range []string{"healthy-a", "healthy-b", "active", "crashed", "pending"} {
		item := items[id]
		if !item.Compatible || !item.Readable || item.Error != "" || item.StorageSchemaVersion != 13 || item.GraphVersion != "csm-m01.4-v1" {
			t.Errorf("healthy item %s: %+v", id, item)
		}
	}
	if !items["active"].ActiveLock || items["crashed"].ActiveLock ||
		items["active"].Status != workflow.StatusRunning || items["crashed"].Status != workflow.StatusRunning ||
		items["pending"].PendingInterruptKind != workflow.InterruptPlanRequired || items["pending"].RoleModes.Planner != workflow.RoleModeExternal {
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
		if failure.Error == nil || failure.Error.Code != "invalid_run_state" ||
			!strings.Contains(failure.Error.Message, fmt.Sprintf("storage schema version %d (expected 12 or 13)", schema)) {
			t.Fatalf("csm %v returned %+v", args, failure.Error)
		}
	}
	if !bytes.Equal(before, readExecutorFile(t, path)) {
		t.Fatal("legacy run metadata changed")
	}
}

func TestCLIRunsInspectMultiStep(t *testing.T) {
	binary := buildCSM(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_CONFIG", "")
	run := newProcessRun(t, binary)
	result, code := run.run(t, "--builder-executor", "fake", "--workspace", t.TempDir(), "--mock-scenario", "verify_rework")
	assertProcessTerminal(t, result, code, 0, workflow.StatusCompleted)

	args := []string{"--run-id", run.id, "--state-dir", run.stateDir}
	getStatus := func(command ...string) []byte {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := Run(t.Context(), append(command, args...), &stdout, &stderr); code != 0 || stderr.Len() != 0 {
			t.Fatalf("%v: exit %d, stdout %q, stderr %q", command, code, &stdout, &stderr)
		}
		return stdout.Bytes()
	}
	status := getStatus("status")
	if inspected := getStatus("runs", "inspect"); !bytes.Equal(status, inspected) {
		t.Fatalf("runs inspect differs from status: %s and %s", inspected, status)
	}
	var snapshot statusResult
	if err := json.Unmarshal(status, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.TokenUsage == nil {
		t.Fatal("status did not report token usage")
	}
	usage := snapshot.TokenUsage
	if len(usage.Steps) != 2 || usage.LastStep == nil || usage.LastStep.StepID != "step-002-fake" ||
		usage.LastStep.ExecutionMode != workflow.ExecutionModeVerifyRework || usage.LastStep.Usage.TotalTokens != 30 ||
		usage.RunTotal.Completeness != "complete" || usage.RunTotal.Scope != "executor_only" ||
		!usage.RunTotal.ExcludesExternalRoles || usage.RunTotal.KnownSteps != 2 || usage.RunTotal.TotalTokens != 60 ||
		!usage.RunTotal.UncachedInputKnown || usage.RunTotal.UncachedInputTokens != 40 {
		t.Fatalf("multiple steps in one invocation: %+v", usage)
	}
	for _, step := range usage.Steps {
		assertExecutorFileMode(t, filepath.Join(run.stateDir, run.id, "artifacts", step.StepID, "usage.json"), 0o600)
	}

	// Recreate the observable state of a pre-P4.5 v3 run. The snapshot
	// retains only the most recent build's usage.
	for _, step := range usage.Steps {
		if err := os.Remove(filepath.Join(run.stateDir, run.id, "artifacts", step.StepID, "usage.json")); err != nil {
			t.Fatal(err)
		}
	}
	metaPath := filepath.Join(run.stateDir, run.id, "run.json")
	var meta storage.RunMetadata
	if err := json.Unmarshal(readExecutorFile(t, metaPath), &meta); err != nil {
		t.Fatal(err)
	}
	legacy := &meta.StateSnapshot.BuildResult.Observed.Usage
	legacy.Known, legacy.UncachedInputTokens = false, 0
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(getStatus("runs", "inspect"), &snapshot); err != nil {
		t.Fatal(err)
	}
	usage = snapshot.TokenUsage
	if usage.LastStep == nil || !usage.LastStep.Known || usage.LastStep.Usage.UncachedInputTokens != 20 ||
		usage.RunTotal.Completeness != "partial" || usage.RunTotal.TotalTokens != 30 ||
		usage.RunTotal.KnownSteps != 1 || usage.RunTotal.UnknownSteps != 1 {
		t.Fatalf("pre-P4.5 v3 usage fallback: %+v", usage)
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
	call(10, &paused, "run", "--task", "Implement fixture", "--run-id", "fixture-run", "--planner-mode", "external",
		"--builder-instance", "fixture", "--workspace", t.TempDir(), "--workspace-mode=direct", "--executor-config", `{"label":"cli"}`)
	assertProcessPause(t, paused, 10, workflow.InterruptPlanRequired, 1, 0)
	var done workflow.RunResult
	call(0, &done, "resume", "--run-id", "fixture-run", "--interrupt-id", paused.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
	if !done.OK || !done.Simulated || done.State.BuildResult == nil || done.State.BuildResult.Executor != "dummy" ||
		done.State.BuildResult.Summary != "cli/instance-model/global-effort" {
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
	if err := runs.Commit(storage.RunMetadata{
		RunID: "held", Status: workflow.StatusRunning, RoleModes: workflow.RoleModes{Builder: workflow.RoleModeExecutor},
		Workspace: t.TempDir(), ExecutorSelection: workflow.ExecutorSelection{Builder: "fake", BuilderInstance: "dev"},
		BuilderConfig: json.RawMessage(`{"scenario":"happy_path"}`),
	}, workflow.ExecutionTrace{}); err != nil {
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
	if done.State.BuildResult == nil || done.State.BuildResult.Summary != sentinel || done.State.BuildResult.Observed == nil ||
		done.State.BuildResult.Observed.ExitCode != 0 ||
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
		paused, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", "run", "--run-id", run.id, "--task", "Alpha fixture",
			"--builder-instance", "dev-a", "--workspace", alphaWorkspace, "--workspace-mode=direct", "--planner-mode", "external",
			"--builder-model", "alpha-override", `--executor-config={"proxy":{"all_proxy":"socks5://alpha-override.invalid"}}`)
		assertProcessPause(t, paused, code, workflow.InterruptPlanRequired, 1, 0)
		beta, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", "run", "--run-id", "beta-run", "--task", "Beta fixture",
			"--builder-instance", "dev-b", "--workspace", betaWorkspace, "--workspace-mode=direct")
		assertManagedBuild(t, code, beta, betaWorkspace, "beta")
		alpha, code := run.status(t)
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
		done, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", run.resumeArgs(paused.Interrupt.InterruptID, "--plan-json", externalPlanJSON)...)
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
		paused, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", "run", "--run-id", run.id, "--task", "Pause fixture",
			"--builder-instance", "dev", "--workspace", workspace, "--workspace-mode=direct", "--planner-mode", "external")
		assertProcessPause(t, paused, code, workflow.InterruptPlanRequired, 1, 0)
		skill := filepath.Join(run.stateDir, run.id, "executors", "dev", "config", "skills", "skill-alpha", "SKILL.md")
		content := readExecutorFile(t, skill)
		if err := os.WriteFile(skill, append(content, []byte("\nUnverified edit")...), 0o600); err != nil {
			t.Fatal(err)
		}
		before := run.files(t)
		rejected, code := run.resume(t, paused.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
		assertRejected(t, rejected, code, "invalid_run_state")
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
		{name: "mock defaults to direct", wantMode: workflow.WorkspaceModeDirect},
		{name: "mock rejects worktree", flag: "worktree", wantError: "requires an executor Builder"},
		{name: "invalid mode", flag: "other", wantError: "unsupported workspace mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newVersionFixtureRun(t)
			reg := newTestCLIRegistry(t)
			args := []string{"run", "--run-id", run.id, "--task", "Workspace mode fixture", "--planner-mode=external"}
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
			assertProcessPause(t, result, code, workflow.InterruptPlanRequired, 1, 0)
			var status statusResult
			readDiscoveryWithRegistry(t, reg, 0, &status, "status", "--run-id", run.id)
			if status.WorkspaceSpec.Mode != tc.wantMode {
				t.Fatalf("workspace spec = %+v", status.WorkspaceSpec)
			}
			runDir, err := filepath.EvalSymlinks(filepath.Join(run.stateDir, run.id))
			if err != nil {
				t.Fatal(err)
			}
			worktree := filepath.Join(runDir, "worktree")
			if tc.wantMode == workflow.WorkspaceModeWorktree {
				if status.Workspace != worktree || status.WorkspaceSpec.WorktreePath != worktree ||
					status.WorkspaceSpec.Branch != "csm/"+run.id || status.WorkspaceSpec.RepoRoot != dir ||
					status.CodeCheckpoint != nil || status.Delivery != nil {
					t.Fatalf("unexpected worktree snapshot before build: %+v", status)
				}
				var manifest workflow.CodeCheckpointManifest
				readDiscoveryWithRegistry(t, reg, 0, &manifest, "runs", "checkpoints", "--run-id", run.id)
				if manifest.BaseCommit != status.WorkspaceSpec.BaseCommit || manifest.ActiveHead != manifest.BaseCommit ||
					len(manifest.Checkpoints) != 0 || len(manifest.Rollbacks) != 0 {
					t.Fatalf("initial manifest = %+v", manifest)
				}
			} else {
				assertWorktreeFixtureAbsent(t, worktree)
				assertWorktreeFixtureAbsent(t, filepath.Join(runDir, "checkpoints.json"))
				if tc.executor != "" && status.Workspace != dir {
					t.Fatalf("direct workspace = %q, want %q", status.Workspace, dir)
				}
			}
		})
	}
}

func TestCrossProcessP7aWorktrees(t *testing.T) {
	useEmptyCLIConfig(t)
	binary := buildTestCLI(t)
	t.Run("delivery", func(t *testing.T) { testWorktreeDelivery(t, binary) })
	t.Run("rollback", func(t *testing.T) { testWorktreeRollback(t, binary) })
	t.Run("exclusive Git state", func(t *testing.T) { testWorktreeBuilderGitViolation(t, binary) })
	t.Run("live and failed inspection", func(t *testing.T) { testDirtyWorktreeInspection(t, binary) })
	t.Run("pre-resume integrity", func(t *testing.T) { testWorktreeResumeIntegrity(t, binary) })
	t.Run("safe cleanup", func(t *testing.T) { testWorktreeCleanup(t, binary) })
	t.Run("checkpoint ref GC protection", func(t *testing.T) { testWorktreeCheckpointRefGCProtection(t, binary) })
	t.Run("legacy P7c worktree stays listed and fails closed", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, "printf 'legacy edit\n' > legacy.txt\n"+successfulStubVersionFixtureBuild)
		repo, _ := initWorktreeFixtureRepo(t)
		args := append(worktreeRunArgs(t, run, repo, fixture), "--reviewer-mode=external")
		paused, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
		assertProcessPause(t, paused, code, workflow.InterruptReviewRequired, 1, 0)
		path := filepath.Join(run.stateDir, run.id, "run.json")
		var meta storage.RunMetadata
		if err := json.Unmarshal(readExecutorFile(t, path), &meta); err != nil {
			t.Fatal(err)
		}
		meta.StorageSchemaVersion, meta.GraphVersion = 8, "csm-p7c-v1"
		data, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		writeWorktreeFixtureFile(t, path, string(data))
		before := run.files(t)
		var list storage.RunListResult
		runProcessDiscovery(t, binary, 0, &list, "runs", "list")
		if len(list.Runs) != 1 || list.Runs[0].RunID != run.id || list.Runs[0].Compatible || !list.Runs[0].Readable ||
			list.Runs[0].StorageSchemaVersion != 8 || list.Runs[0].GraphVersion != "csm-p7c-v1" {
			t.Fatalf("legacy P7c worktree list: %+v", list)
		}
		assertLegacyRunRejected(t, run, paused.Interrupt.InterruptID, 8)
		run.checkFiles(t, before)
	})
}

func testWorktreeDelivery(t *testing.T, binary string) {
	run, fixture := newWorktreeFixtureRun(t, binary, `
test "$(/bin/cat source.txt)" = "committed"
test ! -e local.txt
if [ -f implementation.txt ]; then
	printf 'review repair\n' > revision.txt
else
	printf 'first implementation\n' > implementation.txt
fi
`+successfulStubVersionFixtureBuild)
	repo, base := initWorktreeFixtureRepo(t)
	writeWorktreeFixtureFile(t, filepath.Join(repo, "source.txt"), "local edit\n")
	writeWorktreeFixtureFile(t, filepath.Join(repo, "local.txt"), "untracked\n")
	mainBefore := worktreeFixtureGit(t, repo, "status", "--porcelain")
	args := append(worktreeRunArgs(t, run, repo, fixture), "--reviewer-mode=external")
	var stdout, stderr bytes.Buffer
	process := exec.CommandContext(t.Context(), binary, args...)
	process.Stdout, process.Stderr = &stdout, &stderr
	code := processExitCode(t, process.Run())
	first := decodeResult(t, &stdout)
	assertProcessPause(t, first, code, workflow.InterruptReviewRequired, 1, 0)
	if !strings.Contains(stderr.String(), "Warning: main repository has 2 uncommitted changes") ||
		!strings.Contains(stderr.String(), "committed HEAD "+base) {
		t.Fatalf("worktree creation did not disclose the dirty main repository: %s", &stderr)
	}
	status, code := run.status(t)
	spec := status.WorkspaceSpec
	if code != 0 || !spec.MainRepoDirtyAtStart || spec.MainRepoDirtyCount != 2 ||
		spec.BaseCommit != base || spec.Branch != "csm/"+run.id || !strings.Contains(spec.IsolationNote, "OS sandbox") ||
		!reflect.DeepEqual(status.CodeCheckpoint, first.Interrupt.ReviewerInput.CodeCheckpoint) {
		t.Fatalf("worktree status did not expose the first checkpoint: %+v", status)
	}
	if got := string(readExecutorFile(t, filepath.Join(spec.WorktreePath, "source.txt"))); got != "committed\n" {
		t.Fatalf("worktree source content = %q", got)
	}
	assertWorktreeFixtureAbsent(t, filepath.Join(spec.WorktreePath, "local.txt"))
	second, code := run.resumeWorktree(t, first, "--review-json", `{"decision":"revise","summary":"Repair requested"}`)
	assertProcessPause(t, second, code, workflow.InterruptReviewRequired, 1, 1)
	var manifest workflow.CodeCheckpointManifest
	runProcessDiscovery(t, binary, 0, &manifest, "runs", "checkpoints", "--run-id", run.id)
	if len(manifest.Checkpoints) != 2 || manifest.Checkpoints[0].Kind != workflow.CodeCheckpointPostBuild ||
		manifest.Checkpoints[1].Kind != workflow.CodeCheckpointPostReviewRepair ||
		manifest.Checkpoints[1].ParentSHA != manifest.Checkpoints[0].CommitSHA ||
		manifest.Checkpoints[1].StepID != "step-002-stub" ||
		manifest.ActiveHead != manifest.Checkpoints[1].CommitSHA || len(manifest.Rollbacks) != 0 {
		t.Fatalf("unexpected revision checkpoints: %+v", manifest)
	}
	assertExecutorFileMode(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"), 0o600)

	var diff runDiffResult
	runProcessDiscovery(t, binary, 0, &diff, "runs", "diff", "--run-id", run.id, "--from", "cp-001", "--to", "head")
	if diff.FromSHA != manifest.Checkpoints[0].CommitSHA || diff.ToSHA != manifest.ActiveHead ||
		!strings.Contains(diff.Patch, "+review repair") || !slices.Equal(diff.DiffStat.Files, []string{"revision.txt"}) {
		t.Fatalf("unexpected review diff: %+v", diff)
	}
	probes := readExecutorFile(t, fixture+".probes")
	if err := os.Remove(fixture); err != nil {
		t.Fatal(err)
	}
	dirtyFile := filepath.Join(spec.WorktreePath, "pending.txt")
	writeWorktreeFixtureFile(t, dirtyFile, "uncommitted\n")
	before := run.files(t)
	rejected, code := run.resumeWorktree(t, second, "--decision=approve", "--summary=Approved")
	assertRejected(t, rejected, code, "git_state_violation")
	run.checkFiles(t, before)
	if err := os.Remove(dirtyFile); err != nil {
		t.Fatal(err)
	}
	done, code := run.resumeWorktree(t, second, "--decision=approve", "--summary=Approved")
	assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)
	delivery := done.Delivery
	if delivery == nil || !reflect.DeepEqual(delivery, done.State.Delivery) || delivery.Branch != spec.Branch ||
		delivery.FinalCommit != manifest.ActiveHead || !delivery.WorktreeClean ||
		delivery.CodeVerified || delivery.VerificationMode != workflow.RoleModeMock || !strings.Contains(delivery.VerificationNote, "Mock Verifier") ||
		len(delivery.Limitations) != 4 || !delivery.MainRepoDirtyAtStart || delivery.MainRepoDirtyCount != 2 ||
		!slices.Equal(delivery.DiffStat.Files, []string{"implementation.txt", "revision.txt"}) {
		t.Fatalf("unexpected delivery summary: %+v", delivery)
	}
	var inspect statusResult
	runProcessDiscovery(t, binary, 0, &inspect, "runs", "inspect", "--run-id", run.id)
	if !reflect.DeepEqual(inspect.Delivery, delivery) || inspect.CodeCheckpoint == nil ||
		inspect.CodeCheckpoint.ID != "cp-002" || !bytes.Equal(probes, readExecutorFile(t, fixture+".probes")) {
		t.Fatalf("inspection lost delivery or ran an executor probe: %+v", inspect)
	}
	var cleaned runCleanupResult
	runProcessDiscovery(t, binary, 0, &cleaned, "runs", "cleanup", "--run-id", run.id)
	if !cleaned.OK || cleaned.WorktreePath != spec.WorktreePath || cleaned.Branch != spec.Branch || cleaned.WorktreeCleanedAt.IsZero() {
		t.Fatalf("cleanup result = %+v", cleaned)
	}
	assertWorktreeFixtureAbsent(t, spec.WorktreePath)
	runProcessDiscovery(t, binary, 0, &diff, "runs", "diff", "--run-id", run.id)
	if diff.FromSHA != base || diff.ToSHA != delivery.FinalCommit || !reflect.DeepEqual(diff.DiffStat, delivery.DiffStat) {
		t.Fatalf("diff after cleanup = %+v", diff)
	}
	if got := worktreeFixtureGit(t, repo, "rev-parse", "refs/heads/"+spec.Branch); got != delivery.FinalCommit {
		t.Fatalf("delivery branch moved during cleanup: %s", got)
	}
	if worktreeFixtureGit(t, repo, "status", "--porcelain") != mainBefore || worktreeFixtureGit(t, repo, "rev-parse", "HEAD") != base ||
		string(readExecutorFile(t, filepath.Join(repo, "source.txt"))) != "local edit\n" {
		t.Fatal("worktree run overwrote main repository changes")
	}
	assertWorktreeFixtureAbsent(t, filepath.Join(repo, "implementation.txt"))
	assertWorktreeFixtureAbsent(t, filepath.Join(repo, "revision.txt"))
}

func testWorktreeRollback(t *testing.T, binary string) {
	for _, target := range []string{"base", "cp-001"} {
		t.Run(target, func(t *testing.T) {
			run, fixture := newWorktreeFixtureRun(t, binary, "printf 'agent edit\n' >> changes.txt\n"+successfulStubVersionFixtureBuild)
			repo, base := initWorktreeFixtureRepo(t)
			args := append(worktreeRunArgs(t, run, repo, fixture), "--planner-mode=external", "--reviewer-mode=external")
			plan, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
			assertProcessPause(t, plan, code, workflow.InterruptPlanRequired, 1, 0)
			first, code := run.resumeWorktree(t, plan, "--plan-json", externalPlanJSON)
			assertProcessPause(t, first, code, workflow.InterruptReviewRequired, 1, 1)
			second, code := run.resumeWorktree(t, first, "--decision=revise", "--summary=Revise")
			assertProcessPause(t, second, code, workflow.InterruptReviewRequired, 1, 2)
			status, code := run.status(t)
			if code != 0 || status.CodeCheckpoint == nil || status.CodeCheckpoint.ID != "cp-002" {
				t.Fatalf("expected two checkpoints before rollback: %+v", status)
			}
			worktree := status.WorkspaceSpec.WorktreePath
			writeWorktreeFixtureFile(t, filepath.Join(worktree, "local.ignored"), "ignored output\n")
			for _, invalid := range []struct {
				flags        []string
				code, prefix string
			}{
				{[]string{"--decision=approve", "--summary=Approve", "--rollback-to=base"}, "invalid_arguments", "[MOCK] "},
				{[]string{"--decision=replan", "--summary=Replan", "--rollback-to=cp-999"}, "invalid_resume", "[CSM] "},
			} {
				before := run.files(t)
				rejected, code := executeWorkflowWithPrefix(t, binary, invalid.prefix, run.resumeArgs(second.Interrupt.InterruptID, invalid.flags...)...)
				assertRejected(t, rejected, code, invalid.code)
				run.checkFiles(t, before)
			}
			reply := []string{"--decision=replan", "--summary=Plan again", "--feedback=Simplify"}
			if target != "base" {
				reply = []string{"--review-file", writeResponseFile(t, `{"decision":"replan","summary":"Plan again","feedback":"Simplify"}`)}
			}
			rolled, code := run.resumeWorktree(t, second, append(reply, "--rollback-to", target)...)
			assertProcessPause(t, rolled, code, workflow.InterruptPlanRequired, 2, 3)
			if rolled.State.PlanVersion != 1 || !reflect.DeepEqual(rolled.State.PlanHistory, second.State.PlanHistory) ||
				rolled.State.Quotas.ReplanCount != 1 || rolled.State.Quotas.ReviewReworkCount != 1 ||
				rolled.Trace.CompletedSteps != second.Trace.CompletedSteps+1 ||
				!reflect.DeepEqual(rolled.Trace.Events[:len(second.Trace.Events)], second.Trace.Events) {
				t.Fatalf("code rollback rewound workflow state: %+v", rolled)
			}
			wantHead := base
			wantRolled := []string{"cp-001", "cp-002"}
			if target == "cp-001" {
				wantHead = first.State.CodeCheckpoint.CommitSHA
				wantRolled = []string{"cp-002"}
				if rolled.State.CodeCheckpoint == nil || rolled.State.CodeCheckpoint.ID != target ||
					string(readExecutorFile(t, filepath.Join(worktree, "changes.txt"))) != "agent edit\n" {
					t.Fatalf("worktree did not reset to %s", target)
				}
			} else {
				if rolled.State.CodeCheckpoint != nil {
					t.Fatalf("base rollback retained active checkpoint %+v", rolled.State.CodeCheckpoint)
				}
				assertWorktreeFixtureAbsent(t, filepath.Join(worktree, "changes.txt"))
			}
			if worktreeFixtureGit(t, worktree, "rev-parse", "HEAD") != wantHead ||
				string(readExecutorFile(t, filepath.Join(worktree, "local.ignored"))) != "ignored output\n" {
				t.Fatal("rollback did not reset Git HEAD or removed ignored output")
			}
			var manifest workflow.CodeCheckpointManifest
			runProcessDiscovery(t, binary, 0, &manifest, "runs", "checkpoints", "--run-id", run.id)
			if manifest.ActiveHead != wantHead || len(manifest.Rollbacks) != 1 || manifest.Rollbacks[0].TargetID != target ||
				!slices.Equal(manifest.Rollbacks[0].RolledBackIDs, wantRolled) {
				t.Fatalf("rollback record = %+v", manifest)
			}
			for _, cp := range manifest.Checkpoints {
				if (cp.Status == workflow.CodeCheckpointRolledBack) != slices.Contains(wantRolled, cp.ID) {
					t.Errorf("checkpoint %s has status %s", cp.ID, cp.Status)
				}
			}
			next, code := run.resumeWorktree(t, rolled, "--plan-json", externalPlanJSON)
			assertProcessPause(t, next, code, workflow.InterruptReviewRequired, 2, 4)
			if next.State.CodeCheckpoint == nil || next.State.CodeCheckpoint.ID != "cp-003" ||
				next.State.CodeCheckpoint.ParentSHA != wantHead || next.State.CodeCheckpoint.StepID != "step-003-stub" ||
				next.State.PlanVersion != 2 || len(next.State.PlanHistory) != 2 || next.State.Quotas.ReplanCount != 1 || next.Trace.CompletedSteps != rolled.Trace.CompletedSteps+3 {
				t.Fatalf("replanned build lost checkpoint lineage or quotas: %+v", next)
			}
			done, code := run.resumeWorktree(t, next, "--decision=approve", "--summary=Approved")
			assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)
			assertProcessLifecycle(t, done, plan, first, second, rolled, next)
		})
	}
}

func testWorktreeBuilderGitViolation(t *testing.T, binary string) {
	const commit = "git -c user.name=Fixture -c user.email=fixture@local -c commit.gpgSign=false commit -q --allow-empty -m 'Builder commit'\n"
	for _, tc := range []struct{ name, script string }{
		{"commit", commit + successfulStubVersionFixtureBuild},
		{"branch switch", "git switch -qc builder-branch\n" + successfulStubVersionFixtureBuild},
		{"commit then reset", "old=$(git rev-parse HEAD)\n" + commit + "git reset --hard \"$old\"\n" + successfulStubVersionFixtureBuild},
		{"commit then fail", commit + "exit 42\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, fixture := newWorktreeFixtureRun(t, binary, tc.script)
			repo, base := initWorktreeFixtureRepo(t)
			got, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", worktreeRunArgs(t, run, repo, fixture)...)
			assertProcessTerminal(t, got, code, 1, workflow.StatusFailed)
			if got.Error == nil || got.Error.Code != "git_state_violation" || got.Error.Node != "builder" ||
				!slices.Equal(got.Trace.NodeSequence, []string{"planner", "builder"}) || got.State.CodeCheckpoint != nil {
				t.Fatalf("Builder Git operation entered the checkpoint chain: %+v", got)
			}
			store, err := storage.New(run.stateDir, "csm-m01.4-v1")
			if err != nil {
				t.Fatal(err)
			}
			stored, err := store.LoadStatus(run.id)
			if err != nil {
				t.Fatal(err)
			}
			if stored.CodeCheckpoints == nil || len(stored.CodeCheckpoints.Checkpoints) != 0 ||
				stored.Metadata.ExpectedWorktreeHEAD != base || stored.Metadata.NextStepSeq != 2 {
				t.Fatalf("failed Builder left checkpoint state %+v, expected HEAD %q and step sequence %d",
					stored.CodeCheckpoints, stored.Metadata.ExpectedWorktreeHEAD, stored.Metadata.NextStepSeq)
			}
		})
	}
}

func testDirtyWorktreeInspection(t *testing.T, binary string) {
	for _, tc := range []struct {
		errorCode, gitCommand string
	}{
		{errorCode: "execution_error"},
		{errorCode: "git_state_violation", gitCommand: "git switch -qc builder-branch\n"},
	} {
		t.Run(tc.errorCode, func(t *testing.T) {
			run, fixture := newWorktreeFixtureRun(t, binary, `
if [ ! -f implementation.txt ]; then
	printf 'committed edit\n' > implementation.txt
`+successfulStubVersionFixtureBuild+`
	exit 0
fi
/bin/cat >/dev/null
printf 'pending edit\n' >> implementation.txt
while [ ! -f "$0.release" ]; do /bin/sleep 0.05; done
`+tc.gitCommand+`
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":8,"output_tokens":2}}'
printf 'fixture Builder failed\n' >&2
exit 42
`)
			repo, base := initWorktreeFixtureRepo(t)
			args := append(worktreeRunArgs(t, run, repo, fixture), "--reviewer-mode=external")
			first, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
			assertProcessPause(t, first, code, workflow.InterruptReviewRequired, 1, 0)
			checkpoint := first.State.CodeCheckpoint
			if checkpoint == nil || checkpoint.ID != "cp-001" {
				t.Fatalf("expected a committed checkpoint before the repair: %+v", checkpoint)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			var stdout, stderr bytes.Buffer
			cmd := exec.CommandContext(ctx, binary, run.resumeArgs(first.Interrupt.InterruptID, "--decision=revise", "--summary=Revise")...)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var waitErr error
			go func() {
				waitErr = cmd.Wait()
				close(done)
			}()
			release := fixture + ".release"
			defer func() {
				_ = os.WriteFile(release, nil, 0o600)
				<-done
			}()
			worktree := filepath.Join(run.stateDir, run.id, "worktree")
			waitForExecutorCondition(t, "the Builder to edit the worktree", func() bool {
				data, err := os.ReadFile(filepath.Join(worktree, "implementation.txt"))
				return err == nil && bytes.Contains(data, []byte("pending edit\n"))
			})

			checkCommitted := func() {
				t.Helper()
				var manifest workflow.CodeCheckpointManifest
				runProcessDiscovery(t, binary, 0, &manifest, "runs", "checkpoints", "--run-id", run.id)
				if manifest.ActiveHead != checkpoint.CommitSHA || len(manifest.Checkpoints) != 1 ||
					!reflect.DeepEqual(manifest.Checkpoints[0], *checkpoint) {
					t.Fatalf("unexpected saved checkpoints: %+v", manifest)
				}
				var diff runDiffResult
				runProcessDiscovery(t, binary, 0, &diff, "runs", "diff", "--run-id", run.id)
				if diff.FromSHA != base || diff.ToSHA != checkpoint.CommitSHA ||
					!strings.Contains(diff.Patch, "+committed edit") || strings.Contains(diff.Patch, "pending edit") {
					t.Fatalf("unexpected committed diff: %+v", diff)
				}
			}
			live, code := run.status(t)
			if code != 0 || live.Status != workflow.StatusRunning || !live.ActiveLock || live.Error != nil ||
				!reflect.DeepEqual(live.CodeCheckpoint, checkpoint) {
				t.Fatalf("dirty running worktree status exit %d: %+v", code, live)
			}
			checkCommitted()
			writeWorktreeFixtureFile(t, release, "finish\n")
			<-done
			checkDiagnosticPrefix(t, stderr.String(), "[CSM] ", true, true)
			failed := decodeResult(t, &stdout)
			assertProcessTerminal(t, failed, processExitCode(t, waitErr), 1, workflow.StatusFailed)
			if failed.Error == nil || failed.Error.Code != tc.errorCode || failed.Error.Diagnostics == nil ||
				failed.Error.Diagnostics.ExitCode != 42 || !strings.Contains(failed.Error.Diagnostics.StderrTail, "fixture Builder failed") {
				t.Fatalf("unexpected Builder failure: %+v", failed.Error)
			}
			status, code := run.status(t)
			usage := status.TokenUsage
			if code != 0 || status.Status != workflow.StatusFailed || status.ActiveLock ||
				!reflect.DeepEqual(status.Error, failed.Error) || !reflect.DeepEqual(status.Trace, &failed.Trace) ||
				!reflect.DeepEqual(status.CodeCheckpoint, checkpoint) || usage == nil || len(usage.Steps) != 2 ||
				usage.LastStep == nil || usage.LastStep.StepID != "step-002-stub" || usage.LastStep.OK ||
				!usage.LastStep.Known || usage.LastStep.Usage.TotalTokens != 10 {
				t.Fatalf("failed worktree status exit %d: %+v", code, status)
			}
			var inspect statusResult
			runProcessDiscovery(t, binary, 0, &inspect, "runs", "inspect", "--run-id", run.id)
			if !reflect.DeepEqual(inspect, status) {
				t.Fatalf("runs inspect disagreed with status: %+v", inspect)
			}
			checkCommitted()

			var rejection struct{ Error workflow.ErrorInfo }
			runProcessDiscovery(t, binary, 1, &rejection, "runs", "cleanup", "--run-id", run.id)
			if rejection.Error.Code != "git_state_violation" {
				t.Fatalf("cleanup accepted a failed dirty worktree: %+v", rejection)
			}
			if got := string(readExecutorFile(t, filepath.Join(worktree, "implementation.txt"))); got != "committed edit\npending edit\n" {
				t.Fatalf("failed worktree edits were lost: %q", got)
			}

			writeWorktreeFixtureFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"), "{broken")
			for _, command := range []string{"inspect", "checkpoints", "diff"} {
				runProcessDiscovery(t, binary, 1, &rejection, "runs", command, "--run-id", run.id)
				if rejection.Error.Code != "invalid_run_state" || !strings.Contains(rejection.Error.Message, "checkpoints.json SHA-256") {
					t.Fatalf("runs %s accepted a corrupt manifest: %+v", command, rejection)
				}
			}
		})
	}
}

func testWorktreeResumeIntegrity(t *testing.T, binary string) {
	for _, tc := range []struct {
		name, errorCode string
		tamper          func(*testing.T, processRun, string)
	}{
		{"checkpoint digest", "invalid_run_state", func(t *testing.T, run processRun, _ string) {
			writeWorktreeFixtureFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"), "{broken")
		}},
		{"worktree HEAD", "git_state_violation", func(t *testing.T, _ processRun, worktree string) {
			worktreeFixtureGit(t, worktree, "commit", "-q", "--allow-empty", "-m", "Changed HEAD")
		}},
		{"dirty worktree", "git_state_violation", func(t *testing.T, _ processRun, worktree string) {
			writeWorktreeFixtureFile(t, filepath.Join(worktree, "uncommitted.txt"), "outside Builder\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newProcessRun(t, binary)
			repo, _ := initWorktreeFixtureRepo(t)
			paused := run.pauseAtPlanner(t, "--builder-executor=fake", "--workspace", repo, "--workspace-mode=worktree")
			status, code := run.status(t)
			if code != 0 || status.WorkspaceSpec.WorktreePath == "" {
				t.Fatalf("expected worktree pause: %+v", status)
			}
			tc.tamper(t, run, status.WorkspaceSpec.WorktreePath)
			before := run.files(t)
			cpPath := filepath.Join(run.stateDir, run.id, "checkpoints.json")
			codeBefore := readExecutorFile(t, cpPath)
			rejected, code := run.resume(t, paused.Interrupt.InterruptID, "--plan-json", externalPlanJSON)
			assertRejected(t, rejected, code, tc.errorCode)
			run.checkFiles(t, before)
			if !bytes.Equal(codeBefore, readExecutorFile(t, cpPath)) {
				t.Fatal("rejected resume changed checkpoints.json")
			}
			failed, code := run.status(t)
			if code != 1 || failed.Error == nil || failed.Error.Code != tc.errorCode {
				t.Fatalf("status accepted tampered worktree: %+v", failed)
			}
			for _, command := range []string{"checkpoints", "diff", "cleanup"} {
				var rejection struct{ Error workflow.ErrorInfo }
				runProcessDiscovery(t, binary, 1, &rejection, "runs", command, "--run-id", run.id)
				wantCode := tc.errorCode
				if command == "cleanup" && tc.errorCode != "invalid_run_state" {
					wantCode = "run_interrupted"
				}
				if rejection.Error.Code != wantCode {
					t.Fatalf("runs %s accepted tampered worktree: %+v (want %q)", command, rejection, wantCode)
				}
			}
			run.checkFiles(t, before)
			assertWorktreeFixtureAbsent(t, filepath.Join(run.stateDir, run.id, "artifacts"))
		})
	}
}

func testWorktreeCleanup(t *testing.T, binary string) {
	assertUnchangedWorktreeRun := func(t *testing.T, run processRun, repo string, spec workflow.WorkspaceSnapshot, wantHead string, before map[string][]byte, cpBefore []byte) {
		t.Helper()
		run.checkFiles(t, before)
		if !bytes.Equal(cpBefore, readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))) {
			t.Fatal("rejected cleanup modified checkpoints.json")
		}
		if info, err := os.Lstat(spec.WorktreePath); err != nil || !info.IsDir() {
			t.Fatalf("rejected cleanup changed worktree directory %q: %v", spec.WorktreePath, err)
		}
		if got := worktreeFixtureGit(t, repo, "rev-parse", "refs/heads/"+spec.Branch); got != wantHead {
			t.Fatalf("rejected cleanup moved delivery branch %q to %s, want %s", spec.Branch, got, wantHead)
		}
	}

	t.Run("interrupted rejects cleanup and remains resumable to completed", func(t *testing.T) {
		run := newProcessRun(t, binary)
		repo, base := initWorktreeFixtureRepo(t)
		paused, code := run.run(t, "--reviewer-mode=external", "--builder-executor=fake", "--workspace", repo, "--workspace-mode=worktree")
		assertProcessPause(t, paused, code, workflow.InterruptReviewRequired, 1, 0)
		status, code := run.status(t)
		if code != 0 || status.Status != workflow.StatusInterrupted || status.ActiveLock || status.WorkspaceSpec.WorktreePath == "" {
			t.Fatalf("expected unlocked interrupted worktree run: %+v", status)
		}
		spec := status.WorkspaceSpec
		before := run.files(t)
		cpBefore := readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))

		var failure struct{ Error workflow.ErrorInfo }
		runProcessDiscovery(t, binary, 1, &failure, "runs", "cleanup", "--run-id", run.id)
		if failure.Error.Code != "run_interrupted" {
			t.Fatalf("interrupted cleanup result = %+v, want run_interrupted", failure)
		}
		assertUnchangedWorktreeRun(t, run, repo, spec, base, before, cpBefore)

		done, code := run.resume(t, paused.Interrupt.InterruptID, "--decision=approve", "--summary=Approved")
		assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)

		var cleaned runCleanupResult
		runProcessDiscovery(t, binary, 0, &cleaned, "runs", "cleanup", "--run-id", run.id)
		if !cleaned.OK || cleaned.WorktreePath != spec.WorktreePath || cleaned.Branch != spec.Branch || cleaned.WorktreeCleanedAt.IsZero() {
			t.Fatalf("cleanup after completed = %+v", cleaned)
		}
		assertWorktreeFixtureAbsent(t, spec.WorktreePath)
		runProcessDiscovery(t, binary, 0, &cleaned, "runs", "cleanup", "--run-id", run.id)
		if worktreeFixtureGit(t, repo, "rev-parse", "refs/heads/"+spec.Branch) != base ||
			worktreeFixtureGit(t, repo, "rev-parse", "HEAD") != base {
			t.Fatal("cleanup moved the delivery branch or main HEAD")
		}
	})

	t.Run("interrupted rejects cleanup until formal abort then allows cleanup and guards lock and path", func(t *testing.T) {
		run := newProcessRun(t, binary)
		repo, base := initWorktreeFixtureRepo(t)
		paused, code := run.run(t, "--reviewer-mode=external", "--builder-executor=fake", "--workspace", repo, "--workspace-mode=worktree")
		assertProcessPause(t, paused, code, workflow.InterruptReviewRequired, 1, 0)
		status, code := run.status(t)
		if code != 0 || status.WorkspaceSpec.WorktreePath == "" {
			t.Fatalf("expected worktree pause: %+v", status)
		}
		spec := status.WorkspaceSpec
		before := run.files(t)
		cpBefore := readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))

		arguments := []string{"runs", "cleanup", "--run-id", run.id}
		var failure struct{ Error workflow.ErrorInfo }
		runProcessDiscovery(t, binary, 1, &failure, arguments...)
		if failure.Error.Code != "run_interrupted" {
			t.Fatalf("interrupted cleanup result = %+v, want run_interrupted", failure)
		}
		assertUnchangedWorktreeRun(t, run, repo, spec, base, before, cpBefore)

		aborted, code := run.resume(t, paused.Interrupt.InterruptID, "--abort", "--reason=user abandoned")
		assertProcessTerminal(t, aborted, code, 2, workflow.StatusAborted)

		store, err := storage.New(run.stateDir, "csm-m01.4-v1")
		if err != nil {
			t.Fatal(err)
		}
		lock, err := store.LockRun(run.id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { lock.Close() })
		runProcessDiscovery(t, binary, 1, &failure, arguments...)
		if failure.Error.Code != "run_locked" {
			t.Fatalf("locked cleanup result = %+v", failure)
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}

		saved := spec.WorktreePath + "-moved"
		if err := os.Rename(spec.WorktreePath, saved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(repo, spec.WorktreePath); err != nil {
			t.Fatal(err)
		}
		before = run.files(t)
		cpBefore = readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))
		runProcessDiscovery(t, binary, 1, &failure, arguments...)
		if failure.Error.Code != "git_state_violation" {
			t.Fatalf("cleanup accepted an unmanaged path: %+v", failure)
		}
		run.checkFiles(t, before)
		if !bytes.Equal(cpBefore, readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))) {
			t.Fatal("rejected unsafe cleanup modified checkpoints.json")
		}
		if err := os.Remove(spec.WorktreePath); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(saved, spec.WorktreePath); err != nil {
			t.Fatal(err)
		}

		var cleaned runCleanupResult
		runProcessDiscovery(t, binary, 0, &cleaned, arguments...)
		assertWorktreeFixtureAbsent(t, spec.WorktreePath)
		runProcessDiscovery(t, binary, 0, &cleaned, arguments...)
		status, code = run.status(t)
		if code != 0 || status.Status != workflow.StatusAborted || status.WorktreeCleanedAt != cleaned.WorktreeCleanedAt {
			t.Fatalf("cleanup metadata lost on aborted run: %+v", status)
		}
		if worktreeFixtureGit(t, repo, "rev-parse", "refs/heads/"+spec.Branch) != base ||
			worktreeFixtureGit(t, repo, "rev-parse", "HEAD") != base {
			t.Fatal("cleanup moved the delivery branch or main HEAD")
		}
	})

	t.Run("running locked and unlocked crash leftover reject cleanup", func(t *testing.T) {
		run := newProcessRun(t, binary)
		repo, base := initWorktreeFixtureRepo(t)
		paused, code := run.run(t, "--reviewer-mode=external", "--builder-executor=fake", "--workspace", repo, "--workspace-mode=worktree")
		assertProcessPause(t, paused, code, workflow.InterruptReviewRequired, 1, 0)
		status, code := run.status(t)
		if code != 0 {
			t.Fatalf("status failed: %+v", status)
		}
		spec := status.WorkspaceSpec
		store, err := storage.New(run.stateDir, "csm-m01.4-v1")
		if err != nil {
			t.Fatal(err)
		}
		lock, err := store.LockRun(run.id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { lock.Close() })
		if err := store.MarkRunning(run.id); err != nil {
			t.Fatal(err)
		}
		before := run.files(t)
		cpBefore := readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))
		var failure struct{ Error workflow.ErrorInfo }
		runProcessDiscovery(t, binary, 1, &failure, "runs", "cleanup", "--run-id", run.id)
		if failure.Error.Code != "run_locked" {
			t.Fatalf("locked running cleanup result = %+v", failure)
		}
		assertUnchangedWorktreeRun(t, run, repo, spec, base, before, cpBefore)

		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		before = run.files(t)
		cpBefore = readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))
		runProcessDiscovery(t, binary, 1, &failure, "runs", "cleanup", "--run-id", run.id)
		if failure.Error.Code != "run_running" {
			t.Fatalf("abandoned running cleanup result = %+v", failure)
		}
		assertUnchangedWorktreeRun(t, run, repo, spec, base, before, cpBefore)
	})

	t.Run("non-terminal allowlist rejects pending and unknown status", func(t *testing.T) {
		for _, tc := range []struct {
			status   workflow.Status
			wantCode string
			wantOK   bool
		}{
			{workflow.StatusPending, "cleanup_not_allowed", false},
			{workflow.StatusRunning, "run_running", false},
			{workflow.StatusInterrupted, "run_interrupted", false},
			{workflow.Status(""), "cleanup_not_allowed", false},
			{workflow.Status("custom_active"), "cleanup_not_allowed", false},
			{workflow.StatusCompleted, "", true},
			{workflow.StatusAborted, "", true},
			{workflow.StatusVerifyReworkBudgetExhausted, "", true},
			{workflow.StatusReviewReworkBudgetExhausted, "", true},
			{workflow.StatusReplanBudgetExhausted, "", true},
			{workflow.StatusMaxStepsExceeded, "", true},
			{workflow.StatusFailed, "", true},
			{workflow.StatusTimedOut, "", true},
			{workflow.StatusCanceled, "", true},
			{workflow.StatusPausedLimit, "run_paused_limit", false},
			{workflow.StatusEnvRetryBudgetExhausted, "", true},
			{workflow.StatusProtocolRetryBudgetExhausted, "", true},
		} {
			code, _, ok := cleanupStatusAllowed(tc.status)
			if ok != tc.wantOK || code != tc.wantCode {
				t.Fatalf("cleanupStatusAllowed(%q) = (%q, %t), want (%q, %t)", tc.status, code, ok, tc.wantCode, tc.wantOK)
			}
		}
		for _, statusValue := range []workflow.Status{workflow.StatusPending, workflow.Status("custom_active")} {
			t.Run(string(statusValue), func(t *testing.T) {
				run := newProcessRun(t, binary)
				repo, base := initWorktreeFixtureRepo(t)
				done, code := run.run(t, "--builder-executor=fake", "--workspace", repo, "--workspace-mode=worktree")
				assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)
				status, code := run.status(t)
				if code != 0 {
					t.Fatalf("status failed: %+v", status)
				}
				spec := status.WorkspaceSpec
				metaPath := filepath.Join(run.stateDir, run.id, "run.json")
				var meta storage.RunMetadata
				if err := json.Unmarshal(readExecutorFile(t, metaPath), &meta); err != nil {
					t.Fatal(err)
				}
				meta.Status = statusValue
				meta.StateSnapshot.Status = statusValue
				encoded, err := json.MarshalIndent(meta, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				writeWorktreeFixtureFile(t, metaPath, string(encoded)+"\n")

				metaBefore := readExecutorFile(t, metaPath)
				cpBefore := readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))
				var failure struct{ Error workflow.ErrorInfo }
				runProcessDiscovery(t, binary, 1, &failure, "runs", "cleanup", "--run-id", run.id)
				if failure.Error.Code != "invalid_run_state" {
					t.Fatalf("cleanup for %q result = %+v, want invalid_run_state", statusValue, failure)
				}
				if !bytes.Equal(metaBefore, readExecutorFile(t, metaPath)) {
					t.Fatal("rejected cleanup modified run.json")
				}
				if !bytes.Equal(cpBefore, readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))) {
					t.Fatal("rejected cleanup modified checkpoints.json")
				}
				if info, err := os.Lstat(spec.WorktreePath); err != nil || !info.IsDir() {
					t.Fatalf("rejected cleanup changed worktree directory %q: %v", spec.WorktreePath, err)
				}
				if got := worktreeFixtureGit(t, repo, "rev-parse", "refs/heads/"+spec.Branch); got != base {
					t.Fatalf("rejected cleanup moved delivery branch %q to %s, want %s", spec.Branch, got, base)
				}
			})
		}
	})

	t.Run("all allowed terminal statuses permit cleanup", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			args     []string
			wantExit int
			status   workflow.Status
		}{
			{"verify_rework_budget_exhausted", []string{"--mock-scenario=verify_budget_exhausted"}, 2, workflow.StatusVerifyReworkBudgetExhausted},
			{"review_rework_budget_exhausted", []string{"--mock-scenario=review_budget_exhausted"}, 2, workflow.StatusReviewReworkBudgetExhausted},
			{"replan_budget_exhausted", []string{"--mock-scenario=replan_budget_exhausted"}, 2, workflow.StatusReplanBudgetExhausted},
			{"max_steps_exceeded", []string{"--max-steps=2"}, 2, workflow.StatusMaxStepsExceeded},
			{"failed", []string{`--executor-config={"scenario":"env_error"}`}, 1, workflow.StatusFailed},
			{"timed_out", []string{`--executor-config={"scenario":"idle_timeout"}`, "--builder-idle-timeout=300ms", "--max-env-retries=0"}, 124, workflow.StatusTimedOut},
			{"paused_limit", []string{`--executor-config={"scenario":"paused_limit"}`}, 10, workflow.StatusPausedLimit},
		} {
			t.Run(tc.name, func(t *testing.T) {
				run := newProcessRun(t, binary)
				repo, base := initWorktreeFixtureRepo(t)
				args := append([]string{"--builder-executor=fake", "--workspace", repo, "--workspace-mode=worktree"}, tc.args...)
				done, code := run.run(t, args...)
				wantStatus := tc.status
				if tc.status == workflow.StatusPausedLimit {
					if code != tc.wantExit || done.Status != tc.status || done.Interrupt == nil {
						t.Fatalf("usage-limit pause: exit %d, %+v", code, done)
					}
					var failure struct{ Error workflow.ErrorInfo }
					runProcessDiscovery(t, binary, 1, &failure, "runs", "cleanup", "--run-id", run.id)
					if failure.Error.Code != "run_paused_limit" {
						t.Fatalf("cleanup accepted usage-limit pause: %+v", failure)
					}
					done, code = run.resume(t, done.Interrupt.InterruptID, "--abort")
					wantStatus = workflow.StatusAborted
					assertProcessTerminal(t, done, code, 2, wantStatus)
				} else {
					assertProcessTerminal(t, done, code, tc.wantExit, wantStatus)
				}
				status, code := run.status(t)
				if code != 0 || status.Status != wantStatus {
					t.Fatalf("status before cleanup (%s) exit %d: %+v", tc.name, code, status)
				}
				spec := status.WorkspaceSpec
				var cleaned runCleanupResult
				runProcessDiscovery(t, binary, 0, &cleaned, "runs", "cleanup", "--run-id", run.id)
				if !cleaned.OK || cleaned.WorktreePath != spec.WorktreePath || cleaned.Branch != spec.Branch || cleaned.WorktreeCleanedAt.IsZero() {
					t.Fatalf("cleanup for %s = %+v", tc.name, cleaned)
				}
				assertWorktreeFixtureAbsent(t, spec.WorktreePath)
				if worktreeFixtureGit(t, repo, "rev-parse", "refs/heads/"+spec.Branch) != base {
					t.Fatalf("cleanup for %s moved or deleted delivery branch", tc.name)
				}
			})
		}

		t.Run("canceled", func(t *testing.T) {
			run := newProcessRun(t, binary)
			repo, base := initWorktreeFixtureRepo(t)
			active := startAtBuilder(t, binary, "run", "--state-dir", run.stateDir, "--run-id", run.id,
				"--task", "Cancel worktree fixture", "--builder-executor=fake", "--workspace", repo,
				"--workspace-mode=worktree", `--executor-config={"scenario":"cancel_with_grandchild"}`)
			artifact := filepath.Join(run.stateDir, run.id, "artifacts", "step-001-fake")
			waitForExecutorCondition(t, "fake grandchild to start in worktree", func() bool {
				data, err := os.ReadFile(filepath.Join(artifact, "stdout.log"))
				return err == nil && strings.Contains(string(data), "fake grandchild ready")
			})
			if err := active.cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			<-active.done
			done := decodeResult(t, &active.stdout)
			assertProcessTerminal(t, done, processExitCode(t, active.waitErr), 130, workflow.StatusCanceled)
			status, code := run.status(t)
			if code != 0 || status.Status != workflow.StatusCanceled {
				t.Fatalf("canceled status exit %d: %+v", code, status)
			}
			spec := status.WorkspaceSpec
			var cleaned runCleanupResult
			runProcessDiscovery(t, binary, 0, &cleaned, "runs", "cleanup", "--run-id", run.id)
			if !cleaned.OK || cleaned.WorktreeCleanedAt.IsZero() {
				t.Fatalf("cleanup for canceled = %+v", cleaned)
			}
			assertWorktreeFixtureAbsent(t, spec.WorktreePath)
			if worktreeFixtureGit(t, repo, "rev-parse", "refs/heads/"+spec.Branch) != base {
				t.Fatal("cleanup for canceled moved or deleted delivery branch")
			}
		})
	})
}

func testWorktreeCheckpointRefGCProtection(t *testing.T, binary string) {
	t.Run("rolled back and empty-diff checkpoints survive reflog expire, GC, cleanup, and branch delete", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, `
if [ ! -f "$0.step" ]; then
	printf '1' > "$0.step"
	printf 'first plan code\n' > feature.txt
elif [ "$(cat "$0.step")" = "1" ]; then
	printf '2' > "$0.step"
	# Second build after rollback to base produces an empty-diff checkpoint on base.
fi
`+successfulStubVersionFixtureBuild)
		repo, base := initWorktreeFixtureRepo(t)
		args := append(worktreeRunArgs(t, run, repo, fixture), "--planner-mode=external", "--reviewer-mode=external")
		plan1, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
		assertProcessPause(t, plan1, code, workflow.InterruptPlanRequired, 1, 0)
		rev1, code := run.resumeWorktree(t, plan1, "--plan-json", externalPlanJSON)
		assertProcessPause(t, rev1, code, workflow.InterruptReviewRequired, 1, 1)
		if rev1.State.CodeCheckpoint == nil || rev1.State.CodeCheckpoint.GitRef != workflow.CodeCheckpointRef(run.id, "cp-001") {
			t.Fatalf("cp-001 missing private git_ref: %+v", rev1.State.CodeCheckpoint)
		}
		cp1SHA := rev1.State.CodeCheckpoint.CommitSHA

		rolled, code := run.resumeWorktree(t, rev1, "--decision=replan", "--summary=Redo", "--rollback-to=base")
		assertProcessPause(t, rolled, code, workflow.InterruptPlanRequired, 2, 2)
		rev2, code := run.resumeWorktree(t, rolled, "--plan-json", externalPlanJSON)
		assertProcessPause(t, rev2, code, workflow.InterruptReviewRequired, 2, 3)
		if rev2.State.CodeCheckpoint == nil || !rev2.State.CodeCheckpoint.EmptyDiff ||
			rev2.State.CodeCheckpoint.CommitSHA != base ||
			rev2.State.CodeCheckpoint.GitRef != workflow.CodeCheckpointRef(run.id, "cp-002") {
			t.Fatalf("empty-diff cp-002 missing private git_ref: %+v", rev2.State.CodeCheckpoint)
		}
		done, code := run.resumeWorktree(t, rev2, "--decision=approve", "--summary=Approved")
		assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)

		var cleaned runCleanupResult
		runProcessDiscovery(t, binary, 0, &cleaned, "runs", "cleanup", "--run-id", run.id)
		assertWorktreeFixtureAbsent(t, cleaned.WorktreePath)

		// Delete the delivery branch, expire all reflogs, and aggressively prune unreachable objects.
		worktreeFixtureGit(t, repo, "branch", "-D", cleaned.Branch)
		worktreeFixtureGit(t, repo, "reflog", "expire", "--expire-unreachable=now", "--all")
		worktreeFixtureGit(t, repo, "gc", "--prune=now", "--quiet")

		if got := worktreeFixtureGit(t, repo, "rev-parse", "--verify", workflow.CodeCheckpointRef(run.id, "cp-001")+"^{commit}"); got != cp1SHA {
			t.Fatalf("cp-001 ref after GC = %q, want %q", got, cp1SHA)
		}
		if got := worktreeFixtureGit(t, repo, "rev-parse", "--verify", workflow.CodeCheckpointRef(run.id, "cp-002")+"^{commit}"); got != base {
			t.Fatalf("cp-002 empty-diff ref after GC = %q, want %q", got, base)
		}
		status, code := run.status(t)
		if code != 0 || status.Status != workflow.StatusCompleted || status.CodeCheckpoint == nil || status.CodeCheckpoint.ID != "cp-002" {
			t.Fatalf("status after branch delete + GC exit %d: %+v", code, status)
		}
		var manifest workflow.CodeCheckpointManifest
		runProcessDiscovery(t, binary, 0, &manifest, "runs", "checkpoints", "--run-id", run.id)
		if len(manifest.Checkpoints) != 2 || manifest.Checkpoints[0].Status != workflow.CodeCheckpointRolledBack ||
			manifest.Checkpoints[0].GitRef != workflow.CodeCheckpointRef(run.id, "cp-001") ||
			manifest.Checkpoints[1].GitRef != workflow.CodeCheckpointRef(run.id, "cp-002") {
			t.Fatalf("manifest after GC = %+v", manifest)
		}
		var diff runDiffResult
		runProcessDiscovery(t, binary, 0, &diff, "runs", "diff", "--run-id", run.id, "--from", "base", "--to", "cp-001")
		if diff.FromSHA != base || diff.ToSHA != cp1SHA || !strings.Contains(diff.Patch, "+first plan code") {
			t.Fatalf("rolled-back cp-001 diff after GC = %+v", diff)
		}
	})

	t.Run("orphan or tampered checkpoint ref fails closed without forging metadata", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			tamper func(*testing.T, string, string, string, string)
		}{
			{"orphan ref from incomplete publish", func(t *testing.T, repo, runID, _, cp1SHA string) {
				worktreeFixtureGit(t, repo, "update-ref", workflow.CodeCheckpointRef(runID, "cp-002"), cp1SHA)
			}},
			{"deleted pinned ref", func(t *testing.T, repo, runID, _, _ string) {
				worktreeFixtureGit(t, repo, "update-ref", "-d", workflow.CodeCheckpointRef(runID, "cp-001"))
			}},
			{"repointed pinned ref", func(t *testing.T, repo, runID, base, _ string) {
				worktreeFixtureGit(t, repo, "update-ref", workflow.CodeCheckpointRef(runID, "cp-001"), base)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				run, fixture := newWorktreeFixtureRun(t, binary, "printf 'code\\n' > a.txt\n"+successfulStubVersionFixtureBuild)
				repo, base := initWorktreeFixtureRepo(t)
				args := append(worktreeRunArgs(t, run, repo, fixture), "--reviewer-mode=external")
				paused, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
				assertProcessPause(t, paused, code, workflow.InterruptReviewRequired, 1, 0)
				cp1SHA := paused.State.CodeCheckpoint.CommitSHA

				tc.tamper(t, repo, run.id, base, cp1SHA)
				before := run.files(t)
				cpBefore := readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))
				rejected, code := run.resumeWorktree(t, paused, "--decision=approve", "--summary=Approve")
				assertRejected(t, rejected, code, "git_state_violation")
				run.checkFiles(t, before)
				if !bytes.Equal(cpBefore, readExecutorFile(t, filepath.Join(run.stateDir, run.id, "checkpoints.json"))) {
					t.Fatal("failed resume modified checkpoints.json")
				}
				failed, code := run.status(t)
				if code != 1 || failed.Error == nil || failed.Error.Code != "git_state_violation" {
					t.Fatalf("status accepted %s: %+v", tc.name, failed)
				}
			})
		}
	})

	t.Run("legacy schema 6 run without git_ref stays listed and fails closed", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, `
if [ ! -f "$0.step" ]; then
	printf '1' > "$0.step"
	printf 'legacy rolled back\n' > legacy.txt
else
	printf 'legacy final\n' > final.txt
fi
`+successfulStubVersionFixtureBuild)
		repo, _ := initWorktreeFixtureRepo(t)
		args := append(worktreeRunArgs(t, run, repo, fixture), "--planner-mode=external", "--reviewer-mode=external")
		plan1, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
		assertProcessPause(t, plan1, code, workflow.InterruptPlanRequired, 1, 0)
		rev1, code := run.resumeWorktree(t, plan1, "--plan-json", externalPlanJSON)
		assertProcessPause(t, rev1, code, workflow.InterruptReviewRequired, 1, 1)
		rolled, code := run.resumeWorktree(t, rev1, "--decision=replan", "--summary=Redo", "--rollback-to=base")
		assertProcessPause(t, rolled, code, workflow.InterruptPlanRequired, 2, 2)
		rev2, code := run.resumeWorktree(t, rolled, "--plan-json", externalPlanJSON)
		assertProcessPause(t, rev2, code, workflow.InterruptReviewRequired, 2, 3)
		done, code := run.resumeWorktree(t, rev2, "--decision=approve", "--summary=Approved")
		assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)

		// Rewrite persisted run into an exact pre-ref schema 6 layout: no git_ref fields and no refs/csm/<run_id>/checkpoints/*.
		cpPath := filepath.Join(run.stateDir, run.id, "checkpoints.json")
		var manifest workflow.CodeCheckpointManifest
		if err := json.Unmarshal(readExecutorFile(t, cpPath), &manifest); err != nil {
			t.Fatal(err)
		}
		for i := range manifest.Checkpoints {
			worktreeFixtureGit(t, repo, "update-ref", "-d", manifest.Checkpoints[i].GitRef)
			manifest.Checkpoints[i].GitRef = ""
		}
		cpData, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		cpData = append(cpData, '\n')
		writeWorktreeFixtureFile(t, cpPath, string(cpData))
		sum := sha256.Sum256(cpData)
		metaPath := filepath.Join(run.stateDir, run.id, "run.json")
		var meta storage.RunMetadata
		if err := json.Unmarshal(readExecutorFile(t, metaPath), &meta); err != nil {
			t.Fatal(err)
		}
		meta.CodeCheckpointsSHA256 = hex.EncodeToString(sum[:])
		meta.StorageSchemaVersion, meta.GraphVersion = 6, "csm-p7a-v1"
		metaData, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeWorktreeFixtureFile(t, metaPath, string(metaData)+"\n")

		status, code := run.status(t)
		if code != 1 || status.Error == nil || !strings.Contains(status.Error.Message, "storage schema version 6") {
			t.Fatalf("legacy schema 6 status exit %d: %+v", code, status)
		}
		rejected, code := run.resume(t, rev2.Interrupt.InterruptID, "--decision=approve", "--summary=Approve")
		assertRejected(t, rejected, code, "invalid_run_state")
		var list storage.RunListResult
		runProcessDiscovery(t, binary, 0, &list, "runs", "list")
		if len(list.Runs) != 1 || list.Runs[0].Compatible || !list.Runs[0].Readable {
			t.Fatalf("legacy schema 6 list = %+v", list)
		}
		if refs := worktreeFixtureGit(t, repo, "for-each-ref", "refs/csm/"+run.id+"/"); refs != "" {
			t.Fatalf("inspection fabricated refs for legacy run: %s", refs)
		}
	})
}

func newWorktreeFixtureRun(t *testing.T, binary, script string) (processRun, string) {
	t.Helper()
	run := newVersionFixtureRun(t)
	run.binary = binary
	fixture := filepath.Join(t.TempDir(), "stub")
	writeVersionFixture(t, fixture, "stub 1.0.0", 0, script)
	return run, fixture
}

func worktreeRunArgs(t *testing.T, run processRun, repo, fixture string) []string {
	return []string{"run", "--run-id", run.id, "--task", "Worktree fixture", "--builder-executor=stub",
		stubRunConfigArg(t, fixture), "--workspace", repo}
}

func (run processRun) resumeWorktree(t *testing.T, prior workflow.RunResult, flags ...string) (workflow.RunResult, int) {
	t.Helper()
	return executeWorkflowWithPrefix(t, run.binary, "[CSM] ", run.resumeArgs(prior.Interrupt.InterruptID, flags...)...)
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

func TestCrossProcessP7bCommandVerification(t *testing.T) {
	useEmptyCLIConfig(t)
	binary := buildTestCLI(t)
	t.Run("first pass with locked spec and repeatable shorthand", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, "printf 'new code\n' > implementation.txt\n"+successfulStubVersionFixtureBuild)
		repo, _ := initWorktreeFixtureRepo(t)
		specPath := filepath.Join(t.TempDir(), "verify.json")
		writeWorktreeFixtureFile(t, specPath, `[{"id":"implemented","kind":"custom","argv":["test","-f","implementation.txt"]}]`)
		args := append(worktreeRunArgs(t, run, repo, fixture), "--planner-mode=external", "--reviewer-mode=external",
			"--verifier-mode=command", "--verify-spec", specPath, "--verify-cmd=true", "--verify-cmd=true", "--verify-timeout=10s")
		plan, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
		assertProcessPauseSimulation(t, plan, code, workflow.InterruptPlanRequired, 1, 0, false)
		pause, code := run.resumeWorktree(t, plan, "--plan-json", `{"summary":"Plan","steps":["Implement"],"verification_commands":[{"id":"plan-extra","kind":"custom","argv":["true"]}]}`)
		assertProcessPauseSimulation(t, pause, code, workflow.InterruptReviewRequired, 1, 1, false)
		if pause.Simulated {
			t.Fatal("real Builder, command Verifier and external roles reported simulation")
		}
		done, code := run.resumeWorktree(t, pause, "--decision=approve", "--summary=Approved")
		assertVerifiedDelivery(t, done, code, "verify-001")
		cp := done.State.CodeCheckpoint
		if head := worktreeFixtureGit(t, repo, "rev-parse", cp.GitRef); head != done.Delivery.FinalCommit {
			t.Fatalf("private checkpoint ref = %q", head)
		}
		t.Setenv("PATH", t.TempDir())
		status, code := run.status(t)
		if code != 0 || status.LastVerification == nil || len(status.VerifierConfig.Commands) != 3 {
			t.Fatalf("subprocess-free status exit %d: %+v", code, status)
		}
		report := readVerificationReports(t, run, 1)[0]
		if !report.Passed || len(report.Results) != 4 || report.Commands[0].Source != "cli" || report.Commands[3].Source != "plan" {
			t.Fatalf("unexpected persisted command order: %+v", report)
		}
		assertExecutorFileMode(t, verificationFixtureReportPath(run, report.VerifyID), 0600)
	})

	for _, action := range []string{"new", "continue"} {
		t.Run("fail then repair with "+action+" session and review revise", func(t *testing.T) {
			run, fixture := newWorktreeFixtureRun(t, binary, `
printf '%s\n' "$*" >> "$0.args"
if [ -f implementation.txt ]; then
    printf 'passes verification\n' >> implementation.txt
else
    printf 'first attempt\n' > implementation.txt
fi
`+successfulStubVersionFixtureBuild)
			repo, _ := initWorktreeFixtureRepo(t)
			args := append(worktreeRunArgs(t, run, repo, fixture), "--reviewer-mode=external", "--verifier-mode=command",
				"--verify-cmd=grep -q 'passes verification' implementation.txt")
			if action == "continue" {
				args = append(args, "--verify-repair-session-action=continue")
			}
			first, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
			assertProcessPause(t, first, code, workflow.InterruptReviewRequired, 1, 0)
			if first.State.Quotas.VerifyReworkCount != 1 || first.State.CodeCheckpoint.Kind != workflow.CodeCheckpointPostVerifyRepair ||
				!strings.Contains(first.State.BuildResult.Feedback, "cli-001: command_failed (exit 1)") {
				t.Fatalf("repair did not receive deterministic command evidence: %+v", first.State)
			}
			second, code := run.resumeWorktree(t, first, "--decision=revise", "--summary=Revise", "--feedback=Add more coverage")
			assertProcessPause(t, second, code, workflow.InterruptReviewRequired, 1, 1)
			if second.State.CodeCheckpoint.CommitSHA == first.State.CodeCheckpoint.CommitSHA ||
				second.State.CodeCheckpoint.Kind != workflow.CodeCheckpointPostReviewRepair {
				t.Fatalf("review repair did not advance the checkpoint: %+v", second.State.CodeCheckpoint)
			}
			done, code := run.resumeWorktree(t, second, "--decision=approve", "--summary=Approved")
			assertVerifiedDelivery(t, done, code, "verify-003")
			reports := readVerificationReports(t, run, 3)
			if reports[0].FailureKind != "command_failed" || !reports[1].Passed || !reports[2].Passed ||
				reports[1].VerifiedCommit != first.State.CodeCheckpoint.CommitSHA || reports[2].VerifiedCommit != second.State.CodeCheckpoint.CommitSHA {
				t.Fatalf("verification did not follow the checkpoint chain: %+v", reports)
			}
			launches := strings.Split(strings.TrimSpace(string(readExecutorFile(t, fixture+".args"))), "\n")
			if len(launches) != 3 || strings.Contains(launches[0], " --session ") ||
				strings.Contains(launches[1], " --session ") != (action == "continue") ||
				strings.Contains(launches[2], " --session ") {
				t.Fatalf("unexpected build/repair sessions: %q", launches)
			}
		})
	}

	t.Run("verification rework budget exhausted", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, successfulStubVersionFixtureBuild)
		repo, _ := initWorktreeFixtureRepo(t)
		args := append(worktreeRunArgs(t, run, repo, fixture), "--verifier-mode=command", "--verify-cmd=false", "--max-verify-reworks=1")
		done, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
		assertProcessTerminal(t, done, code, 2, workflow.StatusVerifyReworkBudgetExhausted)
		if done.State.Quotas.VerifyReworkCount != 1 || done.Error.Code != string(workflow.StatusVerifyReworkBudgetExhausted) {
			t.Fatalf("unexpected budget outcome: %+v", done)
		}
		readVerificationReports(t, run, 2)
	})

	for _, scenario := range []struct {
		name, goArgs, failure string
		allowSkip             bool
	}{
		{"test skip rejected", "", "test_skipped", false},
		{"test skip allowed", "", "", true},
		{"zero tests rejected", "-run ^NoMatch$", "zero_tests_executed", false},
		{"mixed packages pass", "-run ^TestWorks$", "", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			run, fixture := newWorktreeFixtureRun(t, binary,
				"printf '\\n// Builder updated the test file.\\n' >> checks/check_test.go\n"+successfulStubVersionFixtureBuild)
			repo := initCommandGoRepo(t)
			argv := append([]string{"go", "test", "-C", "checks"}, strings.Fields(scenario.goArgs)...)
			argv = append(argv, "./...")
			spec, err := json.Marshal(workflow.VerifyCommandSpec{ID: "go-tests", Kind: "test", Argv: argv, AllowSkip: scenario.allowSkip})
			if err != nil {
				t.Fatal(err)
			}
			args := append(worktreeRunArgs(t, run, repo, fixture), "--verifier-mode=command", "--verify-spec", string(spec), "--max-verify-reworks=1")
			done, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
			attempts := 1
			if scenario.failure != "" {
				assertProcessTerminal(t, done, code, 2, workflow.StatusVerifyReworkBudgetExhausted)
				if done.State.Quotas.VerifyReworkCount != 1 {
					t.Fatal("test guard did not request repair")
				}
				attempts++
			} else {
				assertVerifiedDelivery(t, done, code, "verify-001")
			}
			report := readVerificationReports(t, run, attempts)[0]
			result := report.Results[0]
			if string(report.FailureKind) != scenario.failure || result.ExitCode != 0 ||
				!slices.Equal(result.EffectiveArgv[:6], []string{"go", "test", "-C", "checks", "-json", "-count=1"}) ||
				!slices.Equal(report.ChangedTestFiles, []string{"checks/check_test.go"}) ||
				!slices.Equal(result.TestStats.PackagesNoTests, []string{"example.test/checks/empty"}) {
				t.Fatalf("unexpected Go test guard evidence: %+v", report)
			}
		})
	}

	t.Run("tampered report blocks status listing resume and final delivery", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, successfulStubVersionFixtureBuild)
		repo, _ := initWorktreeFixtureRepo(t)
		args := append(worktreeRunArgs(t, run, repo, fixture), "--reviewer-mode=external", "--verifier-mode=command", "--verify-cmd=true")
		pause, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
		assertProcessPause(t, pause, code, workflow.InterruptReviewRequired, 1, 0)
		path := verificationFixtureReportPath(run, "verify-001")
		original := readExecutorFile(t, path)
		writeWorktreeFixtureFile(t, path, string(original)+"\n")
		before := run.files(t)
		status, code := run.status(t)
		if code != 1 || status.Error == nil || status.Error.Code != "verification_integrity_error" {
			t.Fatalf("status accepted corrupted evidence: %+v", status)
		}
		var reportFailure struct{ Error workflow.ErrorInfo }
		runProcessDiscovery(t, binary, 1, &reportFailure, "runs", "verification", "--run-id", run.id)
		if reportFailure.Error.Code != "verification_integrity_error" {
			t.Fatalf("report listing accepted corrupted evidence: %+v", reportFailure)
		}
		rejected, code := run.resume(t, pause.Interrupt.InterruptID, "--decision=approve", "--summary=Approve")
		assertRejected(t, rejected, code, "verification_integrity_error")
		run.checkFiles(t, before)

		writeWorktreeFixtureFile(t, path, string(original))
		manager := startP7bDelivery(t, run)
		writeWorktreeFixtureFile(t, path, string(original)+"\n")
		if _, err := manager.FinalizeDelivery(t.Context(), pause.State.Clone()); executorErrorCode(err, "") != "verification_integrity_error" {
			t.Fatalf("final delivery accepted corrupted evidence: %v", err)
		}
	})

	t.Run("worktree mutation stops verification and preserves the evidence", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, successfulStubVersionFixtureBuild)
		repo, _ := initWorktreeFixtureRepo(t)
		args := append(worktreeRunArgs(t, run, repo, fixture), "--verifier-mode=command", "--max-verify-reworks=0",
			"--verify-cmd=touch mutated.txt", "--verify-cmd=touch later.txt")
		done, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
		if runtime.GOOS == "darwin" {
			if code == 0 || done.Delivery != nil {
				t.Fatal("write should fail")
			}
			report := readVerificationReports(t, run, 1)[0]
			if report.Passed || !report.SecurityBoundary.OSSandboxEnforced || report.Integrity.WorktreeMutated || report.Results[0].ExitCode == 0 {
				t.Fatalf("expected prevention before mutation: %+v", report)
			}
			return
		}
		assertProcessTerminal(t, done, code, 1, workflow.StatusFailed)
		if done.Error.Code != "verification_worktree_mutated" || done.State.Quotas.VerifyReworkCount != 0 || done.State.VerifyResult != nil {
			t.Fatalf("mutation did not fail closed: %+v", done)
		}
		status, code := run.status(t)
		if code != 0 || status.LastVerification == nil {
			t.Fatalf("mutation state is unreadable: %+v", status)
		}
		root := status.WorkspaceSpec.WorktreePath
		if _, err := os.Stat(filepath.Join(root, "mutated.txt")); err != nil {
			t.Fatal("mutation evidence was cleaned:", err)
		}
		assertWorktreeFixtureAbsent(t, filepath.Join(root, "later.txt"))
		report := readVerificationReports(t, run, 1)[0]
		if report.Passed || !report.Integrity.WorktreeMutated || report.FailureKind != "worktree_mutated" || len(report.Results) != 1 {
			t.Fatalf("unexpected mutation report: %+v", report)
		}
	})

	t.Run("index mutation is preserved and fails closed", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, successfulStubVersionFixtureBuild)
		repo, _ := initWorktreeFixtureRepo(t)
		args := append(worktreeRunArgs(t, run, repo, fixture), "--verifier-mode=command", "--max-verify-reworks=0",
			"--verify-cmd=git update-index --assume-unchanged source.txt")
		done, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
		if runtime.GOOS == "darwin" {
			if code == 0 || done.Delivery != nil {
				t.Fatal("write should fail")
			}
			report := readVerificationReports(t, run, 1)[0]
			if report.Passed || !report.SecurityBoundary.OSSandboxEnforced || report.Integrity.WorktreeMutated || report.Results[0].ExitCode == 0 {
				t.Fatalf("expected prevention before mutation: %+v", report)
			}
			return
		}
		assertProcessTerminal(t, done, code, 1, workflow.StatusFailed)
		if done.Error.Code != "verification_worktree_mutated" || done.State.Quotas.VerifyReworkCount != 0 {
			t.Fatalf("index mutation did not fail closed: %+v", done)
		}
		status, code := run.status(t)
		if code != 0 {
			t.Fatalf("mutation status exit %d: %+v", code, status)
		}
		if got := worktreeFixtureGit(t, status.WorkspaceSpec.WorktreePath, "ls-files", "-v", "source.txt"); got != "h source.txt" {
			t.Fatalf("verification state was reset: %q", got)
		}
		report := readVerificationReports(t, run, 1)[0]
		if !report.Integrity.WorktreeMutated || report.Results[0].ExitCode != 0 {
			t.Fatalf("index mutation evidence was lost: %+v", report)
		}
	})

	t.Run("replan rollback preserves CLI commands and requires a new report", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, `
if [ ! -f "$0.first" ]; then
    touch "$0.first"
    printf 'first plan\n' > first.txt
else
    test ! -e first.txt
    printf 'second plan\n' > second.txt
fi
`+successfulStubVersionFixtureBuild)
		repo, _ := initWorktreeFixtureRepo(t)
		args := append(worktreeRunArgs(t, run, repo, fixture), "--verifier-mode=command", "--verify-cmd=test -f source.txt",
			"--planner-mode=external", "--reviewer-mode=external")
		plan1, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
		assertProcessPauseSimulation(t, plan1, code, workflow.InterruptPlanRequired, 1, 0, false)
		review1, code := run.resumeWorktree(t, plan1, "--plan-json", externalPlanJSON)
		assertProcessPauseSimulation(t, review1, code, workflow.InterruptReviewRequired, 1, 1, false)
		plan2, code := run.resumeWorktree(t, review1, "--decision=replan", "--summary=Replan", "--rollback-to=base")
		assertProcessPauseSimulation(t, plan2, code, workflow.InterruptPlanRequired, 2, 2, false)
		if plan2.State.VerifyResult != nil {
			t.Fatal("replan exposed stale verification")
		}
		before := run.files(t)
		rejected, code := run.resumeWorktree(t, plan2, "--plan-json",
			`{"summary":"Shadow the locked command","steps":["Build"],"verification_commands":[{"id":"cli-001","kind":"custom","argv":["true"],"allow_skip":true}]}`)
		assertRejected(t, rejected, code, "invalid_resume")
		run.checkFiles(t, before)
		review2, code := run.resumeWorktree(t, plan2, "--plan-json", externalPlanJSON)
		assertProcessPauseSimulation(t, review2, code, workflow.InterruptReviewRequired, 2, 3, false)
		done, code := run.resumeWorktree(t, review2, "--decision=approve", "--summary=Approved")
		assertVerifiedDelivery(t, done, code, "verify-002")
		reports := readVerificationReports(t, run, 2)
		if reports[0].PlanVersion != 1 || reports[1].PlanVersion != 2 ||
			reports[0].CommandSetSHA256 != reports[1].CommandSetSHA256 || reports[0].VerifiedCommit == reports[1].VerifiedCommit ||
			!slices.Equal(reports[1].Results[0].Argv, []string{"test", "-f", "source.txt"}) {
			t.Fatalf("locked replan evidence: %+v", reports)
		}
	})

	t.Run("validly hashed evidence for another commit cannot deliver", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, "printf 'commit\n' > changed.txt\n"+successfulStubVersionFixtureBuild)
		repo, base := initWorktreeFixtureRepo(t)
		args := append(worktreeRunArgs(t, run, repo, fixture), "--reviewer-mode=external", "--verifier-mode=command", "--verify-cmd=true")
		pause, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", args...)
		assertProcessPause(t, pause, code, workflow.InterruptReviewRequired, 1, 0)
		manager := startP7bDelivery(t, run)
		state := pause.State.Clone()
		state.VerifyResult.Report.VerifiedCommit = base
		data, err := json.Marshal(state.VerifyResult.Report)
		if err != nil {
			t.Fatal(err)
		}
		writeWorktreeFixtureFile(t, verificationFixtureReportPath(run, "verify-001"), string(data))
		sum := sha256.Sum256(data)
		state.VerifyResult.ReportSHA256 = hex.EncodeToString(sum[:])
		metaPath := filepath.Join(run.stateDir, run.id, "run.json")
		var meta storage.RunMetadata
		if err := json.Unmarshal(readExecutorFile(t, metaPath), &meta); err != nil {
			t.Fatal(err)
		}
		meta.LastVerification.VerifiedCommit = base
		meta.LastVerification.ReportSHA256 = state.VerifyResult.ReportSHA256
		meta.VerificationHistory[0] = *meta.LastVerification
		data, err = json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		writeWorktreeFixtureFile(t, metaPath, string(data))
		if _, err := manager.FinalizeDelivery(t.Context(), state); executorErrorCode(err, "") != "unverified_delivery" {
			t.Fatalf("final gate accepted a different verified commit: %v", err)
		}
	})

	t.Run("direct mode explicitly has no Git binding", func(t *testing.T) {
		run := newProcessRun(t, binary)
		result, code := run.run(t, "--workspace-mode=direct", "--workspace", t.TempDir(), "--verifier-mode=command", "--verify-cmd=true")
		assertProcessTerminal(t, result, code, 0, workflow.StatusCompleted)
		if result.Delivery == nil || result.Delivery.GitCommitBound || result.Delivery.VerifiedCommit != "" ||
			!strings.Contains(result.Delivery.VerificationNote, "no Git commit binding or final delivery gate") {
			t.Fatalf("direct mode delivery: %+v", result.Delivery)
		}
		report := readVerificationReports(t, run, 1)[0]
		if report.GitCommitBound || report.VerifiedCommit != "" || !report.Passed {
			t.Fatalf("direct mode report: %+v", report)
		}
	})

	t.Run("command cancellation saves evidence without consuming quota", func(t *testing.T) {
		run := newProcessRun(t, binary)
		result, code := run.run(t, "--workspace-mode=direct", "--workspace", t.TempDir(), "--verifier-mode=command",
			"--verify-cmd=sleep 60", "--verify-cmd=true", "--timeout=1s")
		assertProcessTerminal(t, result, code, 130, workflow.StatusCanceled)
		if result.Error.Code != "canceled" || result.State.Quotas.VerifyReworkCount != 0 {
			t.Fatalf("unexpected cancellation: %+v", result)
		}
		report := readVerificationReports(t, run, 1)[0]
		if report.FailureKind != "canceled" || len(report.Results) != 1 {
			t.Fatalf("unexpected canceled attempt evidence: %+v", report)
		}
	})

	t.Run("mock verifier never reports verified code", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, successfulStubVersionFixtureBuild)
		repo, _ := initWorktreeFixtureRepo(t)
		done, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", worktreeRunArgs(t, run, repo, fixture)...)
		assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)
		if done.Delivery == nil || done.Delivery.CodeVerified || done.Delivery.GitCommitBound ||
			done.Delivery.VerifiedCommit != "" || !done.Simulated {
			t.Fatalf("mock verifier delivery: %+v", done.Delivery)
		}
		readVerificationReports(t, run, 0)
	})
}

func assertVerifiedDelivery(t *testing.T, result workflow.RunResult, code int, id string) {
	t.Helper()
	assertProcessTerminal(t, result, code, 0, workflow.StatusCompleted)
	delivery := result.Delivery
	if delivery == nil || delivery.VerificationMode != workflow.RoleModeCommand || !delivery.CodeVerified ||
		!delivery.GitCommitBound || delivery.FinalCommit == "" || delivery.FinalCommit != delivery.VerifiedCommit ||
		delivery.VerificationReportID != id || len(delivery.VerificationReportSHA256) != 64 {
		t.Fatalf("invalid verified delivery: %+v", delivery)
	}
}

func verificationFixtureReportPath(run processRun, id string) string {
	return filepath.Join(run.stateDir, run.id, "artifacts", id, "report.json")
}

func readVerificationReports(t *testing.T, run processRun, count int) []workflow.VerificationReport {
	t.Helper()
	var result struct {
		Reports          []workflow.VerificationReport   `json:"reports"`
		LastVerification *workflow.VerificationReportRef `json:"last_verification"`
	}
	runProcessDiscovery(t, run.binary, 0, &result, "runs", "verification", "--run-id", run.id)
	if len(result.Reports) != count || (result.LastVerification != nil) != (count > 0) {
		t.Fatalf("unexpected reports: %+v", result)
	}
	return result.Reports
}

func initCommandGoRepo(t *testing.T) string {
	t.Helper()
	repo, _ := initWorktreeFixtureRepo(t)
	checks := filepath.Join(repo, "checks")
	if err := os.MkdirAll(filepath.Join(checks, "empty"), 0700); err != nil {
		t.Fatal(err)
	}
	writeWorktreeFixtureFile(t, filepath.Join(checks, "go.mod"), "module example.test/checks\n\ngo 1.27.2\n")
	writeWorktreeFixtureFile(t, filepath.Join(checks, "check_test.go"), "package checks\nimport \"testing\"\nfunc TestWorks(t *testing.T) {}\nfunc TestSkipped(t *testing.T) { t."+"Skip(\"fixture\") }\n")
	writeWorktreeFixtureFile(t, filepath.Join(checks, "empty", "empty.go"), "package empty\n")
	worktreeFixtureGit(t, repo, "add", "-A")
	worktreeFixtureGit(t, repo, "commit", "-qm", "Verification fixtures")
	return repo
}

func startP7bDelivery(t *testing.T, run processRun) *worktreeCodeManager {
	t.Helper()
	store, err := storage.New(run.stateDir, "csm-m01.4-v1")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.LockRun(run.id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	snapshot, err := store.ValidateForResume(run.id, "csm-m01.4-v1")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := savedWorktreeSpec(store, snapshot.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkRunning(run.id); err != nil {
		t.Fatal(err)
	}
	return &worktreeCodeManager{store: store, spec: spec, snapshot: snapshot.Metadata.WorkspaceSpec,
		manifest: *snapshot.CodeCheckpoints, manifestSHA: snapshot.Metadata.CodeCheckpointsSHA256}
}

func TestCrossProcessP7cBuilderFaults(t *testing.T) {
	useEmptyCLIConfig(t)
	binary := buildTestCLI(t)
	for _, tc := range []struct {
		scenario                string
		exit                    int
		status                  workflow.Status
		env, protocol, attempts int
	}{
		{"transient_tls_then_pass", 0, workflow.StatusCompleted, 1, 0, 2},
		{"transient_tls_always", 2, workflow.StatusEnvRetryBudgetExhausted, 1, 0, 2},
		{"protocol_error_then_pass", 0, workflow.StatusCompleted, 0, 1, 2},
		{"protocol_error_always", 2, workflow.StatusProtocolRetryBudgetExhausted, 0, 1, 2},
		{"permanent_auth_error", 1, workflow.StatusFailed, 0, 0, 1},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			run := newProcessRun(t, binary)
			repo, base := initWorktreeFixtureRepo(t)
			got, code := run.run(t, "--builder-executor=fake", "--workspace", repo, "--workspace-mode=worktree",
				executorConfigArg(t, map[string]string{"scenario": tc.scenario}), "--retry-backoff=0s",
				"--verifier-mode=command", "--verify-cmd=test ! -e failed-edit.txt")
			assertProcessTerminal(t, got, code, tc.exit, tc.status)
			q := got.State.Quotas
			if q.EnvRetryCount != tc.env || q.ProtocolRetryCount != tc.protocol || q.ReworkCount != 0 ||
				q.VerifyReworkCount != 0 || q.ReviewReworkCount != 0 || q.ReplanCount != 0 {
				t.Fatalf("unexpected independent quotas: %+v", q)
			}
			status, code := run.status(t)
			if code != 0 || status.NextStepSeq != tc.attempts+1 || len(status.TokenUsage.Steps) != tc.attempts {
				t.Fatalf("unexpected attempt history: %+v", status)
			}
			wantRecords := tc.attempts
			if tc.exit == 0 {
				wantRecords--
				assertVerifiedDelivery(t, got, tc.exit, "verify-001")
			}
			if len(status.FailedAttempts) != wantRecords {
				t.Fatalf("failed attempts = %+v", status.FailedAttempts)
			}
			for i, attempt := range status.FailedAttempts {
				expectedRollback := i == 0 && tc.attempts == 2
				if attempt.WorktreeRolledBack != expectedRollback || attempt.WorktreeDirty != (tc.attempts == 2) {
					t.Fatalf("unexpected worktree evidence: %+v", attempt)
				}
				patch := readExecutorFile(t, attempt.PatchPath)
				assertExecutorFileMode(t, attempt.PatchPath, 0600)
				assertExecutorFileMode(t, filepath.Join(filepath.Dir(attempt.PatchPath), "failed-attempt.json"), 0600)
				if fmt.Sprintf("%x", sha256.Sum256(patch)) != attempt.PatchSHA256 ||
					(attempt.WorktreeDirty && (attempt.PatchStatus != "complete" || !bytes.Contains(patch, []byte("half-finished simulated edit")))) ||
					(!attempt.WorktreeDirty && attempt.PatchStatus != "empty") {
					t.Fatalf("unexpected patch: %+v, %q", attempt, patch)
				}
			}
			for i := 1; i <= tc.attempts; i++ {
				step := filepath.Join(run.stateDir, run.id, "artifacts", fmt.Sprintf("step-%03d-fake", i))
				data := readExecutorFile(t, filepath.Join(step, "intent.json"))
				if !bytes.Contains(data, []byte(`"session_action":"new"`)) {
					t.Fatalf("unexpected attempt intent: %s", data)
				}
				assertExecutorFileMode(t, filepath.Join(step, "process.json"), 0600)
			}
			if tc.exit == 2 {
				path := status.WorkspaceSpec.WorktreePath
				if !strings.Contains(worktreeFixtureGit(t, path, "status", "--porcelain"), "failed-edit.txt") {
					t.Fatal("terminal failure lost dirty files")
				}
				var failure struct{ Error workflow.ErrorInfo }
				runProcessDiscovery(t, binary, 1, &failure, "runs", "cleanup", "--run-id", run.id)
				if failure.Error.Code != "git_state_violation" {
					t.Fatalf("cleanup accepted dirty files: %+v", failure)
				}
				var cleaned runCleanupResult
				runProcessDiscovery(t, binary, 0, &cleaned, "runs", "cleanup", "--run-id", run.id, "--discard-dirty")
				if !cleaned.OK || worktreeFixtureGit(t, repo, "rev-parse", "refs/heads/"+status.WorkspaceSpec.Branch) != base {
					t.Fatalf("cleanup damaged the delivery branch: %+v", cleaned)
				}
			}
		})
	}
	t.Run("capture failure preserves both index and worktree", func(t *testing.T) {
		run, fixture := newWorktreeFixtureRun(t, binary, `
printf 'staged version\n' > source.txt
git add source.txt || exit 2
printf 'worktree version\n' > source.txt
printf '%s\n' '{"type":"turn.failed","message":"upstream TLS handshake timeout"}'
exit 1
`)
		repo, _ := initWorktreeFixtureRepo(t)
		got, code := executeWorkflowWithPrefix(t, binary, "[CSM] ", worktreeRunArgs(t, run, repo, fixture)...)
		assertProcessTerminal(t, got, code, 1, workflow.StatusFailed)
		if got.Error.Code != "failed_attempt_capture_failed" || got.State.Quotas.EnvRetryCount != 0 ||
			got.Error.Diagnostics == nil || got.Error.Diagnostics.FailedAttempt == nil {
			t.Fatalf("capture failure did not stop retry: %+v", got.Error)
		}
		record := got.Error.Diagnostics.FailedAttempt
		status, code := run.status(t)
		if code != 0 || status.NextStepSeq != 2 || record.PatchStatus != "capture_failed" ||
			!record.WorktreeDirty || record.WorktreeRolledBack {
			t.Fatalf("failed capture was not preserved: %+v", record)
		}
		path := status.WorkspaceSpec.WorktreePath
		if got := worktreeFixtureGit(t, path, "show", ":source.txt"); got != "staged version" {
			t.Fatalf("failed capture changed the index to %q", got)
		}
		if got := string(readExecutorFile(t, filepath.Join(path, "source.txt"))); got != "worktree version\n" {
			t.Fatalf("failed capture changed the worktree to %q", got)
		}
	})

	t.Run("direct mode has no retries", func(t *testing.T) {
		run := newProcessRun(t, binary)
		args := []string{"--builder-executor=fake", "--workspace", t.TempDir(), "--workspace-mode=direct", `--executor-config={"scenario":"transient_tls_always"}`}
		rejected, code := run.run(t, append(slices.Clone(args), "--max-env-retries=1")...)
		if code != 1 || rejected.Error == nil || rejected.Error.Code != "invalid_request" {
			t.Fatalf("accepted direct-mode retry budget: %+v", rejected)
		}
		got, code := run.run(t, args...)
		assertProcessTerminal(t, got, code, 1, workflow.StatusFailed)
		if q := got.State.Quotas; q.EnvRetryCount != 0 || q.MaxEnvRetries != 0 || got.Error.Code != "env_error" {
			t.Fatalf("unexpected direct-mode retry: %+v", got)
		}
	})
}

func TestCrossProcessP7cUsageLimit(t *testing.T) {
	useEmptyCLIConfig(t)
	binary := buildCSM(t)
	for _, tc := range []struct {
		name, action string
		maxSteps     int
		exit         int
		status       workflow.Status
	}{
		{"resume", "--resume-build", 64, 0, workflow.StatusCompleted},
		{"abort", "--abort", 64, 2, workflow.StatusAborted},
		{"step limit", "--resume-build", 2, 2, workflow.StatusMaxStepsExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newProcessRun(t, binary)
			repo, base := initWorktreeFixtureRepo(t)
			pause, code := run.run(t, "--builder-executor=fake", "--workspace", repo, "--workspace-mode=worktree",
				"--max-steps="+strconv.Itoa(tc.maxSteps), `--executor-config={"scenario":"dirty_paused_limit_then_pass"}`)
			if code != 10 || pause.Status != workflow.StatusPausedLimit || pause.Interrupt == nil ||
				pause.Interrupt.Kind != workflow.InterruptBuilderPausedLimit || pause.Interrupt.PausedLimit == nil {
				t.Fatalf("unexpected usage-limit pause with exit %d: %+v", code, pause)
			}
			var failure struct{ Error workflow.ErrorInfo }
			runProcessDiscovery(t, binary, 1, &failure, "runs", "cleanup", "--run-id", run.id, "--discard-dirty")
			if failure.Error.Code != "run_paused_limit" {
				t.Fatalf("cleanup accepted usage-limit pause: %+v", failure)
			}
			before := run.files(t)
			for _, action := range []string{"continue", "recover_turn"} {
				rejected, code := run.resume(t, pause.Interrupt.InterruptID, "--resume-build", "--builder-session-action="+action)
				if code != 1 || rejected.Error == nil {
					t.Fatalf("accepted %s session: %+v", action, rejected)
				}
				run.checkFiles(t, before)
			}
			status, code := run.status(t)
			attempt := pause.Interrupt.PausedLimit.Diagnostics.FailedAttempt
			if code != 0 || attempt == nil || !attempt.WorktreeRolledBack || attempt.PatchStatus != "complete" ||
				worktreeFixtureGit(t, status.WorkspaceSpec.WorktreePath, "status", "--porcelain") != "" ||
				worktreeFixtureGit(t, status.WorkspaceSpec.WorktreePath, "rev-parse", "HEAD") != base {
				t.Fatalf("usage-limit rollback missing: %+v", status)
			}
			got, code := run.resume(t, pause.Interrupt.InterruptID, tc.action)
			assertProcessTerminal(t, got, code, tc.exit, tc.status)
			status, code = run.status(t)
			wantNext := 2
			if tc.exit == 0 {
				wantNext = 3
				if got.State.BuilderSession == nil || got.State.BuilderSession.Action != workflow.SessionActionNew {
					t.Fatalf("resumed Builder did not use a new session: %+v", got.State)
				}
			}
			if code != 0 || status.NextStepSeq != wantNext {
				t.Fatalf("unexpected resume allocations: %+v", status)
			}
			if tc.status == workflow.StatusAborted {
				var cleaned runCleanupResult
				runProcessDiscovery(t, binary, 0, &cleaned, "runs", "cleanup", "--run-id", run.id)
				if !cleaned.OK {
					t.Fatal("aborted pause failed cleanup")
				}
			}
		})
	}
}

func TestCrossProcessP7cCrashRecovery(t *testing.T) {
	useEmptyCLIConfig(t)
	binary := buildTestCLI(t)
	t.Run("live inherited lock then post-allocation abort", func(t *testing.T) {
		run := newProcessRun(t, binary)
		repo, _ := initWorktreeFixtureRepo(t)
		pause := run.pauseAtPlanner(t, "--builder-executor=fake", `--executor-config={"scenario":"orphan_grandchild_crash"}`,
			"--workspace", repo, "--workspace-mode=worktree")
		dir := filepath.Join(run.stateDir, run.id, "artifacts", "step-001-fake")
		release := func() { _ = os.WriteFile(filepath.Join(dir, "orphan-release"), nil, 0o600) }
		t.Cleanup(release)
		cmd := exec.CommandContext(t.Context(), binary, run.resumeArgs(pause.Interrupt.InterruptID, "--plan-json", externalPlanJSON)...)
		killRecoveryFixture(t, cmd, filepath.Join(dir, "orphan-ready"), nil)
		var assessment storage.RecoveryAssessment
		args := []string{"runs", "recover", "--run-id", run.id}
		before := run.files(t)
		runProcessDiscovery(t, binary, 0, &assessment, args...)
		if !assessment.ResidualProcessActive || assessment.CanAbort || assessment.CanRecoverToPause ||
			assessment.ProcessDetectionScope != "inherited_exec_lock" ||
			!strings.Contains(assessment.ProcessDetectionLimitation, "setsid") ||
			!slices.Equal(assessment.ResidualProcessSteps, []string{"step-001-fake"}) {
			t.Fatalf("orphan Executor not detected: %+v", assessment)
		}
		for _, action := range []string{"--to-pause", "--abort"} {
			runProcessDiscovery(t, binary, 1, &assessment, append(slices.Clone(args), action)...)
			if assessment.Error == nil || assessment.Error.Code != "residual_process_running" {
				t.Fatalf("live Executor did not block %s: %+v", action, assessment)
			}
		}
		var failure struct{ Error workflow.ErrorInfo }
		runProcessDiscovery(t, binary, 1, &failure, "runs", "cleanup", "--run-id", run.id, "--discard-dirty")
		if failure.Error.Code != "residual_process_running" {
			t.Fatalf("cleanup missed locked Executor: %+v", failure)
		}
		run.checkFiles(t, before)
		release()
		store, err := storage.New(run.stateDir, "csm-m01.4-v1")
		if err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(5 * time.Second); ; {
			active, err := store.ProbeResidualProcesses(run.id)
			if err != nil || time.Now().After(deadline) {
				t.Fatalf("Executor lock failed to release: %v, %v", active, err)
			}
			if len(active) == 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		assessment = storage.RecoveryAssessment{}
		runProcessDiscovery(t, binary, 1, &assessment, append(slices.Clone(args), "--to-pause")...)
		if assessment.Error == nil || assessment.Error.Code != "recovery_unsafe" || !assessment.CanAbort ||
			!slices.Contains(assessment.BlockingReasons, "step_cursor_changed") ||
			!slices.Contains(assessment.BlockingReasons, "post_boundary_artifact:step-001-fake") {
			t.Fatalf("post-allocation recovery not blocked: %+v", assessment)
		}
		assessment = storage.RecoveryAssessment{}
		runProcessDiscovery(t, binary, 0, &assessment, append(slices.Clone(args), "--abort")...)
		if !assessment.CrashAborted || assessment.Status != workflow.StatusAborted || assessment.FailedAttempt == nil ||
			!assessment.FailedAttempt.WorktreeDirty || assessment.FailedAttempt.WorktreeRolledBack {
			t.Fatalf("crash abort lost its evidence: %+v", assessment)
		}
		after := run.files(t)
		if !bytes.Equal(before["checkpoint.bin"], after["checkpoint.bin"]) ||
			!bytes.HasPrefix(after["trace.jsonl"], before["trace.jsonl"]) {
			t.Fatal("crash abort changed the checkpoint or previous trace")
		}
		runProcessDiscovery(t, binary, 1, &failure, "runs", "cleanup", "--run-id", run.id)
		runProcessDiscovery(t, binary, 0, new(runCleanupResult), "runs", "cleanup", "--run-id", run.id, "--discard-dirty")
	})
	t.Run("pre-allocation crash restores the original pause", func(t *testing.T) {
		run := newProcessRun(t, binary)
		repo, _ := initWorktreeFixtureRepo(t)
		pause := run.pauseAtPlanner(t, "--builder-executor=fake", "--workspace", repo, "--workspace-mode=worktree")
		before := run.files(t)
		ready := filepath.Join(t.TempDir(), "marked-running")
		helper, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), helper, "-test.run=^TestP7cRecoveryBoundaryHelper$")
		cmd.Env = append(os.Environ(), "CSM_TEST_RECOVERY_MARKER="+ready, "CSM_TEST_RECOVERY_RUN_ID="+run.id)
		killRecoveryFixture(t, cmd, ready, nil)
		var assessment storage.RecoveryAssessment
		args := []string{"runs", "recover", "--run-id", run.id}
		runProcessDiscovery(t, binary, 0, &assessment, args...)
		if !assessment.CanRecoverToPause || !assessment.CheckpointIntact || !assessment.TraceIntact || !assessment.WorktreeClean {
			t.Fatalf("safe boundary misclassified: %+v", assessment)
		}
		runProcessDiscovery(t, binary, 0, &assessment, append(args, "--to-pause")...)
		if assessment.Status != workflow.StatusInterrupted {
			t.Fatalf("unexpected recovered state: %+v", assessment)
		}
		after := run.files(t)
		if !bytes.Equal(before["checkpoint.bin"], after["checkpoint.bin"]) || !bytes.HasPrefix(after["trace.jsonl"], before["trace.jsonl"]) {
			t.Fatal("recovering the original pause regressed checkpoint or history")
		}
		status, code := run.status(t)
		if code != 0 || status.Interrupt.InterruptID != pause.Interrupt.InterruptID ||
			status.State.Quotas != pause.State.Quotas || status.NextStepSeq != 1 || status.ResumeCount != pause.ResumeCount ||
			status.Trace.CompletedSteps != pause.Trace.CompletedSteps ||
			status.Trace.Events[len(status.Trace.Events)-1].Type != workflow.TraceCrashRecovered {
			t.Fatalf("unexpected restored pause: %+v", status)
		}
		done, code := run.resume(t, pause.Interrupt.InterruptID, "--plan-json", externalPlanJSON, "--builder-session-action=continue")
		assertProcessTerminal(t, done, code, 0, workflow.StatusCompleted)
		if done.State.BuilderSession == nil || done.State.BuilderSession.Action != workflow.SessionActionNew {
			t.Fatalf("recovered Builder did not start a new session: %+v", done.State)
		}
	})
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

func TestP7cRecoveryBoundaryHelper(t *testing.T) {
	ready := os.Getenv("CSM_TEST_RECOVERY_MARKER")
	if ready == "" {
		return
	}
	id := os.Getenv("CSM_TEST_RECOVERY_RUN_ID")
	store, err := storage.New(os.Getenv("CSM_STATE_DIR"), "csm-m01.4-v1")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := store.LockRun(id)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := store.ValidateForResume(id, "csm-m01.4-v1"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkRunning(id); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Second)
}
