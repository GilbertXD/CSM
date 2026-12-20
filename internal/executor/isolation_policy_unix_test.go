//go:build unix

package executor_test

import "os"

func makePublicDirectory(path string) error {
	if err := os.Mkdir(path, 0755); err != nil {
		return err
	}
	return os.Chmod(path, 0755)
}
