//go:build unix

package hostfs

import (
	"os"
	"syscall"
)

const (
	Shared    = syscall.LOCK_SH
	Exclusive = syscall.LOCK_EX
	Nonblock  = syscall.LOCK_NB
	Unlock    = syscall.LOCK_UN
)

func Lock(file *os.File, mode int) error {
	for {
		err := syscall.Flock(int(file.Fd()), mode)
		if err != syscall.EINTR {
			return err
		}
	}
}

func LockDirectory(path string, mode int) (*os.File, error) {
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	if err := Lock(dir, mode); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func LockRoot(root *os.Root, mode int) (*os.File, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	if err := Lock(dir, mode); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}
