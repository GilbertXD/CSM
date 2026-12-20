//go:build unix

package plugin_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/plugin"
)

func TestLockPluginHelper(t *testing.T) {
	mode := os.Getenv("SDK_LOCK_HELPER")
	if mode == "" {
		return
	}
	lock, ok := plugin.InheritedLockFD()
	if !ok {
		t.Fatal("missing inherited execution lock")
	}
	_ = lock.Close() // The runner must still be able to forward the original FD.
	_, err := plugin.RunCLI(t.Context(), plugin.RunCLIOptions{
		Path: "/bin/sh", Args: []string{"-c", `printf '%s\n' "$$" > "$1"; exec /bin/sleep 30`, "sh", os.Getenv("SDK_CHILD_PID")},
		SeparateProcessGroup: mode == "separate",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRunCLIHostGroupKillAndInheritedLock(t *testing.T) {
	for _, mode := range []string{"same", "separate"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "exec.lock")
			lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(dir, "pid")
			cmd := exec.Command(os.Args[0], "-test.run=^TestLockPluginHelper$")
			cmd.Env = append(os.Environ(), "SDK_LOCK_HELPER="+mode, "SDK_CHILD_PID="+marker, cepp.ExecLockEnv+"=3")
			cmd.ExtraFiles = []*os.File{lock}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				if cmd.ProcessState == nil {
					_ = cmd.Wait()
				}
			}()
			_ = lock.Close()
			var child int
			eventually(t, func() bool {
				raw, _ := os.ReadFile(marker)
				child, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
				return child > 1
			})
			if mode == "separate" {
				defer syscall.Kill(-child, syscall.SIGKILL)
			}
			if !locked(t, path) {
				t.Fatal("running plugin should hold its execution lock")
			}
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil {
				t.Fatal("plugin survived group kill")
			}
			if mode == "separate" {
				if err := syscall.Kill(child, 0); err != nil || !locked(t, path) {
					t.Fatalf("surviving child did not retain the lock: %v", err)
				}
				if err := syscall.Kill(-child, syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
			}
			eventually(t, func() bool { return !locked(t, path) })
		})
	}
}

func locked(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
	return err != nil
}

func eventually(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("condition did not become true")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
