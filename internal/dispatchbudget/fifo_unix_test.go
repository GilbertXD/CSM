//go:build unix

package dispatchbudget

import (
	"syscall"
	"testing"
)

func TestLedgerRejectsFIFO(t *testing.T) {
	checkUnsafeLedger(t, "fifo", func(_, target string) error { return syscall.Mkfifo(target, 0600) })
}
