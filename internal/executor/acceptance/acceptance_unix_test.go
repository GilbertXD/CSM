//go:build unix

package acceptance

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

func TestPersonalConfigSpecialEntries(t *testing.T) {
	for _, kind := range []string{"fifo", "socket"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "socket" {
				t.Setenv("TMPDIR", shortAcceptanceTempDir(t))
			}
			for _, leak := range []bool{false, true} {
				reg := acceptanceFixture(t, func(home string, req executor.ExecuteRequest) error {
					if req.StepID != "personal-config" {
						return nil
					}
					name := "ipc"
					if leak {
						token, err := os.ReadFile(filepath.Join(home, ".fixture", "personal"))
						if err != nil {
							return err
						}
						name = string(token)
					}
					createAcceptanceIPC(t, filepath.Join(req.Dirs.SessionDataDir, name), kind)
					return nil
				})
				gate := Run(t.Context(), Request{Registration: reg, ControlledOffline: true}).Gates[1]
				if leak {
					if gate.Status != registry.GateFailed || !strings.Contains(evidenceDetail(gate, "probe_output_error"), "canary appeared") {
						t.Fatalf("missed canary in special-file name: %+v", gate)
					}
				} else if gate.Status != registry.GatePassed || evidenceDetail(gate, "session_scan") != "files=0 bytes=0 symlinks=0 special_entries=1" ||
					!strings.Contains(strings.Join(gate.Limitations, " "), "inspected by path only") {
					t.Fatalf("special-file scan coverage: %+v", gate)
				}
			}
		})
	}
}

// Root can read mode-0000 entries. Run the same gate assertions with ordinary
// filesystem permissions in a child process when the test runner is root.
func runPermissionTestAsNonRoot(t *testing.T) {
	t.Helper()
	const unprivilegedID = 65534
	base, err := os.MkdirTemp("/tmp", "csm-permission-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(base); err != nil {
			t.Error(err)
		}
	})
	// The test binary and its parent Go build directories may be private to root.
	if err := os.Chmod(base, 0o711); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(base, "scratch")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(scratch, unprivilegedID, unprivilegedID); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(base, "permission.test")
	if err := os.WriteFile(child, binary, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), child, "-test.v", "-test.run="+t.Name())
	cmd.Dir, cmd.Env = scratch, []string{"HOME=" + scratch, "TMPDIR=" + scratch}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: unprivilegedID, Gid: unprivilegedID}}
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "=== RUN   "+t.Name()+"\n") {
		t.Fatalf("run permission test as uid %d: %v\n%s", unprivilegedID, err, output)
	}
}

func TestLiveIntegritySpecialEntries(t *testing.T) {
	for _, kind := range []string{"fifo", "socket"} {
		t.Run(kind, func(t *testing.T) {
			for _, change := range []string{"unchanged", "permissions", "replacement", "deletion"} {
				t.Run(change, func(t *testing.T) {
					var path string
					reg := acceptanceFixture(t, func(_ string, req executor.ExecuteRequest) error {
						if req.StepID != "live-auth" {
							return nil
						}
						switch change {
						case "permissions":
							info, err := os.Lstat(path)
							if err != nil {
								return err
							}
							return os.Chmod(path, info.Mode().Perm()^0o100)
						case "replacement":
							if err := os.Remove(path); err != nil {
								return err
							}
							return os.WriteFile(path, nil, 0o600)
						case "deletion":
							return os.Remove(path)
						}
						return nil
					})
					if kind == "socket" {
						t.Setenv("HOME", shortAcceptanceTempDir(t))
					}
					dir := filepath.Join(os.Getenv("HOME"), ".fixture")
					if err := os.Mkdir(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					path = filepath.Join(dir, kind)
					createAcceptanceIPC(t, filepath.Join(dir, "fifo"), "fifo")
					wantSpecial := 1
					if kind == "socket" {
						createAcceptanceIPC(t, path, kind)
						wantSpecial++
					}
					if change == "unchanged" {
						file, err := os.Create(filepath.Join(dir, "large-session"))
						if err != nil {
							t.Fatal(err)
						}
						if err := errors.Join(file.Truncate(65<<20), file.Close()); err != nil {
							t.Fatal(err)
						}
						for i := range 1_050 {
							if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("entry-%04d", i)), []byte("fixture"), 0o600); err != nil {
								t.Fatal(err)
							}
						}
					}
					gate := Run(t.Context(), Request{Registration: reg, Mode: registry.VerificationLive,
						Auth: registry.AuthSelector{Mode: registry.AuthNativeAmbient}}).Gates[2]
					limitations := strings.Join(gate.Limitations, " ")
					if change == "unchanged" {
						wantCoverage := fmt.Sprintf("content_hashed=1050, metadata_fingerprinted=1, special_metadata_fingerprinted=%d", wantSpecial)
						if gate.Status != registry.GatePassed || !strings.Contains(gate.VerifiedScope, wantCoverage) ||
							!strings.Contains(limitations, "fingerprinted by POSIX metadata only") || !strings.Contains(limitations, "Live IPC traffic") {
							t.Fatalf("missing special-file coverage: %+v", gate)
						}
					} else if gate.Status != registry.GateFailed || !slices.Contains(gate.Checks, registry.GateCheck{Name: protectedIntegrity, Status: registry.GateFailed}) ||
						!strings.Contains(evidenceDetail(gate, "snapshot_diff"), path) || !strings.Contains(limitations, "cannot determine whether") {
						t.Fatalf("special-file change did not fail G3: %+v", gate)
					}
				})
			}
		})
	}
}

func shortAcceptanceTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "csm-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func createAcceptanceIPC(t *testing.T, path, kind string) {
	t.Helper()
	if kind == "fifo" {
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	t.Cleanup(func() { listener.Close() })
}

const deniedMessage = "permission denied"

func denyFileRead(_ *testing.T, path string) error { return os.Chmod(path, 0) }

func relaunchPermissionTest(t *testing.T) bool {
	if os.Geteuid() != 0 {
		return false
	}
	runPermissionTestAsNonRoot(t)
	return true
}

func scanWriteDenied(error) bool { return false }
