package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/plugintest"
)

func TestReferencePlugin(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "refplugin")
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
			ready := referenceRequest(t, cfg)
			ready.Auth = cepp.AuthSelector{Mode: cepp.AuthEnvVar, EnvVar: "REFPLUGIN_TOKEN"}
			ready.Prompt = "reference: echo auth"
			ready.LaunchEnv = map[string]string{"REFPLUGIN_TOKEN": secret}
			slow := referenceRequest(t, cfg)
			slow.Prompt = "reference: wait"
			plugintest.CheckBasics(t, tc.h, plugintest.BasicCheckConfig{Run: ready, CancelableRun: slow, Secret: secret})
		})
	}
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

func referenceDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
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
