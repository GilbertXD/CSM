//go:build unix

package registry

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestProbeBinaryVersionKillsProcessGroupOnTimeout(t *testing.T) {
	// A second pipe tracks the child independently of the probe's stdout.
	fifo := filepath.Join(t.TempDir(), "child-fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(fifo, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	path := probeScript(t, `
(
	exec 3>"$1"
	printf 'ready\n' >&3
	exec /bin/sleep 5
) &
printf 'tool 1.2.3\n'
`)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	report := ProbeBinaryVersion(ctx, path, []string{fifo}, extractToolVersion)
	if report.ProbeOK || report.Status != CompatibilityProbeFailed || !strings.Contains(report.ProbeError, "timed out") {
		t.Fatalf("unexpected timeout report: %+v", report)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("probe did not honor the tighter context deadline")
	}
	var marker [16]byte
	n, err := syscall.Read(fd, marker[:])
	if err != nil || string(marker[:max(n, 0)]) != "ready\n" {
		t.Fatalf("child did not open the test pipe: %q (%v)", marker[:max(n, 0)], err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		n, err := syscall.Read(fd, marker[:])
		if n == 0 && err == nil {
			break
		}
		if !errors.Is(err, syscall.EAGAIN) {
			t.Fatalf("unexpected test pipe read: %d bytes (%v)", n, err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the probe child still holds the test pipe open")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
