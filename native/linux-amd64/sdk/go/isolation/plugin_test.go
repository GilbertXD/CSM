package isolation_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

func TestBuildMinimalEnv(t *testing.T) {
	t.Setenv("HOME", "/users/personal")
	t.Setenv("TMPDIR", "/tmp/personal")
	t.Setenv("HOST_ONLY_TOKEN", "host-secret")
	t.Setenv("PATH", "/bin")
	t.Setenv("LANG", "C")
	extra := map[string]string{
		"HOME": "bad", "TMPDIR": "bad", "PYTHONNOUSERSITE": "0",
		"LANG": "en_US.UTF-8", "EXAMPLE": "value=with=equals", "": "bad", "A=B": "bad",
		"INVALID\nKEY": "bad", "INVALID_VALUE": "bad\x00value",
	}
	env := isolation.BuildMinimalEnv("/test/home", "/test/tmp", extra)
	if !slices.IsSorted(env) || !slices.Equal(env, isolation.BuildMinimalEnv("/test/home", "/test/tmp", extra)) {
		t.Fatalf("environment is not deterministic: %v", env)
	}
	want := map[string]string{
		"HOME": "/test/home", "TMPDIR": "/test/tmp", "PATH": "/bin", "PYTHONNOUSERSITE": "1",
		"LANG": "en_US.UTF-8", "EXAMPLE": "value=with=equals",
	}
	for _, name := range []string{"LC_ALL", "LC_CTYPE", "TERM", "TZ"} {
		if value, ok := os.LookupEnv(name); ok {
			want[name] = value
		}
	}
	if runtime.GOOS == "windows" {
		want["USERPROFILE"], want["TEMP"], want["TMP"] = "/test/home", "/test/tmp", "/test/tmp"
		want["APPDATA"] = filepath.Join("/test/home", "AppData", "Roaming")
		want["LOCALAPPDATA"] = filepath.Join("/test/home", "AppData", "Local")
		for _, name := range []string{"SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT", "SYSTEMDRIVE"} {
			if v, ok := os.LookupEnv(name); ok {
				want[name] = v
			}
		}
	}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		if expected, ok := want[name]; !ok || value != expected {
			t.Errorf("unexpected environment entry for %q", name)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Errorf("missing environment entries: %v", want)
	}
}

func TestStepTempDir(t *testing.T) {
	base := t.TempDir()
	step := filepath.Join(base, "step")
	if err := isolation.EnsurePrivateDir(step); err != nil {
		t.Fatal(err)
	}
	previous := ""
	for range 2 {
		dir, err := isolation.StepTempDir(step)
		if err != nil || filepath.Dir(dir) != step || dir == previous {
			t.Fatalf("step temp dir: %q (%v)", dir, err)
		}
		info, err := os.Lstat(dir)
		if err != nil || !hostfs.PrivateDir(dir, info) {
			t.Fatalf("step temp dir info: %v (%v)", info, err)
		}
		previous = dir
	}
	alias := filepath.Join(base, "alias")
	symlink(t, step, alias)
	for _, dir := range []string{"", alias, alias + "/", filepath.Join(base, "missing")} {
		if _, err := isolation.StepTempDir(dir); err == nil {
			t.Errorf("accepted invalid step directory %q", dir)
		}
	}
}

func TestWritePrivateFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "auth")
	if err := isolation.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "private")
	if err := isolation.WritePrivateFile(path, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	if err := isolation.WritePrivateFile(path, []byte("replacement")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("write over existing file: %v", err)
	}
	alias := filepath.Join(filepath.Dir(path), "alias")
	symlink(t, path, alias)
	if err := isolation.WritePrivateFile(alias, []byte("replacement")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("write through symlink: %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil || !hostfs.PrivateFile(path, info) {
		t.Fatalf("private file info: %v (%v)", info, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "secret" {
		t.Fatalf("private file contents changed: %v", err)
	}
}

func TestPathOverlap(t *testing.T) {
	base := t.TempDir()
	left := filepath.Join(base, "left")
	right := filepath.Join(base, "right")
	if err := isolation.EnsurePrivateDir(left); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "left-alias")
	symlink(t, left, alias)
	nested := filepath.Join(alias, "missing", "child")
	if err := isolation.ValidateNonOverlappingDirs(left, right); err != nil {
		t.Fatal(err)
	}
	if err := isolation.ValidateNonOverlappingDirs(left, nested); err == nil {
		t.Error("accepted overlapping directories")
	}
	for _, group := range [][2]string{{left, nested}, {nested, left}, {left, alias}, {left, left}} {
		if overlaps, err := isolation.PathOverlaps(group[0], group[1]); err != nil || !overlaps {
			t.Errorf("expected overlap for %v, got %t (%v)", group, overlaps, err)
		}
	}
	if overlaps, err := isolation.PathOverlaps(left, right); err != nil || overlaps {
		t.Errorf("distinct directories overlap: %t (%v)", overlaps, err)
	}
	dangling := filepath.Join(base, "dangling")
	symlink(t, right, dangling)
	if _, err := isolation.PathOverlaps(left, filepath.Join(dangling, "child")); err == nil {
		t.Error("accepted dangling symlink")
	}
	file := filepath.Join(base, "file")
	write(t, file, "example")
	if err := isolation.ValidateNonOverlappingDirs(left, file); err == nil {
		t.Error("accepted a non-directory")
	}
}
