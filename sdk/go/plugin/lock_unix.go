//go:build unix

package plugin

import (
	"os"
	"strconv"
	"syscall"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

// InheritedLockFD returns a caller-owned duplicate of the inherited execution
// lock. Closing the duplicate leaves the original descriptor open. Pass the
// duplicate as ExtraFiles[0] to forward the lock as child FD 3.
func InheritedLockFD() (*os.File, bool) {
	fd := cepp.ExecLockFD
	if raw := os.Getenv(cepp.ExecLockEnv); raw != "" {
		var err error
		fd, err = strconv.Atoi(raw)
		if err != nil || fd < 3 {
			return nil, false
		}
	}
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil || stat.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return nil, false
	}
	dup, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_DUPFD_CLOEXEC, 0)
	if errno != 0 {
		return nil, false
	}
	return os.NewFile(dup, "cepp-execution-lock"), true
}
