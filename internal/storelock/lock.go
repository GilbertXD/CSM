// Package storelock serializes access to private plugin and resource stores.
package storelock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

// Acquire returns a held shared or exclusive lock. Close the file to release
// it. Read-only callers may decline to create a lock in an empty store.
func Acquire(ctx context.Context, root *os.Root, name string, mode int, create bool) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := filepath.Join(root.Name(), name)
	if info, err := root.Lstat(name); err == nil {
		if !hostfs.PrivateFile(path, info) {
			return nil, fmt.Errorf("%s must be a private single-link 0600 file", name)
		}
	} else if !create || !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	flags := os.O_RDONLY
	if create {
		flags = os.O_RDWR | os.O_CREATE
	}
	f, err := hostfs.OpenAt(root, name, flags, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !hostfs.PrivateFile(path, info) || !hostfs.SingleFile(f, info) {
		f.Close()
		return nil, fmt.Errorf("%s must be a private single-link 0600 file", name)
	}
	for {
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, err
		}
		err = hostfs.Lock(f, mode|hostfs.Nonblock)
		switch {
		case err == nil:
			current, err := root.Lstat(name)
			if err != nil || !hostfs.PrivateFile(path, current) || !hostfs.SingleFile(f, current) || !os.SameFile(info, current) {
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
