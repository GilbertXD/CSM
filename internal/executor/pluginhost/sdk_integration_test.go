package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/executor/contracttest"
	"github.com/GilbertXD/CSM/internal/storage"
)

func TestSDKReferenceHostAcceptanceAndRecovery(t *testing.T) {
	source := t.TempDir()
	must(t, os.Chmod(source, 0o700))
	binary := filepath.Join(source, "bin", "refplugin")
	must(t, os.Mkdir(filepath.Dir(binary), 0o700))
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./examples/refplugin")
	build.Dir = "../../../sdk/go"
	build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build SDK plugin: %v\n%s", err, out)
	}
	manifest := exec.CommandContext(t.Context(), binary, "--write-manifest", filepath.Join(source, "plugin.json"))
	if out, err := manifest.CombinedOutput(); err != nil {
		t.Fatalf("write SDK plugin manifest: %v\n%s", err, out)
	}
	host := newTestStore(t)
	record, err := host.Install(t.Context(), source)
	must(t, err)
	reg := host.Registration(record)
	t.Run("controlled offline acceptance", func(t *testing.T) {
		const envName = "REFPLUGIN_TOKEN"
		t.Setenv(envName, "controlled-sdk-credential-fixture")
		contracttest.RunEnvironment(t, acceptance.Request{Registration: reg, Workspace: t.TempDir(), RedactionEnv: envName})
	})
	t.Run("force kill and storage recovery", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			separate bool
		}{{"same group", false}, {"separate group", true}} {
			t.Run(tc.name, func(t *testing.T) {
				const runID = "sdk-lock"
				req := fixtureRequest(t)
				stateDir := t.TempDir()
				store, err := storage.New(stateDir, "csm-m01.4-v1")
				must(t, err)
				run, err := store.CreateRun(runID)
				must(t, err)
				defer run.Close()
				req.StepID = "step-001-" + reg.Name
				stepDir := filepath.Join(stateDir, runID, "artifacts", req.StepID)
				must(t, os.MkdirAll(stepDir, 0o700))
				req.Dirs.StepArtifactDir = stepDir
				req.Policy.Timeout = 15 * time.Second
				target := filepath.Join(t.TempDir(), "target")
				must(t, os.WriteFile(target, []byte(`#!/bin/sh
printf '%s\n' "$$" > sdk-child.pid
exec /bin/sleep 30
`), 0o700))
				raw, err := json.Marshal(map[string]any{"binary": target, "separate_process_group": tc.separate})
				must(t, err)
				ex := buildExecutor(t, reg, raw)
				finished := make(chan error, 1)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go func() {
					_, err := ex.Execute(ctx, req)
					finished <- err
				}()
				var pid int
				wait, stop := context.WithTimeout(t.Context(), 8*time.Second)
				defer stop()
				must(t, waitFor(wait, func() bool {
					data, _ := os.ReadFile(filepath.Join(req.Workspace, "sdk-child.pid"))
					pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
					return pid > 1
				}))
				if tc.separate {
					defer syscall.Kill(-pid, syscall.SIGKILL)
				}
				var process struct {
					PGID int `json:"pgid"`
				}
				must(t, waitFor(wait, func() bool {
					data, _ := os.ReadFile(filepath.Join(stepDir, "process.json"))
					return json.Unmarshal(data, &process) == nil && process.PGID > 1
				}))
				must(t, syscall.Kill(-process.PGID, syscall.SIGKILL))
				select {
				case err := <-finished:
					if err == nil {
						t.Fatal("killed SDK plugin returned success")
					}
				case <-wait.Done():
					t.Fatal("Host did not return after killing its plugin group")
				}
				if tc.separate {
					must(t, syscall.Kill(pid, 0))
					held, err := executor.ProbeStepProcessLock(stepDir)
					must(t, err)
					err = store.RequireNoResidualProcesses(runID)
					var recovery *storage.RecoveryError
					if !held || !errors.As(err, &recovery) || recovery.Code != "residual_process_running" {
						t.Fatalf("recovery failed to detect surviving child: held=%t err=%v", held, err)
					}
					must(t, syscall.Kill(-pid, syscall.SIGKILL))
				}
				must(t, waitFor(wait, func() bool {
					held, err := executor.ProbeStepProcessLock(stepDir)
					return err == nil && !held
				}))
				must(t, store.RequireNoResidualProcesses(runID))
			})
		}
	})
}
