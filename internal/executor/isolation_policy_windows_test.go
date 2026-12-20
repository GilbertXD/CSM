package executor_test

import (
	"os"

	"golang.org/x/sys/windows"
)

// os.Chmod on Windows cannot give other users read access. Supply a DACL
// with an explicit Everyone read ACE on this empty fixture.
func makePublicDirectory(path string) error {
	if err := os.Mkdir(path, 0755); err != nil {
		return err
	}
	token, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + token.User.Sid.String() + ")(A;;FR;;;WD)")
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}
