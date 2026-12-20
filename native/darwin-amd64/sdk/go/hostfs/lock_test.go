package hostfs

import (
	"errors"
	"syscall"
	"testing"
)

func TestLockContentionAndRelease(t *testing.T) {
	dir := t.TempDir()
	// The parent chosen by a test runner may have a shared ACL.
	dir += "/private"
	if err := Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	first, err := LockDirectory(dir, Shared)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := LockDirectory(dir, Shared|Nonblock)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	blocked, err := LockDirectory(dir, Exclusive|Nonblock)
	if err == nil {
		blocked.Close()
		t.Fatal("shared lock didn't block writer")
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
	if err = second.Close(); err != nil {
		t.Fatal(err)
	}
	writer, err := LockDirectory(dir, Exclusive|Nonblock)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := LockDirectory(dir, Shared|Nonblock); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("reader under exclusive lock: %v", err)
	}
}
