package hostfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/windows"
)

const (
	Shared = 1 << iota
	Exclusive
	Nonblock
	Unlock
)

// Lock serializes owners of a dedicated lock file. The first byte can be
// locked beyond EOF. The OS releases the lock if the process exits.
func Lock(file *os.File, mode int) error {
	defer runtime.KeepAlive(file)
	h := windows.Handle(file.Fd())
	var offset windows.Overlapped
	if mode == Unlock {
		return windows.UnlockFileEx(h, 0, 1, 0, &offset)
	}
	var flags uint32
	switch mode &^ Nonblock {
	case Exclusive:
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	case Shared:
	default:
		return syscall.EINVAL
	}
	if mode&Nonblock != 0 {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	err := windows.LockFileEx(h, flags, 0, 1, 0, &offset)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return syscall.EWOULDBLOCK
	}
	return err
}

func LockDirectory(path string, mode int) (*os.File, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return LockRoot(root, mode)
}

// Windows cannot lock a directory handle. Keep a stable sidecar inode
// inside the opened root, including across concurrent staging operations.
func LockRoot(root *os.Root, mode int) (*os.File, error) {
	const name = ".csm-directory.lock"
	f, err := OpenAt(root, name, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!SingleFile(f, info) || !PrivateFile(filepath.Join(root.Name(), name), info)) {
		err = errors.New("unsafe directory lock file")
	}
	if err == nil {
		err = Lock(f, mode)
	}
	if err == nil {
		curr, e := root.Lstat(name)
		if e != nil || !os.SameFile(curr, info) || !SingleFile(f, info) {
			err = errors.New("directory lock changed during acquisition")
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
