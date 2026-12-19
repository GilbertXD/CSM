// Package storelock serializes access to private plugin and resource stores.
package storelock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"time"
)

// Acquire returns a held shared or exclusive lock. Close the file to release
// it. Read-only callers may decline to create a lock in an empty store.
func Acquire(ctx context.Context, root *os.Root, name string, mode int, create bool) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if info, err := root.Lstat(name); err == nil {
		if !private(info) {
			return nil, fmt.Errorf("%s must be a private single-link 0600 file", name)
		}
	} else if !create || !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	flags := os.O_RDONLY
	if create {
		flags = os.O_RDWR | os.O_CREATE
	}
	f, err := root.OpenFile(name, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !private(info) {
		f.Close()
		return nil, fmt.Errorf("%s must be a private single-link 0600 file", name)
	}
	for {
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, err
		}
		err = syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		switch {
		case err == nil:
			current, err := root.Lstat(name)
			if err != nil || !private(current) || !os.SameFile(info, current) {
				f.Close()
				return nil, fmt.Errorf("%s changed while waiting for the lock", name)
			}
			return f, nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Millisecond):
			}
		default:
			f.Close()
			return nil, err
		}
	}
}

func private(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return info.Mode() == 0600 && ok && stat.Nlink == 1
}
