package verifier

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

func TestCommandContract(t *testing.T) {
	raw := `go test -run 'Test Case' "two words" "" a\ b "q\"uote"`
	want := []string{"go", "test", "-run", "Test Case", "two words", "", "a b", `q"uote`}
	if runtime.GOOS == "windows" {
		raw = `go test -run 'Test Case' "two words" "" "a b" "C:\tmp files\code"`
		want[len(want)-1] = `C:\tmp files\code`
	}
	got, err := ParseCommandString(raw)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("parsed %q, %v", got, err)
	}
	invalid := []string{"", "a | b", "a && b", "a || b", "a;b", "a > b", "a < b", "a &", "a $(b)", "a `b`", "a\nb", "a\x00", "a 'oops", `a "|"`}
	if runtime.GOOS != "windows" {
		invalid = append(invalid, "a \\")
	}
	for _, raw := range invalid {
		if _, err := ParseCommandString(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, argv := range [][]string{
		{"/bin/sh"}, {"bash"}, {"zsh"}, {"dash"}, {"ksh"}, {"csh"}, {"tcsh"}, {"fish"}, {"CMD.EXE"},
		{"powershell"}, {"pwsh.exe"}, {"go", "test", "-exec=unsafe"}, {"go", "build", "--toolexec", "unsafe"},
		{"go", "test", "-C"}, {"go", "test", "--C=/tmp"}, {"go", "test", "-C", "../repo"},
		{"go", "test", "--C=foo/../repo"}, {"go", "test", "-C=bad\x00"}, {"go", "test", "-json=false"},
	} {
		if err := ValidateCommandSpec(CommandSpec{ID: "test", Kind: KindTest, Argv: argv}); err == nil {
			t.Errorf("accepted argv %q", argv)
		}
	}
	for _, name := range []string{"PATH", "HOME", "TMPDIR", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "BASH_ENV", "ENV",
		"ZDOTDIR", "PYTHONSTARTUP", "NODE_OPTIONS", "PERL5OPT", "RUBYOPT", "GIT_SSH_COMMAND", "GIT_EDITOR",
		"GIT_CONFIG_GLOBAL", "token", "SECRET", "PASSWORD", "API_KEY", "AUTH", "COOKIE", "CREDENTIAL", "PRIVATE_KEY", "GOFLAGS"} {
		if err := ValidateCommandSpec(CommandSpec{ID: "test", Kind: KindTest, Argv: []string{"true"}, Env: map[string]string{name: "x"}}); err == nil {
			t.Errorf("accepted env name %s", name)
		}
	}
	for _, dir := range []string{"../a", "a/../b", "/tmp", "a/./b", "bad\x00"} {
		if err := ValidateCommandSpec(CommandSpec{ID: "test", Kind: KindTest, Argv: []string{"true"}, Workdir: dir}); err == nil {
			t.Errorf("accepted workdir %q", dir)
		}
	}
}

func TestMergeCommandsLocksCLI(t *testing.T) {
	cli := []CommandSpec{{ID: "locked", Kind: KindTest, Argv: []string{"go", "test", "./..."}, Env: map[string]string{"CI": "1", "COLOR": "off"}}}
	plan := []CommandSpec{{ID: "extra", Kind: KindLint, Argv: []string{"go", "vet", "./..."}}}
	merged, digest, err := MergeCommands(cli, plan)
	if err != nil || len(digest) != 64 || len(merged) != 2 || merged[0].Source != SourceCLI || merged[1].Source != SourcePlan {
		t.Fatalf("merged %+v, digest %q, error %v", merged, digest, err)
	}
	merged[0].Argv[0] = "changed"
	merged[0].Env["CI"] = "changed"
	_, again, err := MergeCommands(cli, plan)
	if err != nil || digest != again || cli[0].Argv[0] != "go" || cli[0].Env["CI"] != "1" {
		t.Fatal("merge modified the locked commands")
	}
	shadow := cli[0].Clone()
	shadow.AllowSkip = true
	for _, lists := range [][2][]CommandSpec{{cli, {shadow}}, {{cli[0], cli[0]}, nil}, {nil, {plan[0], plan[0]}}} {
		if _, _, err := MergeCommands(lists[0], lists[1]); err == nil {
			t.Error("accepted duplicate command ID")
		}
	}
	if _, _, err := MergeCommands(nil, nil); !errors.Is(err, ErrMissingCommands) {
		t.Fatalf("missing commands error = %v", err)
	}
}

func TestInstrumentGoTest(t *testing.T) {
	for _, tc := range []struct{ args, want []string }{
		{[]string{"./...", "-run", "X", "-v"}, []string{"-json", "-count=1", "./...", "-run", "X", "-v"}},
		{[]string{"-C", "sub", "./...", "-args", "-count=2", "-json"}, []string{"-C", "sub", "-json", "-count=1", "./...", "-args", "-count=2", "-json"}},
		{[]string{"--C", "sub", "-count", "2", "./..."}, []string{"--C", "sub", "-json", "-count", "2", "./..."}},
		{[]string{"-C=sub", "-json", "-v", "./..."}, []string{"-C=sub", "-count=1", "-json", "-v", "./..."}},
		{[]string{"--C=sub", "./...", "--", "-json", "-count=2"}, []string{"--C=sub", "-json", "-count=1", "./...", "--", "-json", "-count=2"}},
		{[]string{"-json", "-count=2", "./..."}, []string{"-json", "-count=2", "./..."}},
		{[]string{"-run", "-json"}, []string{"-json", "-count=1", "-run", "-json"}},
	} {
		argv := append([]string{"/usr/local/bin/go", "test"}, tc.args...)
		got, ok := InstrumentGoTest(argv)
		if !ok || !slices.Equal(got[2:], tc.want) {
			t.Errorf("InstrumentGoTest(%q) = %q", argv, got)
		}
	}
	if got, ok := InstrumentGoTest([]string{"go", "build"}); ok || !slices.Equal(got, []string{"go", "build"}) {
		t.Fatalf("instrumented unrelated Go command: %v", got)
	}
}

func TestRunnerProcessAndIsolation(t *testing.T) {
	t.Setenv("VERY_SECRET_TOKEN", "credential-fixture-very-secret")
	t.Setenv("MY_COOKIE", "credential-fixture-cookie")
	t.Setenv("HTTP_PROXY", "http://credential-fixture-proxy.invalid")
	t.Setenv("HOME", t.TempDir())

	t.Run("run all and environment", func(t *testing.T) {
		req := newRequest(t, t.TempDir(), []CommandSpec{
			{ID: "fails", Kind: KindCustom, Argv: []string{"false"}},
			{ID: "env", Kind: KindCustom, Argv: []string{"env"}, Env: map[string]string{"CI": "1"}},
		})
		report, err := (Runner{}).Run(t.Context(), req)
		assertReport(t, report, err, CommandFailed, 2)
		output, err := os.ReadFile(filepath.Join(req.ArtifactDir, report.Results[1].StdoutLog))
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"VERY_SECRET_TOKEN", "MY_COOKIE", "HTTP_PROXY", "credential-fixture"} {
			if strings.Contains(string(output), key) {
				t.Fatalf("child inherited %q", key)
			}
		}
		for _, entry := range []string{"HOME=" + filepath.Join(req.ArtifactDir, "home"), "TMPDIR=" + filepath.Join(req.ArtifactDir, "tmp"), "CI=1", "LC_ALL=C", "TERM=dumb"} {
			if !strings.Contains(string(output), entry+"\n") {
				t.Errorf("isolated child env missing %q", entry)
			}
		}
		for name, mode := range map[string]os.FileMode{"home": 0700, "tmp": 0700, report.Results[1].StdoutLog: 0600, report.Results[1].StderrLog: 0600} {
			info, err := os.Stat(filepath.Join(req.ArtifactDir, name))
			if err != nil || info.Mode().Perm() != mode {
				t.Fatalf("mode for %s: %v, %v", name, info, err)
			}
		}
	})

	t.Run("start error stops remaining commands", func(t *testing.T) {
		req := newRequest(t, t.TempDir(), []CommandSpec{
			{ID: "missing", Kind: KindCustom, Argv: []string{"csm-certainly-missing-test-tool"}},
			{ID: "later", Kind: KindCustom, Argv: []string{"true"}},
		})
		report, err := (Runner{}).Run(t.Context(), req)
		assertReport(t, report, err, EnvError, 1)
	})

	t.Run("timeout kills child process group", func(t *testing.T) {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", filepath.Dir(executable)+string(os.PathListSeparator)+os.Getenv("PATH"))
		req := newRequest(t, t.TempDir(), []CommandSpec{{
			ID: "child", Kind: KindCustom, Argv: []string{executable, "-test.run=^TestGroupHelper$"},
			TimeoutMs: 800, Env: map[string]string{"CSM_GROUP_HELPER": "1"},
		}})
		report, err := (Runner{}).Run(t.Context(), req)
		assertReport(t, report, err, CommandTimedOut, 1)
		data, err := os.ReadFile(filepath.Join(req.ArtifactDir, report.Results[0].StdoutLog))
		if err != nil {
			t.Fatal(err)
		}
		var pid int
		if _, err := fmt.Sscanf(string(data), "child=%d", &pid); err != nil || pid <= 0 {
			t.Fatalf("helper did not launch its child: %q, %v", data, err)
		}
		assertChildGone(t, pid)
	})

	t.Run("parent cancellation stops run-all", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		req := newRequest(t, t.TempDir(), []CommandSpec{
			{ID: "wait", Kind: KindCustom, Argv: []string{"sleep", "60"}},
			{ID: "later", Kind: KindCustom, Argv: []string{"true"}},
		})
		report, err := (Runner{}).Run(ctx, req)
		assertReport(t, report, err, Canceled, 1)
	})
}

func TestGroupHelper(t *testing.T) {
	if os.Getenv("CSM_GROUP_HELPER") == "" {
		return
	}
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt)
	defer stop()
	if os.Getenv("CSM_GROUP_HELPER") == "child" {
		time.Sleep(time.Minute)
		return
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGroupHelper$")
	cmd.Env = append(os.Environ(), "CSM_GROUP_HELPER=child")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("child=%d\n", cmd.Process.Pid)
	_ = cmd.Wait()
}

func TestRunnerGoTestEvidence(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "sub/go.mod", "module test.local/check\n\ngo 1.27.2\n")
	writeFixture(t, root, "sub/check_test.go", "package check\nimport \"testing\"\nfunc TestWorks(t *testing.T) {}\nfunc TestSkipped(t *testing.T) { t."+"Skip(\"fixture\") }\n")
	writeFixture(t, root, "sub/empty/empty.go", "package empty\n")
	for _, tc := range []struct {
		name     string
		args     []string
		allow    bool
		failure  FailureKind
		executed int
	}{
		{"multi-package", []string{"-C", "sub", "-run", "^TestWorks$", "./..."}, false, "", 1},
		{"double chdir", []string{"--C=sub", "-run", "^TestWorks$", "./..."}, false, "", 1},
		{"skip", []string{"-C", "sub", "./..."}, false, TestSkipped, 2},
		{"allow skip", []string{"-C", "sub", "./..."}, true, "", 2},
		{"zero", []string{"-C", "sub", "-run", "^NoMatch$", "./..."}, false, ZeroTestsExecuted, 0},
		{"allow zero", []string{"-C", "sub", "-run", "^NoMatch$", "./..."}, true, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argv := append([]string{"go", "test"}, tc.args...)
			req := newRequest(t, root, []CommandSpec{{ID: "go", Kind: KindTest, Argv: argv, AllowSkip: tc.allow}})
			report, err := (Runner{}).Run(t.Context(), req)
			assertReport(t, report, err, tc.failure, 1)
			result := report.Results[0]
			want, _ := InstrumentGoTest(argv)
			if !slices.Equal(result.Argv, argv) || !slices.Equal(result.EffectiveArgv, want) ||
				result.TestStats.Executed != tc.executed || !reflect.DeepEqual(result.TestStats.PackagesNoTests, []string{"test.local/check/empty"}) {
				t.Fatalf("unexpected Go evidence: %+v", result)
			}
		})
	}

	if err := os.Symlink(t.TempDir(), filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []CommandSpec{
		{ID: "chdir", Kind: KindTest, Argv: []string{"go", "test", "-C", "escape"}},
		{ID: "workdir", Kind: KindCustom, Argv: []string{"true"}, Workdir: "escape"},
	} {
		req := newRequest(t, root, []CommandSpec{spec})
		report, err := (Runner{}).Run(t.Context(), req)
		assertReport(t, report, err, EnvError, 1)
		if !strings.Contains(report.Results[0].FailureExcerpt, "escapes") {
			t.Fatalf("symlink escape error: %s", report.Results[0].FailureExcerpt)
		}
	}
}

func TestGoStatsAndFallback(t *testing.T) {
	stats := ParseGoTestJSON([]byte(`{"Action":"output","Package":"none","Output":"? none [no test files]"}
{"Action":"run","Package":"pkg","Test":"TestA"}
{"Action":"pass","Package":"pkg","Test":"TestA"}
{"Action":"fail","Package":"pkg","Test":"TestB"}
{"Action":"skip","Package":"pkg","Test":"TestC"}
{"Action":"skip","Package":"pkg","Test":"TestC"}
{"Action":"fail","Package":"pkg"}`))
	if stats.Executed != 4 || stats.Passed != 1 || stats.Failed != 1 || stats.Skipped != 2 ||
		!slices.Equal(stats.SkippedNames, []string{"pkg/TestC"}) || !slices.Equal(stats.PackagesNoTests, []string{"none"}) {
		t.Fatalf("stats = %+v", stats)
	}
	skips := DetectTextSkips([]byte("    --- SKIP: TestA (0.00s)\n=== 1 skipped in 1s ===\n"), []byte("SKIPPED [1] fixture.py\n"))
	if len(skips) != 3 || len(DetectTextSkips([]byte("0 skipped"), nil)) != 0 {
		t.Fatalf("text skips = %q", skips)
	}
}

func newRequest(t *testing.T, workspace string, specs []CommandSpec) Request {
	t.Helper()
	commands, digest, err := MergeCommands(specs, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := hostfs.MkdirTemp(t.TempDir(), "verify-")
	if err != nil {
		t.Fatal(err)
	}
	return Request{VerifyID: "verify-001", PlanVersion: 1, Workspace: workspace, ArtifactDir: dir,
		Commands: commands, CommandSetSHA256: digest}
}

func assertReport(t *testing.T, report Report, err error, kind FailureKind, results int) {
	t.Helper()
	if (err != nil) != (kind == EnvError || kind == Canceled || kind == IntegrityError) ||
		report.Passed != (kind == "") || report.FailureKind != kind || len(report.Results) != results {
		t.Fatalf("unexpected report: %+v, err=%v", report, err)
	}
	if err := report.Validate(); err != nil {
		t.Fatalf("report violates invariants: %v", err)
	}
}

func writeFixture(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}
