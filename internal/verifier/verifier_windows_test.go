package verifier

import (
	"errors"
	"testing"

	"golang.org/x/sys/windows"
)

func assertChildGone(t *testing.T, pid int) {
	t.Helper()
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	if status, err := windows.WaitForSingleObject(handle, 2000); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("child %d survived job cleanup: status=%d err=%v", pid, status, err)
	}
}

func TestWindowsVerifyCommandPaths(t *testing.T) {
	for _, command := range []string{"run.bat", "npm.cmd", "script.ps1", "C:relative.exe", "file:ads.exe", "C:\\foo.exe:stream.exe", "C:\\tools\\cmd.EXE"} {
		if err := ValidateCommandSpec(CommandSpec{ID: "check", Kind: KindCustom, Argv: []string{command}}); err == nil {
			t.Errorf("accepted unsafe command %q", command)
		}
	}
	spec := CommandSpec{ID: "check", Kind: KindTest, Argv: []string{"C:\\Program Files\\Go\\bin\\GO.EXE", "test", "./..."}, Workdir: "path/to/pkg"}
	if err := ValidateCommandSpec(spec); err != nil {
		t.Fatal(err)
	}
	if got, ok := InstrumentGoTest(spec.Argv); !ok || got[2] != "-json" {
		t.Fatalf("Go evidence disabled for %v", got)
	}
	spec.Argv = append(spec.Argv, "-exec=bad")
	if err := ValidateCommandSpec(spec); err == nil {
		t.Error("missed go.exe -exec")
	}
	spec.Argv = []string{"go", "version"}
	for _, key := range []string{"AppData", "Pathext", "uSeRpRoFiLe", "SystemRoot", "ComSpec"} {
		spec.Env = map[string]string{key: "override"}
		if err := ValidateCommandSpec(spec); err == nil {
			t.Errorf("allowed %s override", key)
		}
	}
}
