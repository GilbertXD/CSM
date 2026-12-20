//go:build unix

// Package hostfs implements filesystem checks shared by Core and executor adapters.
package hostfs

import (
	"os"
	"strings"
	"syscall"
)

func ValidComponent(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

func PrivateDir(_ string, info os.FileInfo) bool {
	return info.Mode() == os.ModeDir|0700
}

func SafeDir(_ string, info os.FileInfo) bool {
	return info.IsDir() && info.Mode().Perm()&022 == 0
}

func PrivateFile(_ string, info os.FileInfo) bool {
	return info.Mode() == 0600
}

// SingleFile reports whether the opened file is regular with exactly one link.
// info must describe file, or the same entry observed immediately before open.
func SingleFile(_ *os.File, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return info.Mode().IsRegular() && ok && stat.Nlink == 1
}

func SingleAt(_ *os.Root, _ string, info os.FileInfo) bool {
	return SingleFile(nil, info)
}

func Executable(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0
}

func PrivateExecutable(_ string, info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode()&0100 != 0 && info.Mode()&022 == 0
}

func OpenFile(path string, flags int, mode os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, mode)
}

func OpenAt(root *os.Root, name string, flags int, mode os.FileMode) (*os.File, error) {
	return root.OpenFile(name, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, mode)
}

func SyncDir(dir *os.File) error { return dir.Sync() }

func Mkdir(path string, mode os.FileMode) error { return os.Mkdir(path, mode) }

func MkdirAll(path string, mode os.FileMode) error { return os.MkdirAll(path, mode) }

func MkdirTemp(dir, pattern string) (string, error) { return os.MkdirTemp(dir, pattern) }

// OpenScanFile opens one session entry for the scanner's before/after checks.
func OpenScanFile(root *os.Root, name string) (*os.File, error) {
	if !ValidComponent(name) {
		return nil, os.ErrInvalid
	}
	return OpenAt(root, name, os.O_RDONLY, 0)
}
