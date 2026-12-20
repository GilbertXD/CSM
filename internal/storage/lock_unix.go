//go:build unix

package storage

import "os"

func newRunLockFile(dir string) (*os.File, error) {
	return os.CreateTemp(dir, "."+lockFile+"-*")
}
