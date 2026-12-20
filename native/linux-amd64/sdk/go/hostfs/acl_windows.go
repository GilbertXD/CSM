package hostfs

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func PrivateDir(path string, info os.FileInfo) bool {
	return info.IsDir() && checkACL(path, info, true)
}

func SafeDir(path string, info os.FileInfo) bool {
	return info.IsDir() && checkACL(path, info, false)
}

func PrivateFile(path string, info os.FileInfo) bool {
	return info.Mode().IsRegular() && checkACL(path, info, true)
}

func PrivateExecutable(path string, info os.FileInfo) bool {
	return Executable(info) && checkACL(path, info, false)
}

func checkACL(path string, expected os.FileInfo, private bool) bool {
	name, err := nativePath(path)
	if err != nil {
		return false
	}
	// Only request metadata access. A data reader can conflict with
	// concurrent os.SameFile identity checks and atomic login publication.
	h, err := windows.CreateFile(name, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	data, err := fileInfo(f)
	if err != nil || data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	info, err := f.Stat()
	return err == nil && os.SameFile(expected, info) && safeACL(f, private)
}

// Test actual Windows permissions on the opened object. The Unix mode bits
// synthesized by os.Stat on Windows do not reflect access by other users.
// Unknown ACE types and uninspectable or null DACLs fail closed.
func safeACL(f *os.File, private bool) bool {
	token, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	trusted := func(sid *windows.SID) bool {
		return sid != nil && (sid.Equals(token.User.Sid) || sid.IsWellKnown(windows.WinLocalSystemSid) ||
			sid.IsWellKnown(windows.WinBuiltinAdministratorsSid))
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	runtime.KeepAlive(f)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || !trusted(owner) {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false
	}
	const deleteChild = 0x40
	const writes = windows.GENERIC_ALL | windows.GENERIC_WRITE | windows.WRITE_DAC |
		windows.WRITE_OWNER | windows.DELETE | deleteChild | windows.FILE_WRITE_DATA |
		windows.FILE_APPEND_DATA | windows.FILE_WRITE_ATTRIBUTES | windows.FILE_WRITE_EA
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(dacl, i, &ace) != nil {
			return false
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			if !private && ace.Mask&writes == 0 {
				continue
			}
			// OWNER RIGHTS is used by Python 3.13 private directories.
			// Its effective principal is the owner, already validated above.
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			if !trusted(sid) && sid.String() != "S-1-3-4" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Mkdir gives new private roots an explicit inheritable DACL at creation.
// A chmod after creation would only toggle the Windows read-only attribute
// and could leave the contents visible to other accounts.
func Mkdir(path string, mode os.FileMode) error {
	if mode.Perm() != 0700 {
		return os.Mkdir(path, mode)
	}
	token, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(
		"D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + token.User.Sid.String() + ")")
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	name, err := nativePath(path)
	if err != nil {
		return err
	}
	if err = windows.CreateDirectory(name, &sa); err != nil {
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	return nil
}

func MkdirAll(path string, mode os.FileMode) error {
	if mode.Perm() != 0700 {
		return os.MkdirAll(path, mode)
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return nil
	}
	parent := filepath.Dir(path)
	if parent != path {
		if err := MkdirAll(parent, mode); err != nil {
			return err
		}
	}
	err := Mkdir(path, mode)
	if errors.Is(err, os.ErrExist) {
		if info, e := os.Lstat(path); e == nil && info.IsDir() {
			return nil
		}
	}
	return err
}

func MkdirTemp(dir, pattern string) (string, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	if strings.ContainsAny(pattern, "/\\:") {
		return "", &os.PathError{Op: "mkdirtemp", Path: pattern, Err: os.ErrInvalid}
	}
	pre, post := pattern, ""
	if i := strings.LastIndexByte(pattern, '*'); i >= 0 {
		pre, post = pattern[:i], pattern[i+1:]
	}
	for {
		name := filepath.Join(dir, pre+rand.Text()+post)
		err := Mkdir(name, 0700)
		if !errors.Is(err, os.ErrExist) {
			if err != nil {
				return "", err
			}
			return name, nil
		}
	}
}
