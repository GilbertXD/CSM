//go:build unix

package executor

import (
	"errors"
	"syscall"
	"testing"
)

func TestProcessGroupSignalResults(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []error
		want    error
	}{
		{"gone", []error{syscall.ESRCH}, nil},
		{"exiting", []error{syscall.EPERM, syscall.ESRCH}, nil},
		{"retry", []error{syscall.EINTR, nil, syscall.EINTR, syscall.ESRCH}, nil},
		{"denied", []error{syscall.EPERM, syscall.EPERM}, syscall.EPERM},
		{"force-denied", []error{nil, syscall.EPERM}, syscall.EPERM},
		{"other-failure", []error{syscall.EIO, syscall.ESRCH}, syscall.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantSig := syscall.SIGINT
			kill := func(pid int, sig syscall.Signal) error {
				if pid != -42 || sig != wantSig || len(tc.results) == 0 {
					t.Fatalf("unexpected signal %v to %d", sig, pid)
				}
				result := tc.results[0]
				tc.results = tc.results[1:]
				if result != syscall.EINTR {
					wantSig = syscall.SIGKILL
				}
				return result
			}
			if got := terminateProcessGroup(42, kill, 0); !errors.Is(got, tc.want) || len(tc.results) != 0 {
				t.Fatalf("cleanup error %v, want %v, unconsumed signals %d", got, tc.want, len(tc.results))
			}
		})
	}
	for _, pgid := range []int{-2, 0, 1} {
		if !errors.Is(terminateProcessGroup(pgid, nil, 0), syscall.EINVAL) {
			t.Fatalf("invalid pgid %d accepted", pgid)
		}
	}
}
