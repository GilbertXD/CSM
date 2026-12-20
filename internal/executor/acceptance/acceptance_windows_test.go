package acceptance

import (
	"testing"

	"golang.org/x/sys/windows"
)

// Explicit file DACLs also apply to an elevated test process.
func relaunchPermissionTest(*testing.T) bool { return false }

var deniedMessage = windows.ERROR_ACCESS_DENIED.Error()

func denyFileRead(path string) error {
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
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, acl, nil)
}
