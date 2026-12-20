package hostfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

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
