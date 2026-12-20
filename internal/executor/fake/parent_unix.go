//go:build unix

package fake

import (
	"os"
	"syscall"
	"time"
)

func watchParent(parentPID int) func() {
	check := func() {
		if os.Getppid() == parentPID {
			return
		}
		// RunProcess makes the worker a group leader. Guard the group kill
		// so manual execution cannot signal a shared process group.
		if group, err := syscall.Getpgid(0); err == nil && group == os.Getpid() {
			_ = syscall.Kill(-group, syscall.SIGKILL)
		}
		os.Exit(exitEnvironment)
	}
	check()
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				check()
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}
