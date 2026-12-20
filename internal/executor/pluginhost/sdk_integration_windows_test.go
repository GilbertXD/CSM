package pluginhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/internal/storage"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"golang.org/x/sys/windows"
)

// Abrupt adapter death must release the nested reference CLI and its
// inherited lock for both values of the Unix process-group setting.
func testForcedKill(t *testing.T, reg registry.Registration) {
	t.Run("force kill and storage recovery", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			separate bool
		}{{"same group", false}, {"separate group", true}} {
			t.Run(tc.name, func(t *testing.T) {
				const runID = "sdk-lock"
				stateDir := t.TempDir()
				store, err := storage.New(stateDir, "csm-m01.4-v1")
				must(t, err)
				run, err := store.CreateRun(runID)
				must(t, err)
				defer run.Close()
				req := fixtureRequest(t)
				req.StepID = "step-001-" + reg.Name
				step := filepath.Join(stateDir, runID, "artifacts", req.StepID)
				must(t, hostfs.MkdirAll(step, 0700))
				req.Dirs.StepArtifactDir = step
				req.Prompt = "reference: wait"
				req.Policy.Timeout = 20 * time.Second
				ready := make(chan struct{}, 1)
				req.OnEvent = func(e executor.Event) {
					if e.Kind == executor.EventProgress && e.Message == "waiting" {
						select {
						case ready <- struct{}{}:
						default:
						}
					}
				}
				raw, err := json.Marshal(map[string]any{"separate_process_group": tc.separate})
				must(t, err)
				ex := buildExecutor(t, reg, raw)
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				finished := make(chan error, 1)
				go func() { _, err := ex.Execute(ctx, req); finished <- err }()
				select {
				case <-ready:
				case err := <-finished:
					t.Fatalf("adapter exited before its native child started: %v", err)
				case <-ctx.Done():
					t.Fatal("reference child did not start")
				}
				waitForLock(t, step, true)
				var record struct {
					PID uint32 `json:"pid"`
				}
				data, err := os.ReadFile(filepath.Join(step, "process.json"))
				must(t, err)
				must(t, json.Unmarshal(data, &record))
				// Check process identity on the same handle used for termination.
				proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, record.PID)
				must(t, err)
				defer windows.CloseHandle(proc)
				name := make([]uint16, 32768)
				n := uint32(len(name))
				must(t, windows.QueryFullProcessImageName(proc, 0, &name[0], &n))
				image, err := os.Stat(windows.UTF16ToString(name[:n]))
				must(t, err)
				want, err := os.Stat(reg.Plugin.EntryPath)
				must(t, err)
				if !os.SameFile(image, want) {
					t.Fatal("recorded PID does not match the test plugin")
				}
				must(t, windows.TerminateProcess(proc, 1))
				select {
				case err := <-finished:
					if err == nil {
						t.Fatal("killed SDK plugin returned success")
					}
				case <-ctx.Done():
					t.Fatal("host did not return after adapter termination")
				}
				waitForLock(t, step, false)
				must(t, store.RequireNoResidualProcesses(runID))
			})
		}
	})
}
