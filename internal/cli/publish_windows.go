package cli

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"golang.org/x/sys/windows"
)

// Child names are resolved relative to the already-open directory. Refuse
// device names, alternate streams and Win32 trailing-space/dot aliases.
func exportComponent(name string) bool {
	return filepath.IsLocal(name) && !strings.ContainsAny(name, "/\\:") &&
		!strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
}

func openExportChild(parent windows.Handle, name string, access, kind uint32) (windows.Handle, error) {
	if !exportComponent(name) {
		return 0, os.ErrInvalid
	}
	n, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	attr := windows.OBJECT_ATTRIBUTES{RootDirectory: parent, ObjectName: n, Attributes: windows.OBJ_DONT_REPARSE | windows.OBJ_CASE_INSENSITIVE}
	attr.Length = uint32(unsafe.Sizeof(attr))
	var h windows.Handle
	err = windows.NtCreateFile(&h, access|windows.SYNCHRONIZE|windows.FILE_READ_ATTRIBUTES, &attr, &windows.IO_STATUS_BLOCK{}, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		kind|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
	if err != nil {
		return 0, err
	}
	var meta windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &meta); err != nil || meta.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(h)
		return 0, errors.New("export requires a path without reparse points")
	}
	return h, nil
}

func openDeliverable(root *os.File, name string) (*os.File, error) {
	if !validDeliverable(name) {
		return nil, os.ErrInvalid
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
		kind := uint32(windows.FILE_NON_DIRECTORY_FILE)
		if more {
			kind = windows.FILE_DIRECTORY_FILE
		}
		h, err := openExportChild(windows.Handle(parent.Fd()), part, windows.GENERIC_READ, kind)
		runtime.KeepAlive(parent)
		if err != nil {
			return nil, err
		}
		child := os.NewFile(uintptr(h), part)
		if !more {
			info, err := child.Stat()
			if err != nil || !hostfs.SingleFile(child, info) {
				child.Close()
				return nil, errors.New("export requires a regular file with one link")
			}
			return child, nil
		}
		if parent != root {
			parent.Close()
		}
		parent = child
	}
}

// FILE_RENAME_INFORMATION with ReplaceIfExists=FALSE gives atomic
// no-replace publication, even if a target appears after the preview.
func publishDirectory(parent int, staged, target string) error {
	if !exportComponent(target) {
		return os.ErrInvalid
	}
	root := windows.Handle(parent)
	h, err := openExportChild(root, staged, windows.DELETE, windows.FILE_DIRECTORY_FILE)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var rename struct {
		ReplaceIfExists byte
		Root            windows.Handle
		Length          uint32
		Name            [256]uint16
	}
	name, err := windows.UTF16FromString(target)
	if err != nil || len(name) > len(rename.Name) {
		return os.ErrInvalid
	}
	rename.Root = root
	rename.Length = uint32(2 * (len(name) - 1))
	copy(rename.Name[:], name)
	return windows.NtSetInformationFile(h, &windows.IO_STATUS_BLOCK{}, (*byte)(unsafe.Pointer(&rename)),
		uint32(unsafe.Sizeof(rename)), windows.FileRenameInformation)
}
