//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package executor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// ConfigureProcessGroup gives the child a process group for lifecycle cleanup.
func ConfigureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// TerminateProcessGroup is lifecycle cleanup, not an OS security sandbox.
func TerminateProcessGroup(pgid int) error {
	err := syscall.Kill(-pgid, syscall.SIGINT)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	time.Sleep(100 * time.Millisecond)
	killErr := syscall.Kill(-pgid, syscall.SIGKILL)
	if errors.Is(killErr, syscall.ESRCH) {
		killErr = nil
	}
	return errors.Join(err, killErr)
}

// CreateStepProcessLock reserves a new lock that a child can inherit.
func CreateStepProcessLock(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := flockStep(file); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// ProbeStepProcessLock detects an Executor or descendant holding its inherited
// lock, independently of PID reuse. An exited process and a detached descendant
// that closed its descriptors (for example via FD_CLOEXEC and setsid) are
// indistinguishable here. Proving absence requires OS-level containment.
func ProbeStepProcessLock(stepArtifactDir string) (bool, error) {
	info, err := os.Lstat(stepArtifactDir)
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return false, fmt.Errorf("invalid private step directory %q", stepArtifactDir)
	}
	file, err := os.OpenFile(filepath.Join(stepArtifactDir, "exec.lock"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		if _, identityErr := os.Lstat(filepath.Join(stepArtifactDir, "process.json")); !errors.Is(identityErr, os.ErrNotExist) {
			return false, errors.New("exec.lock is missing for a step with recorded process metadata")
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return false, errors.New("exec.lock must be a private regular file")
	}
	err = flockStep(file)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

func flockStep(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
