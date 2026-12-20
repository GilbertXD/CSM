//go:build unix

package verifier

import "path/filepath"

func canonicalExecutable(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}
