//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package executor

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// terminateProcessGroup is lifecycle cleanup, not an OS security sandbox.
func terminateProcessGroup(pgid int) error {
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
