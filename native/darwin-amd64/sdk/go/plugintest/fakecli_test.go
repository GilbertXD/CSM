package plugintest_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/plugintest"
)

func TestFakeCLIContract(t *testing.T) {
	dir, err := hostfs.MkdirTemp(t.TempDir(), "private-")
	if err != nil {
		t.Fatal(err)
	}
	fixture := plugintest.FakeCLI{
		Version: "v1's $(printf wrong)",
		Lines:   []string{"--option %s", "", "引号 ' $HOME", "$(printf wrong)"},
	}
	path, err := fixture.Build(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || !hostfs.PrivateExecutable(path, info) {
		t.Fatalf("expected private executable: %v %v", info, err)
	}
	if _, err := fixture.Build(dir); err == nil {
		t.Fatal("overwrote an existing CLI")
	}
	run := func(ok bool, stdout, stderr string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), path, args...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "PATH=/usr/bin:/bin", "FIXTURE=present"}
		var out, diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diag
		if err := cmd.Run(); (err == nil) != ok || out.String() != stdout || ok && diag.String() != stderr {
			t.Fatalf("%q: %v stdout=%q stderr=%q", args, err, out.String(), diag.String())
		}
	}
	run(true, fixture.Version+"\n", "", "--version")
	lines := strings.Join(fixture.Lines, "\n") + "\n"
	run(true, lines, lines, "stream")
	run(false, "", "", "auth", "env_var", "MISSING")
	run(true, "", "", "auth", "env_var", "FIXTURE")
	session := filepath.Join(dir, "session record")
	run(false, "", "", "session", "continue", session)
	run(true, "session-1\n", "", "session", "new", session)
	run(false, "", "", "session", "new", session)
	for _, action := range []string{"continue", "recover_turn"} {
		run(true, "session-1\n", "", "session", action, session)
	}
}

func TestFakeCLIRejectsNUL(t *testing.T) {
	dir, err := hostfs.MkdirTemp(t.TempDir(), "private-")
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []plugintest.FakeCLI{{Version: "v\x00"}, {Lines: []string{"bad\x00line"}}} {
		if _, err := fixture.Build(dir); err == nil {
			t.Fatal("accepted a NUL in a fixture")
		}
	}
	if _, err := (plugintest.FakeCLI{}).Build(dir); err != nil {
		t.Fatalf("invalid input left a partial executable: %v", err)
	}
}
