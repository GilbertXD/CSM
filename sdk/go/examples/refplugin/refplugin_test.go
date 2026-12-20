package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
	"github.com/GilbertXD/CSM/sdk/go/plugintest"
)

func TestReferencePlugin(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "refplugin")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build reference plugin: %v\n%s", err, out)
	}
	const secret = "synthetic-reference-secret"
	t.Setenv("REFPLUGIN_TOKEN", secret)
	for _, tc := range []struct {
		name string
		h    *plugintest.Harness
	}{
		{"in_process", plugintest.NewInProcess(reference{})},
		{"subprocess", plugintest.NewSubprocess(bin)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := json.Marshal(config{Binary: bin})
			if err != nil {
				t.Fatal(err)
			}
			description, err := tc.h.DescribePolicy(t.Context(), cepp.DescribePolicyParams{Config: cfg, CLIVersion: version, AuthMode: cepp.AuthEnvVar})
			if err != nil || !description.Model.Accepts("reference") || description.Model.Accepts("another") || description.Effort.Accepts("high") {
				t.Fatalf("description=%+v err=%v", description, err)
			}
			ready := referenceRequest(t, cfg)
			ready.Auth = cepp.AuthSelector{Mode: cepp.AuthEnvVar, EnvVar: "REFPLUGIN_TOKEN"}
			ready.Prompt = "reference: echo auth"
			ready.LaunchEnv = map[string]string{"REFPLUGIN_TOKEN": secret}
			slow := referenceRequest(t, cfg)
			slow.Prompt = "reference: wait"
			plugintest.CheckBasics(t, tc.h, plugintest.BasicCheckConfig{Run: ready, CancelableRun: slow, Secret: secret})
		})
	}
	t.Run("package staging", func(t *testing.T) {
		pkg := filepath.Join(t.TempDir(), "package")
		if out, err := exec.CommandContext(t.Context(), bin, "--stage-package", pkg).CombinedOutput(); err != nil {
			t.Fatalf("stage package: %v\n%s", err, out)
		}
		meta, err := plugintest.NewSubprocess(filepath.Join(pkg, "bin", filepath.Base(bin))).Handshake(t.Context())
		if err != nil || meta.Name != "refplugin" {
			t.Fatalf("staged entry handshake: %+v, %v", meta, err)
		}
	})
	t.Run("file and ambient authentication", func(t *testing.T) {
		hostHome := referenceDir(t)
		t.Setenv("HOME", hostHome)
		t.Setenv("USERPROFILE", hostHome)
		personal := filepath.Join(hostHome, ".reference")
		if err := os.Mkdir(personal, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(personal, authStateFile), []byte(`{"token":"poisoned-home-token"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		source := filepath.Join(referenceDir(t), authStateFile)
		contents := []byte(`{"token":"explicit-file-token"}`)
		if err := os.WriteFile(source, contents, 0o600); err != nil {
			t.Fatal(err)
		}
		h := plugintest.NewSubprocess(bin)
		for _, selector := range []cepp.AuthSelector{{Mode: cepp.AuthNativeAmbient}, {Mode: cepp.AuthFile, AuthSource: source}} {
			run := referenceRequest(t, []byte("{}"))
			run.Auth, run.Prompt = selector, "reference: echo auth"
			result, err := h.Execute(t.Context(), run, nil)
			if err != nil || result.OK == nil || !*result.OK || result.Output == nil || result.Output.Text != "[REDACTED]\n" {
				t.Fatalf("%s authentication: %+v, %v", selector.Mode, result, err)
			}
			staged, err := os.ReadFile(filepath.Join(run.Dirs.SessionDataDir, "home", authStateFile))
			if selector.Mode == cepp.AuthNativeAmbient && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("ambient auth staged a file: %v", err)
			}
			if selector.Mode == cepp.AuthFile && (err != nil || string(staged) != string(contents)) {
				t.Fatalf("explicit auth source was not staged: %q, %v", staged, err)
			}
		}
	})
	h := plugintest.NewSubprocess(bin)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	run := referenceRequest(t, []byte("{}"))
	first, err := h.Execute(ctx, run, nil)
	if err != nil || first.Reported.Session == nil {
		t.Fatalf("new session: %+v %v", first, err)
	}
	run.Dirs.StepArtifactDir = referenceDir(t)
	run.Session = *first.Reported.Session
	run.Session.Action = cepp.SessionContinue
	run.Prompt = "reference: wait"
	var cancelErr error
	second, err := h.Execute(ctx, run, func(_ cepp.ExecuteEventParams) { cancelErr = h.Cancel(cepp.CancelContext) })
	if err != nil || cancelErr != nil || second.Outcome != cepp.OutcomeCanceled || second.Reported.Session == nil {
		t.Fatalf("interrupted continuation: %+v %v %v", second, err, cancelErr)
	}
	run.Dirs.StepArtifactDir = referenceDir(t)
	run.Session = *second.Reported.Session
	run.Session.Action = cepp.SessionRecoverTurn
	run.Prompt = "resume the interrupted turn"
	third, err := h.Execute(ctx, run, nil)
	if err != nil || !*third.OK || third.Reported.Session.SessionID != first.Reported.Session.SessionID ||
		!strings.HasPrefix(third.Output.Text, "Turn 2: ") {
		t.Fatalf("recovery: %+v %v", third, err)
	}
}

func TestReferenceSideEffectProbe(t *testing.T) {
	home := referenceDir(t)
	effects := filepath.Join(referenceDir(t), "effects 'dir'")
	if err := os.Mkdir(effects, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtures, err := (reference{}).VerifyFixtures(t.Context(), cepp.VerifyFixturesParams{SyntheticHome: home, SideEffectDir: effects})
	if err != nil || len(fixtures.SideEffectProbes) != 1 {
		t.Fatalf("side-effect fixtures: %+v, %v", fixtures, err)
	}
	probe := fixtures.SideEffectProbes[0]
	path := filepath.Join(home, probe.Path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(probe.Content), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), path)
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", probe.Content)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("execute fixture: %v\n%s", err, out)
	}
	if data, err := os.ReadFile(filepath.Join(effects, "reference-probe-ran")); err != nil || string(data) != "executed\n" {
		t.Fatalf("side-effect marker: %q, %v", data, err)
	}
}

func referenceDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	if err := isolation.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func referenceRequest(t *testing.T, cfg json.RawMessage) cepp.ExecuteRunParams {
	t.Helper()
	return cepp.ExecuteRunParams{Config: cfg, StepID: "reference-step", Prompt: "hello",
		Auth: cepp.AuthSelector{Mode: cepp.AuthNone}, Workspace: referenceDir(t),
		Dirs:   cepp.ExecutionDirs{InstanceConfigDir: referenceDir(t), SessionDataDir: referenceDir(t), StepArtifactDir: referenceDir(t)},
		Policy: cepp.Policy{TimeoutMs: 5000}}
}

func TestReferencePolicyEnforcedAtAllBoundaries(t *testing.T) {
	h := plugintest.NewInProcess(reference{})
	p := referenceRequest(t, json.RawMessage("{}"))
	for _, policy := range []cepp.Policy{{Model: "other"}, {Model: "reference", Effort: "high"}} {
		p.Policy = policy
		ready, err := h.CheckReadiness(t.Context(), cepp.CheckReadinessParams{Config: p.Config, Auth: p.Auth, Policy: policy})
		if err != nil || ready.OK {
			t.Fatalf("readiness = %+v, %v", ready, err)
		}
		checked, err := h.Preflight(t.Context(), cepp.PreflightParams{Config: p.Config, Auth: p.Auth, Policy: policy})
		if err != nil || checked.Error == nil || checked.Error.FailureKind != cepp.FailurePolicyUnsupported {
			t.Fatalf("preflight = %+v, %v", checked, err)
		}
		result, err := h.Execute(t.Context(), p, nil)
		if err != nil || result.FailureKind != cepp.FailurePolicyUnsupported {
			t.Fatalf("execute = %+v, %v", result, err)
		}
	}
}
