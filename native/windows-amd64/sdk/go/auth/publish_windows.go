package auth

import "golang.org/x/sys/windows"

// Windows readers can deny sharing for deletion. Publish the closed temporary
// file in one same-directory operation without replacing an existing login.
func publishAuth(src, dst string) error {
	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	return windows.MoveFile(from, to)
}
