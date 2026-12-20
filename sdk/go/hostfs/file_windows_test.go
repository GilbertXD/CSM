package hostfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsComponent(t *testing.T) {
	for _, name := range []string{"", ".", "..", "NUL", "AUX.txt", "prn .log", "conin$.cfg", "COM1.ext", "LPT².md",
		"alias.", "alias ", "a:b", `a\b`, "a/b", "a?", "*", "x\x01", "x|y", "<tool>"} {
		if ValidComponent(name) {
			t.Errorf("accepted unsafe filename %q", name)
		}
	}
	for _, name := range []string{"项目 文件.md", ".csm", "example.EXE", "command", "COM10.txt", "auxiliary.txt"} {
		if !ValidComponent(name) {
			t.Errorf("rejected valid filename %q", name)
		}
	}
}

func TestWindowsAccessControl(t *testing.T) {
	dir, err := MkdirTemp(t.TempDir(), "任务 *")
	if err != nil {
		t.Fatal(err)
	}
	check := func(path string) os.FileInfo {
		t.Helper()
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	if !PrivateDir(dir, check(dir)) {
		t.Fatal("fresh CSM directory must be private")
	}
	path := filepath.Join(dir, "tool.EXE")
	if err := os.WriteFile(path, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	info := check(path)
	if !PrivateFile(path, info) || !PrivateExecutable(path, info) {
		t.Fatal("child file failed to inherit the private DACL")
	}
	token, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		access     string
		canExecute bool
	}{{"FR", true}, {"FW", false}} {
		sd, err := windows.SecurityDescriptorFromString(
			"D:P(A;;FA;;;" + token.User.Sid.String() + ")(A;;" + tc.access + ";;;WD)")
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.PROTECTED_DACL_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
			t.Fatal(err)
		}
		if PrivateFile(path, info) || PrivateExecutable(path, info) != tc.canExecute {
			t.Fatalf("incorrect trust for Everyone access %s", tc.access)
		}
	}
}

func TestWindowsFileBoundary(t *testing.T) {
	dir, err := MkdirTemp(t.TempDir(), "private")
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	path := filepath.Join(dir, "original")
	if err := os.WriteFile(path, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := OpenAt(root, "original", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !SingleFile(f, info) {
		t.Fatalf("single file: %v", err)
	}
	link := filepath.Join(dir, "alias")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if opened, err := OpenAt(root, "alias", os.O_RDONLY, 0); err == nil {
		opened.Close()
		t.Fatal("followed symbolic link in root")
	}
	if opened, err := OpenFile(link, os.O_RDONLY, 0); err == nil {
		opened.Close()
		t.Fatal("followed symbolic link")
	}
	if err := os.Link(path, filepath.Join(dir, "another")); err != nil {
		t.Fatal(err)
	}
	if SingleFile(f, info) || SingleAt(root, "original", info) {
		t.Fatal("hard link not detected")
	}
	for _, name := range []string{"alias", "original:alternate", "original", "another"} {
		if opened, err := OpenAt(root, name, os.O_WRONLY|os.O_TRUNC, 0); err == nil {
			opened.Close()
			t.Fatalf("opened unsafe destination %s", name)
		}
	}
	if opened, err := OpenFile(path+":alternate", os.O_CREATE|os.O_WRONLY, 0600); !errors.Is(err, os.ErrInvalid) {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("expected alternate stream rejection, got %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "preserve" {
		t.Fatalf("original was modified: %q, %v", data, err)
	}
}

func TestScanFileDeniesConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	writer, err := root.Create("session")
	if err != nil {
		t.Fatal(err)
	}
	if file, err := OpenScanFile(root, "session"); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		if file != nil {
			file.Close()
		}
		writer.Close()
		t.Fatalf("scan while writer is active: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	file, err := OpenScanFile(root, "session")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if w, err := root.OpenFile("session", os.O_WRONLY, 0); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		if w != nil {
			w.Close()
		}
		t.Fatalf("write while scanner is active: %v", err)
	}
}
