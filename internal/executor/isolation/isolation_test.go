package isolation_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/isolation"
)

func TestProtectedHostPathDeclarations(t *testing.T) {
	for _, path := range []string{"~/.adapter", "~/Library/Application Support/Adapter", "~/.csm/other"} {
		if err := isolation.ValidateProtectedHostPaths([]string{path}); err != nil {
			t.Errorf("ValidateProtectedHostPaths(%q) = %v", path, err)
		}
	}
	for _, path := range []string{
		"", "~", "~/", "~/.csm", "~/.CSM", "/home/config", "config", "~somebody/config",
		"~/../config", "~/config/../data", "~/./config", "~/config//data", "~/config/",
		"~/config\\data", "~/config\x00data",
	} {
		if err := isolation.ValidateProtectedHostPaths([]string{path}); err == nil {
			t.Errorf("accepted protected host path %q", path)
		}
	}
	home := t.TempDir()
	got, err := isolation.ExpandProtectedHostPath(home, "~/.adapter/prefs")
	if err != nil || got != filepath.Join(home, ".adapter", "prefs") {
		t.Fatalf("expanded protected path = %q, %v", got, err)
	}
}

func TestIsolatedPathDisjointness(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	workspace := filepath.Join(base, "workspace")
	personal := filepath.Join(home, ".adapter", "config")
	if err := os.MkdirAll(personal, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{workspace, filepath.Join(home, ".csm")} {
		if err := isolation.EnsurePrivateDir(path); err != nil {
			t.Fatal(err)
		}
	}
	homeAlias := filepath.Join(base, "home-alias")
	privateAlias := filepath.Join(base, "config-alias")
	workspaceAlias := filepath.Join(base, "workspace-alias")
	symlink(t, home, homeAlias)
	symlink(t, personal, privateAlias)
	symlink(t, workspace, workspaceAlias)
	dangling := filepath.Join(base, "dangling")
	symlink(t, filepath.Join(base, "absent"), dangling)
	protected := []string{"~/.adapter/config", "~/.future/config"}
	for _, path := range []string{
		filepath.Join(home, ".csm", "auth", "sample"),
		filepath.Join(homeAlias, ".csm", "sessions", "env-001"),
		filepath.Join(base, "run", "executors", "sample"),
		filepath.Join(home, ".adapter", "sessions"),
	} {
		if err := isolation.ValidateIsolatedPath(path, home, protected, workspace); err != nil {
			t.Errorf("isolated path %q rejected: %v", path, err)
		}
	}
	for _, path := range []string{
		"", home, homeAlias, personal, filepath.Dir(personal), filepath.Join(personal, "child"),
		privateAlias, filepath.Join(privateAlias, "missing"), filepath.Join(home, ".future"),
		base, workspace, filepath.Join(workspaceAlias, "child"), filepath.Join(dangling, "child"),
	} {
		if err := isolation.ValidateIsolatedPath(path, home, protected, workspace); err == nil {
			t.Errorf("accepted overlapping or unresolved isolated path %q", path)
		}
	}
}

func TestPrivateFileAndDirectoryHelpers(t *testing.T) {
	base := t.TempDir()
	private := filepath.Join(base, "private")
	for range 2 {
		if err := isolation.EnsurePrivateDir(private); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Lstat(private)
	if err != nil || info.Mode() != os.ModeDir|0o700 {
		t.Fatalf("private directory = %v, %v", info, err)
	}
	directoryAlias := filepath.Join(base, "dir-alias")
	symlink(t, private, directoryAlias)
	public := filepath.Join(base, "public")
	if err := os.Mkdir(public, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(public, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", directoryAlias, directoryAlias + string(filepath.Separator), public} {
		if err := isolation.EnsurePrivateDir(path); err == nil {
			t.Errorf("accepted non-private directory %q", path)
		}
	}

	source := filepath.Join(base, "source")
	write(t, source, "test credential")
	destination := filepath.Join(private, "copy")
	if err := isolation.CopyPrivateFile(source, destination); err != nil {
		t.Fatal(err)
	}
	info, err = os.Lstat(destination)
	if err != nil || info.Mode() != 0o600 {
		t.Fatalf("copied file = %v, %v", info, err)
	}
	file, err := isolation.OpenNoFollowRegular(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if data, err := io.ReadAll(file); err != nil || string(data) != "test credential" {
		t.Fatalf("copied file contents = %q, %v", data, err)
	}
	if err := isolation.CopyPrivateFile(source, destination); !errors.Is(err, os.ErrExist) {
		t.Fatalf("copy over existing file = %v", err)
	}
	alias := filepath.Join(base, "alias")
	symlink(t, source, alias)
	if err := isolation.CopyPrivateFile(source, alias); !errors.Is(err, os.ErrExist) {
		t.Fatalf("copy through symlink = %v", err)
	}
	hardLink := filepath.Join(base, "hardlink")
	if err := os.Link(source, hardLink); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(base, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(base, "missing")
	for _, path := range []string{source, alias, hardLink, fifo, private, missing} {
		if opened, err := isolation.OpenNoFollowRegular(path); err == nil {
			opened.Close()
			t.Errorf("opened unsafe file %q", path)
		}
		if err := isolation.CopyPrivateFile(path, missing); err == nil {
			t.Errorf("copied unsafe file %q", path)
		}
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed copies created destination: %v", err)
	}
}

func TestEnvironmentNames(t *testing.T) {
	for _, name := range []string{"PATH", "home", "TMPDIR", "SHELL", "BASH_ENV", "LD_PRELOAD", "dyld_insert_libraries", "CSM_KEY", "XDG_CONFIG_HOME", "ADAPTER_KEY", "X=Y", "foo\nbar", ""} {
		if err := isolation.ValidateEnvVar(name, "XDG_CONFIG_HOME", "adapter_key"); err == nil {
			t.Errorf("allowed reserved or invalid env var %q", name)
		}
	}
	for _, name := range []string{"LANG", "XDG_DATA_DIRS", "MCP_TOKEN_1", "_NAME"} {
		if err := isolation.ValidateEnvVar(name); err != nil {
			t.Errorf("rejected env var %q: %v", name, err)
		}
	}
}

func TestExtractSecretValuesAndRedactLaunchEnv(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "auth.json")
	write(t, jsonPath, `{"provider":{"token":"auth-token","nested":["nested-value",{"refresh":"refresh-token"}]},"alias":"auth-token","unset":"","number":42}`)
	values, err := isolation.ExtractSecretValues(jsonPath)
	want := []string{"auth-token", "nested-value", "refresh-token"}
	if err != nil || !reflect.DeepEqual(values, want) {
		t.Fatalf("JSON secrets = %q, %v, want %q", values, err, want)
	}
	redactor, err := executor.NewLaunchRedactor(map[string]string{"LABEL": "launch-secret", "PIN": "713892"}, jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := redactor.String("auth-token nested-value refresh-token launch-secret LABEL"); got != "[REDACTED] [REDACTED] [REDACTED] [REDACTED] LABEL" {
		t.Fatalf("redacted output = %q", got)
	}
	out := redactor.AgentOutput(executor.AgentOutput{Structured: []byte(`{"pin":713892}`)})
	if got := string(out.Structured); got != `{"pin":"[REDACTED]"}` {
		t.Fatalf("redacted structured output = %q", got)
	}

	dotenv := filepath.Join(dir, ".env")
	write(t, dotenv, "# comment\r\nexport KEY='quoted # token'\r\nOTHER=\"first\\nsecond\" # comment\nIDENTITY=one two\t# comment\nEMPTY=\nLITERAL=${NO_EXPANSION}\n")
	values, err = isolation.ExtractSecretValues(dotenv)
	want = []string{"${NO_EXPANSION}", "first\nsecond", "one two", "quoted # token"}
	if err != nil || !reflect.DeepEqual(values, want) {
		t.Fatalf("dotenv secrets = %q, %v, want %q", values, err, want)
	}
	for _, contents := range []string{
		`{"a":"hidden-value","a":"duplicate"}`,
		`{"a":"hidden-value"} {"b":"trailing"}`,
		`{"a":"hidden-value"`,
		strings.Repeat("hidden-value", 256<<10),
	} {
		write(t, jsonPath, contents)
		values, err := isolation.ExtractSecretValues(jsonPath)
		if err == nil || strings.Contains(err.Error(), "hidden-value") || len(values) != 0 {
			t.Fatalf("invalid credential file produced values or leaked contents: %q, %v", values, err)
		}
	}
	var many strings.Builder
	for i := range 2000 {
		many.WriteString("KEY=" + strconv.Itoa(i) + "\n")
	}
	write(t, dotenv, many.String())
	if _, err := isolation.ExtractSecretValues(dotenv); err == nil {
		t.Fatal("accepted an excessive number of dotenv values")
	}
	write(t, dotenv, "KEY=\"unclosed secret\n")
	if _, err := isolation.ExtractSecretValues(dotenv); err == nil || strings.Contains(err.Error(), "unclosed secret") {
		t.Fatalf("invalid quoted value = %v", err)
	}
}

func TestSnapshotPathsScopedChanges(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	config := filepath.Join(home, ".adapter")
	if err := isolation.EnsurePrivateDir(config); err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(config, "auth.json")
	settings := filepath.Join(config, "settings.json")
	removed := filepath.Join(config, "old")
	newFile := filepath.Join(config, "new")
	missing := filepath.Join(home, ".second-adapter")
	link := filepath.Join(config, "alias")
	outside := filepath.Join(home, "outside")
	for _, path := range []string{auth, settings, removed, outside} {
		write(t, path, "initial")
	}
	symlink(t, outside, link)
	paths := []string{config, settings, missing}
	before, err := isolation.SnapshotPaths(paths, []string{auth}, 6)
	if err != nil {
		t.Fatal(err)
	}
	write(t, outside, "other personal data")
	unchanged, err := isolation.SnapshotPaths(paths, []string{auth}, 6)
	if err != nil {
		t.Fatal(err)
	}
	if diff := isolation.DiffSnapshots(before, unchanged); len(diff.Unexpected)+len(diff.Exempt) != 0 {
		t.Fatalf("hashed beyond protected paths: %+v", diff)
	}

	for _, path := range []string{auth, settings, missing, newFile} {
		write(t, path, "updated")
	}
	if err := os.Remove(removed); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	symlink(t, settings, link)
	after, err := isolation.SnapshotPaths(paths, []string{auth}, 6)
	if err != nil {
		t.Fatal(err)
	}
	diff := isolation.DiffSnapshots(before, after)
	if !reflect.DeepEqual(diff.Unexpected, []string{link, newFile, removed, settings, missing}) || !reflect.DeepEqual(diff.Exempt, []string{auth}) {
		t.Fatalf("snapshot changes = %+v", diff)
	}
	withoutExemption, err := isolation.SnapshotPaths(paths, nil, 6)
	if err != nil {
		t.Fatal(err)
	}
	diff = isolation.DiffSnapshots(before, withoutExemption)
	if len(diff.Exempt) != 0 || len(diff.Unexpected) != 6 {
		t.Fatalf("snapshot exemption applied unilaterally: %+v", diff)
	}
	if _, err := isolation.SnapshotPaths(paths, nil, 5); err == nil {
		t.Fatal("snapshot ignored entry limit")
	}
	if _, err := isolation.SnapshotPaths([]string{home}, nil, 100); err == nil {
		t.Fatal("snapshot accepted whole home")
	}
	sparse := filepath.Join(config, "sparse")
	file, err := os.Create(sparse)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(file.Truncate(65<<20), file.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := isolation.SnapshotPaths([]string{sparse}, nil, 1); err == nil {
		t.Fatal("snapshot ignored byte limit")
	}
}

func TestIsolatedExecutionDirsAndPolicy(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	workspace := filepath.Join(base, "workspace")
	for _, path := range []string{home, workspace} {
		if err := isolation.EnsurePrivateDir(path); err != nil {
			t.Fatal(err)
		}
	}
	dirs := executor.ExecutionDirs{
		InstanceConfigDir: filepath.Join(base, "config"),
		SessionDataDir:    filepath.Join(base, "session"),
		StepArtifactDir:   filepath.Join(base, "step"),
	}
	if err := executor.ValidateExecutionDirsWithProtectedPaths(workspace, dirs, home, []string{"~/.adapter"}); err != nil {
		t.Fatal(err)
	}
	public := filepath.Join(base, "public")
	if err := os.Mkdir(public, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(public, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []executor.ExecutionDirs{
		{StepArtifactDir: dirs.StepArtifactDir, InstanceConfigDir: home},
		{StepArtifactDir: dirs.StepArtifactDir, SessionDataDir: filepath.Join(home, ".adapter")},
		{StepArtifactDir: filepath.Join(workspace, "step")},
		{StepArtifactDir: dirs.StepArtifactDir, SessionDataDir: workspace},
		{StepArtifactDir: dirs.StepArtifactDir, SessionDataDir: public},
		{StepArtifactDir: dirs.StepArtifactDir, SessionDataDir: dirs.InstanceConfigDir, InstanceConfigDir: dirs.InstanceConfigDir},
	} {
		err := executor.ValidateExecutionDirsWithProtectedPaths(workspace, invalid, home, []string{"~/.adapter"})
		var executionErr *executor.ExecutionError
		if !errors.As(err, &executionErr) || executionErr.Kind != executor.FailureEnvError {
			t.Errorf("invalid execution dirs %+v = %v", invalid, err)
		}
	}

	for _, req := range []executor.ExecuteRequest{
		{SystemInstruction: "instruction"},
		{Resources: executor.ManagedResources{InstructionsFile: "instructions.md"}},
		{Resources: executor.ManagedResources{InstructionsDigest: "digest"}},
		{Resources: executor.ManagedResources{RulesDir: "rules"}},
		{Resources: executor.ManagedResources{RuleDigests: map[string]string{"rule.md": "digest"}}},
		{Resources: executor.ManagedResources{SkillsDir: "skills"}},
		{Resources: executor.ManagedResources{MCPFile: "mcp.json"}},
	} {
		err := executor.ValidateExecutionPolicy(executor.Capabilities{}, req)
		var executionErr *executor.ExecutionError
		if !errors.As(err, &executionErr) || executionErr.Kind != executor.FailurePolicyUnsupported {
			t.Errorf("unsupported execution request %+v = %v", req, err)
		}
		caps := executor.Capabilities{SystemInstruction: true, ManagedRules: true, ManagedSkills: true, ManagedMCP: true}
		if err := executor.ValidateExecutionPolicy(caps, req); err != nil {
			t.Errorf("supported execution request %+v rejected: %v", req, err)
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}
