package hostfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ValidComponent accepts a single Win32 filename, excluding stream names,
// devices and spellings that Win32 can silently normalize.
func ValidComponent(name string) bool {
	if name == "" || !utf8.ValidString(name) || strings.ContainsAny(name, `<>:"/\|?*`) ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") ||
		strings.IndexFunc(name, func(r rune) bool { return r < 32 }) >= 0 {
		return false
	}
	// Windows 11 can accept AUX.txt where older versions resolve AUX.
	// Check the device name itself to make the rule version-independent.
	base, _, _ := strings.Cut(name, ".")
	base = strings.TrimRight(base, " ")
	return base == "" || filepath.IsLocal(base) && !strings.EqualFold(base, "CLOCK$")
}

func validPathNames(path string) bool {
	for name := range strings.SplitSeq(filepath.ToSlash(path[len(filepath.VolumeName(path)):]), "/") {
		if name != "" && name != "." && name != ".." && !ValidComponent(name) {
			return false
		}
	}
	return true
}

// Executable is limited to native programs. Batch files require a shell and
// should not silently replace a pinned executable.
func Executable(info os.FileInfo) bool {
	return info.Mode().IsRegular() && strings.EqualFold(filepath.Ext(info.Name()), ".exe")
}

func fileInfo(file *os.File) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	runtime.KeepAlive(file)
	return info, err
}

func SingleFile(file *os.File, info os.FileInfo) bool {
	if !info.Mode().IsRegular() || file == nil {
		return false
	}
	data, err := fileInfo(file)
	return err == nil && data.NumberOfLinks == 1 &&
		data.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) == 0
}

func SingleAt(root *os.Root, name string, info os.FileInfo) bool {
	if !info.Mode().IsRegular() {
		return false
	}
	f, err := OpenAt(root, name, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	current, err := f.Stat()
	return err == nil && os.SameFile(current, info) && SingleFile(f, current)
}

// Match os.OpenFile's support for extended-length paths when calling
// Win32 APIs directly. The directory creation limit starts at 248.
func nativePath(path string) (*uint16, error) {
	if path == "" || !validPathNames(path) {
		return nil, os.ErrInvalid
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if len(abs) >= 248 && !strings.HasPrefix(abs, `\\?\`) && !strings.HasPrefix(abs, `\\.\`) {
		if unc, ok := strings.CutPrefix(abs, `\\`); ok {
			abs = `\\?\UNC\` + unc
		} else {
			abs = `\\?\` + abs
		}
	}
	return windows.UTF16PtrFromString(abs)
}

// Open the final component itself. Reject every reparse tag, not only those
// that os.FileInfo presents as symlinks. A colon after the volume name would
// select an alternate data stream instead of the named file.
func OpenFile(path string, flags int, mode os.FileMode) (*os.File, error) {
	if !validPathNames(path) {
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}
	return openChecked(os.OpenFile, path, flags, mode)
}

func OpenAt(root *os.Root, name string, flags int, mode os.FileMode) (*os.File, error) {
	if !filepath.IsLocal(name) || !validPathNames(name) {
		return nil, &os.PathError{Op: "openat", Path: name, Err: os.ErrInvalid}
	}
	return openChecked(root.OpenFile, name, flags, mode)
}

func openChecked(open func(string, int, os.FileMode) (*os.File, error), name string, flags int, mode os.FileMode) (*os.File, error) {
	// Never truncate before validating the handle.
	f, err := open(name, flags&^os.O_TRUNC|windows.FILE_FLAG_OPEN_REPARSE_POINT, mode)
	if err != nil {
		return nil, err
	}
	info, err := fileInfo(f)
	if err == nil && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		err = errors.New("reparse points are not permitted")
	}
	if err == nil && flags&os.O_CREATE != 0 && mode.Perm()&0077 == 0 && !safeACL(f, true) {
		err = errors.New("file must be private to this account, Administrators and SYSTEM")
	}
	if err == nil && flags&os.O_TRUNC != 0 {
		if info.NumberOfLinks != 1 {
			err = errors.New("cannot truncate a file with multiple links")
		} else {
			err = f.Truncate(0)
		}
	}
	if err != nil {
		f.Close()
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return f, nil
}

// Windows does not support fsync on directory handles. Callers still flush
// the contents of staged files before publishing by same-volume rename.
func SyncDir(dir *os.File) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return os.ErrInvalid
	}
	return nil
}

// OpenScanFile opens one session entry relative to its parent, denying
// concurrent writers during the scan. NTFS timestamps can be identical for
// multiple writes within a single clock tick, even after a content change.
func OpenScanFile(root *os.Root, name string) (*os.File, error) {
	if !ValidComponent(name) {
		return nil, os.ErrInvalid
	}
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entry, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	attr := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(dir.Fd()), ObjectName: entry, Attributes: windows.OBJ_DONT_REPARSE | windows.OBJ_CASE_INSENSITIVE}
	attr.Length = uint32(unsafe.Sizeof(attr))
	var h windows.Handle
	err = windows.NtCreateFile(&h, windows.GENERIC_READ|windows.SYNCHRONIZE, &attr, &windows.IO_STATUS_BLOCK{}, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	if err != nil {
		if status, ok := err.(windows.NTStatus); ok {
			err = status.Errno()
		}
		return nil, &os.PathError{Op: "open scan file", Path: name, Err: err}
	}
	file := os.NewFile(uintptr(h), filepath.Join(root.Name(), name))
	data, err := fileInfo(file)
	if err == nil && data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		err = errors.New("cannot scan a reparse point")
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}
