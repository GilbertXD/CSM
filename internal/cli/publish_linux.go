package cli

import "golang.org/x/sys/unix"

func publishDirectory(parent int, staged, target string) error {
	return unix.Renameat2(parent, staged, parent, target, unix.RENAME_NOREPLACE)
}
