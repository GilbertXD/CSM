package executor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/process"
	"golang.org/x/sys/windows"
)

// TerminateProcessGroup uses the job handle, independent of PID reuse.
func TerminateProcessGroup(group *process.Group) error { return group.Kill() }

// CreateStepProcessLock opens an exclusive new file with write access. Windows
// sharing restrictions apply until the last inherited handle closes, unlike a
// byte-range lock which is owned by the original process.
func CreateStepProcessLock(path string) (*os.File, error) {
	return hostfs.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
}

// ProbeStepProcessLock refuses a second writer while the probe runs. If an
// inherited write handle still exists, Windows rejects this open instead.
func ProbeStepProcessLock(stepArtifactDir string) (bool, error) {
	dir, err := os.Lstat(stepArtifactDir)
	if err != nil {
		return false, err
	}
	if !hostfs.PrivateDir(stepArtifactDir, dir) {
		return false, fmt.Errorf("invalid private step directory %q", stepArtifactDir)
	}
	path := filepath.Join(stepArtifactDir, "exec.lock")
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return true, nil
	}
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		if _, e := os.Lstat(filepath.Join(stepArtifactDir, "process.json")); !errors.Is(e, os.ErrNotExist) {
			return false, errors.New("exec.lock is missing for a step with recorded process metadata")
		}
		return false, nil
	}
	if err != nil {
		return false, &os.PathError{Op: "probe execution lock", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(h), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !hostfs.SingleFile(file, info) || !hostfs.PrivateFile(path, info) {
		return false, errors.New("exec.lock must be a private regular file")
	}
	return false, nil
}
