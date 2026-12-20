//go:build unix

package cli

import (
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// Walk directory descriptors one level at a time. An adapter must not be
// able to make a private workspace export a symlink, hard link, pipe or device.
func openDeliverable(root *os.File, name string) (*os.File, error) {
	if !validDeliverable(name) {
		return nil, errors.New("invalid relative file name")
	}
	parent := root
	defer func() {
		if parent != root {
			parent.Close()
		}
	}()
	for part, rest, more := strings.Cut(name, "/"); ; part, rest, more = strings.Cut(rest, "/") {
		if strings.HasPrefix(part, ".") {
			return nil, errors.New("hidden paths cannot be exported")
		}
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
		if more {
			flags |= unix.O_DIRECTORY
		} else {
			var info unix.Stat_t
			if err := unix.Fstatat(int(parent.Fd()), part, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil || info.Mode&unix.S_IFMT != unix.S_IFREG || info.Nlink != 1 {
				return nil, errors.New("export requires a regular file with one link")
			}
		}
		fd, err := unix.Openat(int(parent.Fd()), part, flags, 0)
		if err != nil {
			return nil, err
		}
		child := os.NewFile(uintptr(fd), part)
		if !more {
			var info unix.Stat_t
			if err := unix.Fstat(fd, &info); err != nil || info.Mode&unix.S_IFMT != unix.S_IFREG || info.Nlink != 1 {
				child.Close()
				return nil, errors.New("source changed while opening file")
			}
			return child, nil
		}
		if parent != root {
			parent.Close()
		}
		parent = child
	}
}
