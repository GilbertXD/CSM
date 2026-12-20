package process_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/plugin"
	"github.com/GilbertXD/CSM/sdk/go/process"
	"golang.org/x/sys/windows"
)

const helperArg = "-test.run=^TestWindowsJobHelper$"

// Use the test executable for both the plugin and its worker, without a shell.
func TestWindowsJobHelper(t *testing.T) {
	role := os.Getenv("CSM_JOB_TEST_ROLE")
	if role == "" {
		return
	}
	dir := os.Getenv("CSM_JOB_TEST_DIR")
	if role != "detached" {
		f, ok := plugin.InheritedLockFD()
		if !ok {
			t.Fatal("execution lock did not survive launch")
		}
		expected, err := os.Stat(filepath.Join(dir, "exec.lock"))
		if err != nil {
			t.Fatal(err)
		}
		opened, err := f.Stat()
		f.Close()
		if err != nil || !os.SameFile(expected, opened) {
			t.Fatal("execution lock points to a different file")
		}
	}
	switch role {
	case "nested":
		_, err := plugin.RunCLI(t.Context(), plugin.RunCLIOptions{
			Path: os.Args[0], Args: []string{helperArg},
			Env: append(os.Environ(), "CSM_JOB_TEST_ROLE=worker"),
		})
		t.Fatalf("job did not terminate the nested CLI: %v", err)
	case "leader":
		child := exec.Command(os.Args[0], helperArg)
		child.Env = append(os.Environ(), "CSM_JOB_TEST_ROLE=detached")
		child.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		_ = child.Process.Release()
	case "detached", "worker":
		if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(45 * time.Second)
	default:
		t.Fatal("unknown job helper")
	}
}

func TestWindowsJobLifetime(t *testing.T) {
	for _, mode := range []string{"kill", "close", "leader-exited"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			lock, err := os.OpenFile(filepath.Join(dir, "exec.lock"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			role := "nested"
			if mode == "leader-exited" {
				role = "leader"
			}
			cmd := exec.Command(os.Args[0], helperArg)
			cmd.Env = append(os.Environ(), "CSM_JOB_TEST_ROLE="+role, "CSM_JOB_TEST_DIR="+dir)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			group, err := process.Start(cmd, lock, true)
			lock.Close()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if group != nil {
					group.Close()
				}
				if cmd.ProcessState == nil {
					_ = cmd.Wait()
				}
			}()
			if role == "leader" {
				if err := cmd.Wait(); err != nil {
					t.Fatal(err)
				}
			}
			var pid int
			for deadline := time.Now().Add(15 * time.Second); pid == 0; {
				if time.Now().After(deadline) {
					t.Fatal("grandchild did not start")
				}
				time.Sleep(10 * time.Millisecond)
				data, _ := os.ReadFile(filepath.Join(dir, "pid"))
				pid, _ = strconv.Atoi(string(data))
			}
			worker, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
			if err != nil {
				t.Fatal(err)
			}
			defer windows.CloseHandle(worker)
			if group.Drained() {
				t.Fatal("job missing a live grandchild")
			}
			if mode == "close" {
				err = group.Close()
				if !errors.Is(group.Kill(), os.ErrClosed) || !errors.Is(group.Close(), os.ErrClosed) {
					t.Fatal("closed job handle can be reused")
				}
				group = nil
			} else {
				err = group.Kill()
				if err == nil && !group.Drained() {
					t.Fatal("job did not drain")
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if code, err := windows.WaitForSingleObject(worker, 5000); err != nil || code != windows.WAIT_OBJECT_0 {
				t.Fatalf("worker %d survived %s: code=%d error=%v", pid, mode, code, err)
			}
			if cmd.ProcessState == nil && cmd.Wait() == nil && mode != "close" {
				t.Fatal("plugin unexpectedly completed")
			}
		})
	}
}

func TestWindowsJobRejectedLaunch(t *testing.T) {
	cmd := exec.Command(os.Args[0], helperArg)
	reject := errors.New("binding changed")
	group, err := process.StartWith(cmd, nil, true, func() error { return reject })
	if group != nil || err != reject || cmd.Process != nil {
		t.Fatalf("rejection started a process: %v %v", group, err)
	}
}
func TestWindowsLockRequiresInheritance(t *testing.T) {
	lock, err := os.CreateTemp(t.TempDir(), "exec-lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	cmd := exec.Command(os.Args[0], helperArg)
	cmd.SysProcAttr = &syscall.SysProcAttr{NoInheritHandles: true}
	if _, err := process.Start(cmd, lock, true); err == nil || cmd.Process != nil {
		t.Fatal("child without execution lock was allowed to start")
	}
}
