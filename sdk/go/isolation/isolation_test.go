package isolation_test

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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

func TestExtractSecretValuesYAML(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "credentials.yaml")
	write(t, yamlPath, `---
version: 1
provider: generic-cloud
endpoint: https://api.example.com
enabled: true
refs:
  SERVICE_API_KEY: "sk-live-secret-123456"
  HTTP_PROXY: "http://127.0.0.1:7897"
records:
  account/default:
    kind: grant
    payload:
      version: 1
      issuer: https://auth.example.com
      id: device-1234
      token: 'acct-bearer-token-xyz'
      refresh_token: "refresh-secret-999"
  session/browser:
    kind: grant
    payload:
      secret: browser-secret-value
items:
  - name: primary
    api_key: "item-api-key-001"
pem_private_key: |
  -----BEGIN PRIVATE KEY-----
  secret-block-line
  -----END PRIVATE KEY-----
`)
	values, err := isolation.ExtractSecretValues(yamlPath)
	want := []string{
		"-----BEGIN PRIVATE KEY-----\nsecret-block-line\n-----END PRIVATE KEY-----",
		"acct-bearer-token-xyz",
		"browser-secret-value",
		"item-api-key-001",
		"refresh-secret-999",
		"sk-live-secret-123456",
	}
	if err != nil || !slices.Equal(values, want) {
		t.Fatalf("YAML secrets = %q, %v, want %q", values, err, want)
	}

	// Explicit path exclusion applies to YAML paths as well.
	excluded, err := isolation.ExtractSecretValuesWithOptions(yamlPath, isolation.SecretExtractOptions{
		ExcludeJSONPaths: []string{"records.session/browser.payload.secret", "items.0.api_key"},
	})
	if err != nil {
		t.Fatalf("YAML with exclusions failed: %v", err)
	}
	if slices.Contains(excluded, "browser-secret-value") || slices.Contains(excluded, "item-api-key-001") {
		t.Fatalf("excluded YAML paths were still returned: %q", excluded)
	}
	if !slices.Contains(excluded, "acct-bearer-token-xyz") {
		t.Fatalf("expected non-excluded token to remain: %q", excluded)
	}

	// Reject malformed or unsafe YAML without leaking file contents.
	for _, bad := range []string{
		"token: \"unclosed-hidden-secret\n",
		"token: 'unclosed-hidden-secret\n",
		"token: first-hidden-secret\ntoken: dup-hidden-secret\n",
		"\ttoken: tab-hidden-secret\n",
		"token: &anchor hidden-secret\n",
		"token: *alias\n",
		"token: !!js hidden-secret\n",
	} {
		write(t, yamlPath, bad)
		got, err := isolation.ExtractSecretValues(yamlPath)
		if err == nil || strings.Contains(err.Error(), "hidden-secret") || len(got) != 0 {
			t.Fatalf("invalid YAML %q produced values or leaked contents: %q, %v", bad, got, err)
		}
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

func TestSnapshotPathsTieredDepthLimit(t *testing.T) {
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
}

func TestSnapshotPathsTieredSpecialEntries(t *testing.T) {
	for _, name := range []string{"socket", "fifo"} {
		t.Run(name, func(t *testing.T) {
			base := shortSnapshotTempDir(t)
			dir := filepath.Join(base, "tree")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, name)
			var listeners []*net.UnixListener
			create := func() {
				if name == "socket" {
					listeners = append(listeners, listenSnapshotSocket(t, path))
				} else if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			paths := []string{dir}
			opts := isolation.TieredSnapshotOptions{MaxEntries: 2}
			capture := func(special int) isolation.Snapshot {
				t.Helper()
				snapshot, stats, err := isolation.SnapshotPathsTiered(paths, nil, opts)
				if want := (isolation.TieredSnapshotStats{TotalEntries: 1 + special, SpecialMetadataEntries: special}); err != nil || stats != want {
					t.Fatalf("special snapshot coverage = %+v, %v, want %+v", stats, err, want)
				}
				return snapshot
			}
			checkDiff := func(before, after isolation.Snapshot, want ...string) {
				t.Helper()
				diff := isolation.DiffSnapshots(before, after)
				if !slices.Equal(diff.Unexpected, want) || len(diff.Exempt) != 0 {
					t.Fatalf("snapshot diff = %+v, want %v", diff, want)
				}
			}

			empty := capture(0)
			create()
			before := capture(1)
			checkDiff(empty, before, path)
			checkDiff(before, capture(1))
			for _, required := range []string{dir, path} {
				requiredOpts := opts
				requiredOpts.AlwaysHashPaths = []string{required}
				_, _, err := isolation.SnapshotPathsTiered(paths, nil, requiredOpts)
				if err == nil || !strings.Contains(err.Error(), "unsupported file type in required content-hashed path") {
					t.Fatalf("required content path %q accepted a special entry: %v", required, err)
				}
			}
			if _, err := isolation.SnapshotPaths(paths, nil, 2); err == nil || !strings.Contains(err.Error(), "unsupported file type in snapshot") {
				t.Fatalf("non-tiered snapshot accepted a special entry: %v", err)
			}

			original, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, original.Mode().Perm()^0o100); err != nil {
				t.Fatal(err)
			}
			changedMode := capture(1)
			checkDiff(before, changedMode, path)
			if err := os.Chmod(path, original.Mode().Perm()); err != nil {
				t.Fatal(err)
			}
			beforeReplacement := capture(1)
			if name == "socket" {
				// Keep the original listener active after unlinking the path.
				err = os.Remove(path)
			} else {
				// Keep the original inode allocated so it cannot be reused.
				err = os.Rename(path, filepath.Join(base, "original-fifo"))
			}
			if err != nil {
				t.Fatal(err)
			}
			checkDiff(beforeReplacement, capture(0), path)
			create()
			replacement, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			if os.SameFile(original, replacement) || original.Mode() != replacement.Mode() {
				t.Fatalf("replacement must have a different inode and the same mode")
			}
			replaced := capture(1)
			checkDiff(beforeReplacement, replaced, path)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if name == "socket" {
				write(t, path, "regular file")
			} else {
				symlink(t, "missing-target", path)
			}
			after, stats, err := isolation.SnapshotPathsTiered(paths, nil, opts)
			if err != nil || stats.TotalEntries != 2 || stats.SpecialMetadataEntries != 0 {
				t.Fatalf("replacement snapshot coverage = %+v, %v", stats, err)
			}
			checkDiff(replaced, after, path)
			for _, listener := range listeners {
				if err := listener.SetDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
					t.Fatal(err)
				}
				conn, err := listener.AcceptUnix()
				if err == nil {
					conn.Close()
					t.Fatal("snapshot connected to the socket")
				}
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("checking for a socket connection: %v", err)
				}
			}
		})
	}
}

func TestSnapshotPathsTieredUnreadableEntries(t *testing.T) {
	if os.Geteuid() == 0 {
		runPermissionTestAsNonRoot(t)
		return
	}
	for _, kind := range []string{"file", "directory"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, kind)
			if kind == "directory" {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				write(t, path, "oversized for content hashing")
			}
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(path, 0o700); err != nil {
					t.Error(err)
				}
			})
			_, _, err := isolation.SnapshotPathsTiered([]string{dir}, nil, isolation.TieredSnapshotOptions{MaxEntries: 2})
			if !errors.Is(err, os.ErrPermission) || errors.Is(err, isolation.ErrSnapshotLimitExceeded) ||
				errors.Is(err, isolation.ErrSnapshotConcurrentMutation) {
				t.Fatalf("unreadable entry error = %v", err)
			}
		})
	}
}

// Root can read mode-0000 entries. Run the same assertions with ordinary
// filesystem permissions in a child process when the test runner is root.
func runPermissionTestAsNonRoot(t *testing.T) {
	t.Helper()
	const unprivilegedID = 65534
	base, err := os.MkdirTemp("/tmp", "csm-permission-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(base); err != nil {
			t.Error(err)
		}
	})
	// The test binary and its parent Go build directories may be private to root.
	if err := os.Chmod(base, 0o711); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(base, "scratch")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(scratch, unprivilegedID, unprivilegedID); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(base, "permission.test")
	if err := os.WriteFile(child, binary, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), child, "-test.v", "-test.run="+t.Name())
	cmd.Dir, cmd.Env = scratch, []string{"HOME=" + scratch, "TMPDIR=" + scratch}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: unprivilegedID, Gid: unprivilegedID}}
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "=== RUN   "+t.Name()+"\n") {
		t.Fatalf("run permission test as uid %d: %v\n%s", unprivilegedID, err, output)
	}
}

func TestSnapshotPathsConcurrentDisappearance(t *testing.T) {
	dir := t.TempDir()
	for i := range 128 {
		write(t, filepath.Join(dir, fmt.Sprintf("stable-%03d", i)), "stable")
	}
	path := filepath.Join(dir, "volatile")
	write(t, path, "volatile")
	moved := filepath.Join(t.TempDir(), "volatile")
	stop, started := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		if err := os.Rename(path, moved); err != nil {
			close(started)
			done <- err
			return
		}
		close(started)
		for {
			if err := os.Rename(moved, path); err != nil {
				done <- err
				return
			}
			if err := os.Rename(path, moved); err != nil {
				done <- err
				return
			}
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
		}
	}()
	defer func() {
		close(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	<-started
	paths := []string{dir}
	for _, tiered := range []bool{true, false} {
		var mutation error
		for range 10 {
			if tiered {
				_, _, mutation = isolation.SnapshotPathsTiered(paths, nil, isolation.TieredSnapshotOptions{MaxEntries: 130})
			} else {
				_, mutation = isolation.SnapshotPaths(paths, nil, 130)
			}
			if mutation != nil {
				break
			}
		}
		if !errors.Is(mutation, isolation.ErrSnapshotConcurrentMutation) {
			t.Errorf("concurrent disappearance with tiered=%t: %v", tiered, mutation)
		}
	}
}

func TestSnapshotPathsTieredLargeMixedTree(t *testing.T) {
	t.Run("fifo", func(t *testing.T) {
		checkSnapshotPathsTieredLargeMixedTree(t, false)
	})
	t.Run("socket", func(t *testing.T) {
		checkSnapshotPathsTieredLargeMixedTree(t, true)
	})
}

func checkSnapshotPathsTieredLargeMixedTree(t *testing.T, withSocket bool) {
	t.Helper()
	dir := shortSnapshotTempDir(t)
	const smallFiles = 1100
	for i := range smallFiles {
		write(t, filepath.Join(dir, fmt.Sprintf("small-%04d", i)), "data")
	}
	sparse := filepath.Join(dir, "sparse")
	for _, path := range []string{sparse, filepath.Join(dir, "large")} {
		write(t, path, "initial bytes")
		if err := os.Truncate(path, 72<<20); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "link")
	symlink(t, "sparse", link)
	symlink(t, "missing-target", filepath.Join(dir, "dangling"))
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	want := isolation.TieredSnapshotStats{TotalEntries: smallFiles + 6, ContentHashedFiles: smallFiles, MetadataOnlyFiles: 2, SpecialMetadataEntries: 1}
	if withSocket {
		listenSnapshotSocket(t, filepath.Join(dir, "socket"))
		want.TotalEntries++
		want.SpecialMetadataEntries++
	}
	opts := isolation.TieredSnapshotOptions{MaxEntries: want.TotalEntries, MaxFileContentBytes: 256 << 10, MaxContentBytes: 64 << 20}
	before, stats, err := isolation.SnapshotPathsTiered([]string{dir}, nil, opts)
	if err != nil || stats != want {
		t.Fatalf("mixed tree coverage = %+v, %v, want %+v", stats, err, want)
	}
	small := filepath.Join(dir, "small-0000")
	write(t, small, "edit")
	if err := os.Chmod(sparse, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Remove(link), os.Remove(fifo)); err != nil {
		t.Fatal(err)
	}
	symlink(t, "large", link)
	want.TotalEntries--
	want.SpecialMetadataEntries--
	after, stats, err := isolation.SnapshotPathsTiered([]string{dir}, nil, opts)
	if err != nil || stats != want {
		t.Fatalf("updated mixed tree coverage = %+v, %v, want %+v", stats, err, want)
	}
	if diff := isolation.DiffSnapshots(before, after); !slices.Equal(diff.Unexpected, []string{fifo, link, small, sparse}) || len(diff.Exempt) != 0 {
		t.Fatalf("mixed tree diff = %+v", diff)
	}
}

func shortSnapshotTempDir(t *testing.T) string {
	t.Helper()
	// Unix-domain addresses have a short path limit on some hosts.
	dir, err := os.MkdirTemp("/tmp", "csm-snapshot-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func listenSnapshotSocket(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	socket := listener.(*net.UnixListener)
	socket.SetUnlinkOnClose(false)
	t.Cleanup(func() {
		if err := socket.Close(); err != nil {
			t.Error(err)
		}
	})
	return socket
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
