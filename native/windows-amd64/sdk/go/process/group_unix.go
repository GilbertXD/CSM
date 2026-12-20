//go:build unix

package process

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

// Group refers to a child or to its dedicated process group.
type Group struct {
	child    *os.Process
	separate bool
}

func forwardLock(cmd *exec.Cmd, lock *os.File) (uintptr, func(), error) {
	cmd.ExtraFiles = []*os.File{lock}
	return cepp.ExecLockFD, func() {}, nil
}

func start(cmd *exec.Cmd, separate bool, launch func() error) (*Group, error) {
	if separate {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if err := launch(); err != nil {
		return nil, err
	}
	return &Group{child: cmd.Process, separate: separate}, nil
}

// PID returns the group leader's process ID.
func (g *Group) PID() int { return g.child.Pid }

func (g *Group) signal(sig syscall.Signal) error {
	if !g.separate {
		return g.child.Signal(sig)
	}
	if g.child.Pid <= 1 {
		return syscall.EINVAL
	}
	for {
		err := syscall.Kill(-g.child.Pid, sig)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// Interrupt requests cancellation.
func (g *Group) Interrupt() error { return g.signal(syscall.SIGINT) }

// Kill forces termination of the managed group.
func (g *Group) Kill() error { return g.signal(syscall.SIGKILL) }

// Drained checks for surviving group members after the leader exits.
func (g *Group) Drained() bool {
	return !g.separate || errors.Is(g.signal(0), syscall.ESRCH)
}

// Close releases resources owned by the parent.
func (g *Group) Close() error { return nil }
