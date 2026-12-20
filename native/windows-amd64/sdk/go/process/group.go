// Package process manages the lifetime of CSM's local subprocesses.
// It provides process cleanup, not a filesystem or network sandbox.
package process

import (
	"os"
	"os/exec"
	"strconv"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

// Start launches cmd with an optional execution lock. The caller closes its
// lock after Start, waits with cmd.Wait, and calls Group.Close after use.
// On Unix, separate creates a process group. On Windows each launch uses a
// kill-on-close Job Object, nested inside the host job when applicable.
func Start(cmd *exec.Cmd, lock *os.File, separate bool) (*Group, error) {
	return StartWith(cmd, lock, separate, cmd.Start)
}

// StartWith is Start with a caller-provided launch function. It must invoke
// cmd.Start exactly once on success and may reject a stale binding beforehand.
func StartWith(cmd *exec.Cmd, lock *os.File, separate bool, launch func() error) (*Group, error) {
	if lock != nil {
		id, closeDup, err := forwardLock(cmd, lock)
		if err != nil {
			return nil, err
		}
		defer closeDup()
		// os/exec keeps the last entry for each key (case-insensitive on Windows).
		cmd.Env = append(cmd.Environ(), cepp.ExecLockEnv+"="+strconv.FormatUint(uint64(id), 10))
	}
	return start(cmd, separate, launch)
}
