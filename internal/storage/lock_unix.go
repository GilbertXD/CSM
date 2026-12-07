//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const lockFile = "run.lock"

type ErrRunLocked struct{ RunID string }

func (err *ErrRunLocked) Error() string {
	return fmt.Sprintf("run %q is locked by another execution", err.RunID)
}

// RunLock owns the open file description holding the exclusive lock.
type RunLock struct{ file *os.File }

func (lock *RunLock) Close() error { return lock.file.Close() }

func createRunLock(dir, runID string) (*RunLock, error) {
	file, err := os.CreateTemp(dir, "."+lockFile+"-*")
	if err != nil {
		return nil, fmt.Errorf("create run lock: %w", err)
	}
	defer os.Remove(file.Name())
	lock, err := acquireRunLock(file, runID)
	if err != nil {
		return nil, err
	}
	// Publish the lock name only after acquiring the lock, so another
	// process cannot acquire it before the process creating the run.
	if err := os.Rename(file.Name(), filepath.Join(dir, lockFile)); err != nil {
		lock.Close()
		return nil, fmt.Errorf("publish run lock: %w", err)
	}
	if err := syncDirectory(dir); err != nil {
		lock.Close()
		return nil, fmt.Errorf("sync run lock directory: %w", err)
	}
	return lock, nil
}

func openRunLock(dir, runID string) (*RunLock, error) {
	file, err := openRegularFile(filepath.Join(dir, lockFile))
	if err != nil {
		return nil, fmt.Errorf("open run lock: %w", err)
	}
	return acquireRunLock(file, runID)
}

func acquireRunLock(file *os.File, runID string) (*RunLock, error) {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return &RunLock{file: file}, nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			file.Close()
			return nil, &ErrRunLocked{RunID: runID}
		default:
			file.Close()
			return nil, fmt.Errorf("acquire run lock: %w", err)
		}
	}
}

func openRegularFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("%q must be a regular file", path)
	}
	return file, nil
}

func readRegularFile(path string) ([]byte, error) {
	file, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}
