package isolation_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/GilbertXD/CSM/sdk/go/isolation"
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

func TestExtractSecretValues(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "auth.json")
	write(t, jsonPath, `{"provider":{"token":"auth-token","nested":["nested-value",{"refresh":"refresh-token"}]},"alias":"auth-token","unset":"","number":42}`)
	values, err := isolation.ExtractSecretValues(jsonPath)
	want := []string{"auth-token", "nested-value", "refresh-token"}
	if err != nil || !reflect.DeepEqual(values, want) {
		t.Fatalf("JSON secrets = %q, %v, want %q", values, err, want)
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

func TestExtractSecretValuesWithOptions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	write(t, path, `{
		"auth_mode":"device", "id_token":"root-token", "tokens.id_token":"literal-dot-token",
		"tokens":{"id_token":"nested-token","auth_mode":"auth-mode-secret","refresh_token":"refresh-secret"},
		"entries":[{"name":"first-name","token":"first-token"},{"name":"second-name"}],
		"secrets":["shared-value"],"label":"shared-value"
	}`)
	all, err := isolation.ExtractSecretValues(path)
	want := []string{"auth-mode-secret", "device", "first-name", "first-token", "literal-dot-token", "nested-token", "refresh-secret", "root-token", "second-name", "shared-value"}
	if err != nil || !slices.Equal(all, want) {
		t.Fatalf("default extraction = %q, %v, want %q", all, err, want)
	}
	opts := isolation.SecretExtractOptions{ExcludeJSONPaths: []string{"auth_mode", "tokens.id_token", "entries.1.name", "entries", "label", "missing"}}
	values, err := isolation.ExtractSecretValuesWithOptions(path, opts)
	want = []string{"auth-mode-secret", "first-name", "first-token", "literal-dot-token", "refresh-secret", "root-token", "shared-value"}
	if err != nil || !slices.Equal(values, want) {
		t.Fatalf("explicit exclusions = %q, %v, want %q", values, err, want)
	}
	write(t, path, `["first","second"]`)
	values, err = isolation.ExtractSecretValuesWithOptions(path, isolation.SecretExtractOptions{ExcludeJSONPaths: []string{"0"}})
	if err != nil || !slices.Equal(values, []string{"second"}) {
		t.Fatalf("root array extraction = %q, %v", values, err)
	}
	write(t, path, `"root-secret"`)
	values, err = isolation.ExtractSecretValues(path)
	if err != nil || !slices.Equal(values, []string{"root-secret"}) {
		t.Fatalf("root string extraction = %q, %v", values, err)
	}
	dotenv := filepath.Join(dir, ".env")
	write(t, dotenv, "auth_mode=dotenv-secret\n")
	values, err = isolation.ExtractSecretValuesWithOptions(dotenv, opts)
	if err != nil || !slices.Equal(values, []string{"dotenv-secret"}) {
		t.Fatalf("dotenv values = %q, %v", values, err)
	}
}

func TestValidateSafeProxyEnvValue(t *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		for _, value := range []string{"http://proxy:7897", "https://proxy.example/", "socks5://127.0.0.1:1080", "socks5h://[::1]:1080"} {
			if err := isolation.ValidateSafeProxyEnvValue(name, value); !isolation.IsProxyEnvName(name) || err != nil {
				t.Errorf("rejected %s=%q: %v", name, value, err)
			}
		}
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		for _, value := range []string{"*", "localhost,127.0.0.1,.example.test,*.internal", "::1,[::1],[2001:db8::1]:443,local:80,10.0.0.0/8,fd00::/8"} {
			if err := isolation.ValidateSafeProxyEnvValue(name, value); !isolation.IsProxyEnvName(name) || err != nil {
				t.Errorf("rejected %s=%q: %v", name, value, err)
			}
		}
	}
	for _, value := range []string{
		"", "proxy:80", "ftp://proxy:80", "http:///", "http://:80", "http://proxy:", "http://proxy:65536", "http://proxy:0",
		"http://user:pass@proxy:80", "http://user@proxy", "http://@proxy", "http://proxy?token=secret", "http://proxy?",
		"http://proxy#secret", "http://proxy#", "http://proxy/secret", "http://proxy/%2f", "http://proxy\t", "http://proxy\u00a0",
		"http://::1:80", "http://[proxy]:80", "http://invalid..proxy",
	} {
		if err := isolation.ValidateSafeProxyEnvValue("HTTP_PROXY", value); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("unsafe proxy %q produced error %v", value, err)
		}
	}
	for _, value := range []string{"", "localhost,,example.test", " localhost", "localhost,\texample.test", "http://localhost", "user:secret@proxy", "localhost?token=secret", "localhost:secret", "[proxy]:80"} {
		if err := isolation.ValidateSafeProxyEnvValue("NO_PROXY", value); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("unsafe no_proxy %q produced error %v", value, err)
		}
	}
	for _, name := range []string{"PROXY", "Http_Proxy", "CUSTOM_HTTP_PROXY"} {
		if isolation.IsProxyEnvName(name) || isolation.ValidateSafeProxyEnvValue(name, "http://proxy") == nil {
			t.Errorf("recognized nonstandard proxy variable %q", name)
		}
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

func TestSnapshotPathsTieredCoverageAndChanges(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "protected")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	small, overBudget, authDir, large := filepath.Join(dir, "a-small"), filepath.Join(dir, "b-over-budget"),
		filepath.Join(dir, "c-auth"), filepath.Join(dir, "d-large")
	if err := os.Mkdir(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credential := filepath.Join(authDir, "credential")
	write(t, small, "small")
	write(t, overBudget, "small")
	write(t, credential, "credential over the file and total limits")
	file, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(file.Truncate(65<<20), file.Close()); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	symlink(t, "absent-target", link)
	paths := []string{small, dir}
	opts := isolation.TieredSnapshotOptions{MaxEntries: 7, MaxFileContentBytes: 8, MaxContentBytes: 5, AlwaysHashPaths: []string{authDir}}
	before, stats, err := isolation.SnapshotPathsTiered(paths, []string{authDir}, opts)
	want := isolation.TieredSnapshotStats{TotalEntries: 7, ContentHashedFiles: 2, MetadataOnlyFiles: 2}
	if err != nil || stats != want {
		t.Fatalf("tiered coverage = %+v, %v, want %+v", stats, err, want)
	}
	unchanged, _, err := isolation.SnapshotPathsTiered(paths, []string{authDir}, opts)
	if diff := isolation.DiffSnapshots(before, unchanged); err != nil || len(diff.Unexpected)+len(diff.Exempt) != 0 {
		t.Fatalf("unchanged tree differed: %+v, %v", diff, err)
	}
	// A same-size write with its mtime restored must still change the ctime.
	info, err := os.Stat(large)
	if err != nil {
		t.Fatal(err)
	}
	file, err = os.OpenFile(large, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteAt([]byte("changed"), 0)
	if err := errors.Join(err, file.Close(), os.Chtimes(large, info.ModTime(), info.ModTime())); err != nil {
		t.Fatal(err)
	}
	write(t, small, "other")
	write(t, credential, "changed credential")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	symlink(t, "other-missing-target", link)
	after, _, err := isolation.SnapshotPathsTiered(paths, []string{authDir}, opts)
	if diff := isolation.DiffSnapshots(before, after); err != nil || !slices.Equal(diff.Unexpected, []string{small, large, link}) ||
		!slices.Equal(diff.Exempt, []string{credential}) {
		t.Fatalf("tiered mutations = %+v, %v", diff, err)
	}
	if err := os.Remove(overBudget); err != nil {
		t.Fatal(err)
	}
	created := filepath.Join(dir, "new")
	write(t, created, "new file")
	changedTree, _, err := isolation.SnapshotPathsTiered(paths, []string{authDir}, opts)
	if diff := isolation.DiffSnapshots(after, changedTree); err != nil || !slices.Equal(diff.Unexpected, []string{overBudget, created}) {
		t.Fatalf("create/delete mutations = %+v, %v", diff, err)
	}
	opts.MaxEntries--
	if _, _, err := isolation.SnapshotPathsTiered(paths, nil, opts); !errors.Is(err, isolation.ErrSnapshotLimitExceeded) {
		t.Fatalf("entry limit = %v", err)
	}
}

func TestSnapshotPathsTieredDepthAndUnsupportedEntries(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "deep")
	deep := filepath.Join(root, strings.Repeat("d/", 129), "d")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	opts := isolation.TieredSnapshotOptions{MaxEntries: 1024}
	if _, _, err := isolation.SnapshotPathsTiered([]string{root}, nil, opts); !errors.Is(err, isolation.ErrSnapshotLimitExceeded) || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("depth limit = %v", err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := isolation.SnapshotPathsTiered([]string{fifo}, nil, opts); err == nil || errors.Is(err, isolation.ErrSnapshotLimitExceeded) {
		t.Fatalf("unsupported entry = %v", err)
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
