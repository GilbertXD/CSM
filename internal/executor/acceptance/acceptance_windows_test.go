package acceptance

import (
	"errors"
	"testing"

	"golang.org/x/sys/windows"
)

// Explicit file DACLs also apply to an elevated test process.
func relaunchPermissionTest(*testing.T) bool { return false }

var deniedMessage = windows.ERROR_ACCESS_DENIED.Error()

func denyFileRead(t *testing.T, path string) error {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	// Pin a metadata-only handle before restricting access so cleanup
	// cannot affect a replacement at this path.
	h, err := windows.CreateFile(name, windows.READ_CONTROL|windows.WRITE_DAC,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	t.Cleanup(func() { windows.CloseHandle(h) })
	original, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	restoreACL, _, err := original.DACL()
	if err != nil {
		return err
	}
	control, _, err := original.Control()
	if err != nil {
		return err
	}
	restore := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
	if control&windows.SE_DACL_PROTECTED != 0 {
		restore = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	token, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sid := token.User.Sid.String()
	// Deny FILE_READ_DATA to this account, retaining metadata and delete
	// access so the scanner can inspect the entry and the fixture can clean up.
	sd, err := windows.SecurityDescriptorFromString("D:P(D;;0x1;;;" + sid + ")(A;;FA;;;" + sid + ")")
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, acl, nil); err != nil {
		return err
	}
	t.Cleanup(func() {
		if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, restore, nil, nil, restoreACL, nil); err != nil {
			t.Errorf("restore test file permissions: %v", err)
		}
	})
	return nil
}

func scanWriteDenied(err error) bool { return errors.Is(err, windows.ERROR_SHARING_VIOLATION) }
