package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsExportPublication(t *testing.T) {
	base := t.TempDir()
	parent, err := os.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	for _, name := range []string{"staged", "occupied"} {
		if err := os.Mkdir(filepath.Join(base, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, target := range []string{"occupied", "OCCUPIED", "NUL", "COM1.txt", "dst.", "dst ", "dst:stream", "C:dst", "..\\escape"} {
		if err := publishDirectory(int(parent.Fd()), "staged", target); err == nil {
			t.Fatalf("published to %q", target)
		}
	}
	if err := publishDirectory(int(parent.Fd()), "staged", "新 文件"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, "新 文件")); err != nil {
		t.Fatal(err)
	}
}
