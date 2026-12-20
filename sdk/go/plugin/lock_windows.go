package plugin

import (
	"os"
	"strconv"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"golang.org/x/sys/windows"
)

// InheritedLockFD returns a non-inheritable, caller-owned duplicate of the
// execution lock handle. process.Start forwards a fresh inheritable handle to
// the selected child only. Closing this duplicate leaves the original intact.
func InheritedLockFD() (*os.File, bool) {
	raw, err := strconv.ParseUint(os.Getenv(cepp.ExecLockEnv), 10, strconv.IntSize)
	if err != nil || raw == 0 || windows.Handle(raw) == windows.InvalidHandle {
		return nil, false
	}
	handle := windows.Handle(raw)
	kind, err := windows.GetFileType(handle)
	if err != nil || kind != windows.FILE_TYPE_DISK {
		return nil, false
	}
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(handle, &info) != nil || info.NumberOfLinks != 1 ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return nil, false
	}
	self := windows.CurrentProcess()
	var dup windows.Handle
	if windows.DuplicateHandle(self, handle, self, &dup, 0, false, windows.DUPLICATE_SAME_ACCESS) != nil {
		return nil, false
	}
	return os.NewFile(uintptr(dup), "cepp-execution-lock"), true
}
