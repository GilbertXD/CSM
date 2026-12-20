//go:build unix

package verifier

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

func assertChildGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("child %d survived process-group cleanup: %v", pid, err)
	}
}
