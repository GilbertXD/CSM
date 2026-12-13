package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"

	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/workflow"
)

func TestSDKExternalConsumerLocalReplace(t *testing.T) {
	const sdkModule = "github.com/GilbertXD/CSM/sdk/go"
	const consumerModule = "example.test/standalone-refplugin"
	sdkPath, err := filepath.Abs("../../sdk/go")
	if err != nil {
		t.Fatal(err)
	}
	sdkPath, err = filepath.EvalSymlinks(sdkPath)
	if err != nil {
		t.Fatal(err)
	}
	consumer := t.TempDir()
	consumer, err = filepath.EvalSymlinks(consumer)
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Dir(filepath.Dir(sdkPath))
	if rel, err := filepath.Rel(repo, consumer); err != nil || filepath.IsLocal(rel) {
		t.Fatalf("consumer must be outside the repository: %s", consumer)
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(consumer, "go.mod"), fmt.Appendf(nil,
		"module %s\n\ngo 1.27.2\n\nrequire %s v0.0.0\nreplace %s => %q\n",
		consumerModule, sdkModule, sdkModule, sdkPath))
	example := filepath.Join(sdkPath, "examples", "refplugin")
	files, err := filepath.Glob(filepath.Join(example, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("reference source: %v", err)
	}
	for _, path := range files {
		if !strings.HasSuffix(path, "_test.go") {
			write(filepath.Join(consumer, filepath.Base(path)), readExecutorFile(t, path))
		}
	}
	goCmd := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = consumer
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("local replace integration testing: go %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	modules := strings.Split(goCmd("list", "-m", "all"), "\n")
	if !slices.Equal(modules, []string{consumerModule, sdkModule + " v0.0.0 => " + sdkPath}) {
		t.Fatalf("unexpected consumer dependencies: %q", modules)
	}
	for _, dep := range strings.Fields(goCmd("list", "-deps", ".")) {
		if strings.HasPrefix(dep, "github.com/GilbertXD/CSM/internal/") {
			t.Fatalf("consumer depends on Core internals: %s", dep)
		}
	}
	pkg := filepath.Join(consumer, "package")
	bin := filepath.Join(pkg, "bin", "refplugin")
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	goCmd("build", "-ldflags=-X main.authProfile=none", "-o", bin, ".")
	manifest := exec.CommandContext(t.Context(), bin, "--write-manifest", filepath.Join(pkg, "plugin.json"))
	if out, err := manifest.CombinedOutput(); err != nil {
		t.Fatalf("write external manifest: %v\n%s", err, out)
	}

	csm := buildCSM(t)
	useEmptyCLIConfig(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CSM_PLUGINS_DIR", filepath.Join(t.TempDir(), "plugins"))
	var installed, verified pluginInfo
	runProcessDiscovery(t, csm, 0, &installed, "plugins", "install", "--from", pkg)
	runProcessDiscovery(t, csm, 0, &verified, "plugins", "verify", installed.Name)
	if !installed.Valid || !verified.Valid || installed.ManifestSHA256 != verified.ManifestSHA256 {
		t.Fatalf("external SDK manifest was not verified: %+v %+v", installed, verified)
	}
	t.Setenv("CSM_CONFIG", writeResponseFile(t, `{"default_effort":"high"}`))
	var inspected executorInspection
	runProcessDiscovery(t, csm, 0, &inspected, "executors", "inspect", installed.Name, "--refresh-policy")
	if inspected.PolicyStatus != "valid" || inspected.PolicyDescription == nil || len(inspected.PolicyDigest) != 64 {
		t.Fatal("missing bound policy description")
	}
	var local verifiedReadiness
	runProcessDiscovery(t, csm, 0, &local, "executors", "check", installed.Name)
	if local.Effective["model"].Value != "reference" || local.Effective["effort"].Source != "omitted" || len(local.Warnings) != 1 {
		t.Fatal("local policy differs from the fixed reference adapter")
	}
	runProcessDiscovery(t, csm, 1, &local, "executors", "check", installed.Name, "--effort=high")
	if local.Blocker == nil || local.Blocker.Field != "effort" || local.Blocker.Source != "flag" {
		t.Fatal("explicit conflict not identified")
	}
	var offline acceptance.Report
	runProcessDiscovery(t, csm, 0, &offline, "executors", "verify", installed.Name, "--mode", "offline")
	if !offline.Summary.OK || len(offline.Gates) != 8 || offline.Auth.LiveAuthVerified {
		t.Fatalf("unexpected offline verification: %+v", offline)
	}

	run := newProcessRun(t, csm)
	first, code := run.run(t, "--builder-executor", installed.Name, "--workspace", t.TempDir(),
		"--workspace-mode=direct", "--reviewer-mode=external")
	assertProcessPause(t, first, code, workflow.InterruptReviewRequired, 1, 0)
	if first.State.BuilderSession == nil || first.State.BuildResult == nil || first.State.BuildResult.Executor != installed.Name {
		t.Fatalf("missing external builder observations: %+v", first.State)
	}
	second, code := run.resume(t, first.Interrupt.InterruptID, "--decision=revise", "--summary=Continue reference work",
		"--feedback=Run a second turn", "--builder-session-action=continue")
	assertProcessPause(t, second, code, workflow.InterruptReviewRequired, 1, 1)
	session := second.State.BuilderSession
	if session == nil || session.SessionID != first.State.BuilderSession.SessionID ||
		session.EnvID != first.State.BuilderSession.EnvID || !strings.HasPrefix(second.State.BuildResult.Summary, "Turn 2: ") {
		t.Fatalf("CLI continuation replaced the reference plugin session: %+v", second.State)
	}
	last, code := run.resume(t, second.Interrupt.InterruptID, "--decision=approve", "--summary=Ready")
	assertProcessTerminal(t, last, code, 0, workflow.StatusCompleted)
	t.Run("cancel", func(t *testing.T) {
		run := newProcessRun(t, csm)
		workspace := t.TempDir()
		target := filepath.Join(t.TempDir(), "slow-reference-target")
		if err := os.WriteFile(target, []byte(`#!/bin/sh
if [ "$1" = "--version" ]; then printf '1.0.0\n'; exit 0; fi
printf 'ready\n'
exec /bin/sleep 30
`), 0o700); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(map[string]string{"binary": target})
		if err != nil {
			t.Fatal(err)
		}
		var stale verifiedReadiness
		runProcessDiscovery(t, csm, 1, &stale, "executors", "check", installed.Name, "--executor-config", string(raw))
		if stale.PolicyStatus != "stale" || stale.Blocker == nil {
			t.Fatal("target change did not invalidate policy")
		}
		runProcessDiscovery(t, csm, 0, &inspected, "executors", "inspect", installed.Name, "--refresh-policy", "--executor-config", string(raw))
		active := startAtBuilder(t, csm, "run", "--run-id", run.id, "--task", "Cancel reference work",
			"--builder-executor", installed.Name, "--workspace", workspace, "--workspace-mode=direct",
			"--executor-config", string(raw))
		step := filepath.Join(run.stateDir, run.id, "artifacts", "step-001-"+installed.Name)
		waitForExecutorCondition(t, "reference target to start", func() bool {
			data, err := os.ReadFile(filepath.Join(step, "stdout.log"))
			return err == nil && strings.Contains(string(data), "ready")
		})
		if err := active.cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		<-active.done
		assertProcessTerminal(t, decodeResult(t, &active.stdout), processExitCode(t, active.waitErr), 130, workflow.StatusCanceled)
		if held, err := executor.ProbeStepProcessLock(step); err != nil || held {
			t.Fatalf("canceled reference run retained its execution lock: held=%t err=%v", held, err)
		}
	})

}
