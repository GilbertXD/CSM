package pluginhost

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

func TestReadOnlyHomeIncludesControlAndDescendants(t *testing.T) {
	for _, link := range []bool{false, true} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		root := filepath.Join(home, ".codex")
		if link {
			must(t, os.Symlink(t.TempDir(), root))
		} else {
			must(t, os.Mkdir(root, 0700))
		}
		path := filepath.Join(root, "config.toml")
		must(t, os.WriteFile(path, []byte("original"), 0600))
		meta := metadata("read-only", "1.0.0")
		pkg := filepath.Join(t.TempDir(), "package")
		script := `test "$(cat "$HOME/.codex/config.toml")" = original || exit 7
/bin/sh -c 'printf changed > "$HOME/.codex/config.toml"' && exit 8
/bin/sh -c 'touch "$HOME/.codex/new-file"' && exit 9
printf ok > "$HOME/sibling" || exit 10
`
		writePackage(t, pkg, meta, script+responseScript(t, meta))
		_, err := newTestStore(t).Install(t.Context(), pkg)
		must(t, err)
		data, err := os.ReadFile(path)
		must(t, err)
		if string(data) != "original" {
			t.Fatal("personal configuration changed")
		}
		assertMissing(t, filepath.Join(root, "new-file"))
		_, err = os.Stat(filepath.Join(home, "sibling"))
		must(t, err)
	}
}

func TestNestedSandboxFailsBeforeModelUse(t *testing.T) {
	m := hostFixtureMetadata()
	m.Capabilities.NativeSandbox = true
	m.SecurityDefaults.NativeSandboxEnforced = true
	m.EnvironmentContract.ConfigRedirectEnvVars = []string{"AGENT_HOME"}
	e := pluginExecutor{record: PluginRecord{Manifest: Manifest{PluginMetadata: m}}}
	probe, err := pluginCommand("/usr/bin/sandbox-exec", nil)
	must(t, err)
	probe.Args = append(probe.Args, "-p", "(version 1)(allow default)", "/usr/bin/true")
	if err := probe.Run(); err != nil {
		if err := e.record.CheckSandboxComposition(); err == nil {
			t.Fatal("incompatible native sandbox was accepted")
		}
	} else {
		must(t, e.record.CheckSandboxComposition())
	}
}

func TestHostWriteScope(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	outside := t.TempDir()
	workspace := t.TempDir()
	session := t.TempDir()
	step := t.TempDir()
	must(t, os.Mkdir(filepath.Join(home, ".codex"), 0700))
	must(t, os.Mkdir(filepath.Join(workspace, ".git"), 0700))
	must(t, os.Symlink(outside, filepath.Join(workspace, "outside")))
	must(t, os.Symlink(filepath.Join(home, ".codex"), filepath.Join(workspace, "personal")))
	for _, mode := range []string{"workspace-write", "read-only"} {
		m := hostFixtureMetadata()
		m.EnvironmentContract.SandboxOwner = cepp.SandboxHost
		m.SecurityDefaults.SandboxMode = mode
		r := PluginRecord{Manifest: Manifest{PluginMetadata: m}}
		req := executor.ExecuteRequest{Workspace: workspace, Dirs: executor.ExecutionDirs{SessionDataDir: session, StepArtifactDir: step}}
		cmd, err := guardedCommand("/bin/sh", nil, r.executionScope(req))
		must(t, err)
		cmd.Dir = workspace
		script := `
/usr/bin/touch "$1/log" "$2/state" || exit 21
/bin/sh -c 'touch personal/forbidden' && exit 22
/usr/bin/touch outside/forbidden && exit 23
/usr/bin/touch .git/forbidden && exit 24
if /usr/bin/touch "$3"; then test "$3" = workspace-write; else test "$3" = read-only; fi
`
		cmd.Args = append(cmd.Args, "-c", script, "test", step, session, mode)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", mode, err, b)
		}
	}
	for _, path := range []string{filepath.Join(home, ".codex", "forbidden"), filepath.Join(outside, "forbidden"), filepath.Join(workspace, ".git", "forbidden"), filepath.Join(workspace, "read-only")} {
		assertMissing(t, path)
	}
	for _, path := range []string{filepath.Join(workspace, "workspace-write"), filepath.Join(session, "state"), filepath.Join(step, "log")} {
		_, err := os.Stat(path)
		must(t, err)
	}
}

func TestHostNetworkScope(t *testing.T) {
	if target := os.Getenv("CSM_TEST_NETWORK_SCOPE"); target != "" {
		for i, addr := range strings.Split(target, ",") {
			c, err := net.DialTimeout("tcp4", addr, time.Second)
			if c != nil {
				c.Close()
			}
			if (err == nil) != (i == 0) {
				t.Fatalf("connection %d: %v", i, err)
			}
		}
		return
	}
	var endpoints []string
	for range 2 {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		must(t, err)
		defer l.Close()
		endpoints = append(endpoints, l.Addr().String())
	}
	path, err := os.Executable()
	must(t, err)
	scope := &hostScope{proxyEnv: map[string]string{"HTTPS_PROXY": "http://" + endpoints[0]}}
	if testing.CoverMode() != "" {
		// The instrumented child creates its own coverage directory on exit.
		dir := t.TempDir()
		scope.writes = []string{dir}
		t.Setenv("TMPDIR", dir)
		t.Setenv("GOCOVERDIR", dir)
	}
	cmd, err := guardedCommand(path, nil, scope)
	must(t, err)
	cmd.Args = append(cmd.Args, "-test.run=^TestHostNetworkScope$")
	cmd.Env = append(os.Environ(), "CSM_TEST_NETWORK_SCOPE="+strings.Join(endpoints, ","))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	scope.proxyEnv["HTTPS_PROXY"] = "https://example.invalid:443"
	if _, err := guardedCommand(path, nil, scope); err == nil {
		t.Fatal("remote proxy widened network policy")
	}
}

func TestDeclaredHomeBlocksAdapterAndTarget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	target := t.TempDir()
	must(t, os.Symlink(target, filepath.Join(home, ".linked")))
	must(t, os.Mkdir(filepath.Join(home, ".fixture"), 0700))
	must(t, os.WriteFile(filepath.Join(home, ".fixture", "credentials"), []byte("synthetic-token"), 0600))
	meta := hostFixtureMetadata()
	meta.DefaultConfig = metadata(meta.Name, meta.PluginVersion).DefaultConfig
	meta.EnvironmentContract.ProtectedHostPaths = []string{"~/.fixture", "~/.linked/not-created"}
	meta.EnvironmentContract.AuthStatePaths = []string{"~/.fixture/credentials"}
	meta.AuthContract = cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthFile}, DefaultAuthFileHint: "~/.fixture/credentials", SupportsNativeAuthRefresh: true}
	script := `test "$(cat "$HOME/.fixture/credentials")" = synthetic-token || exit 7
(printf changed > "$HOME/.fixture/credentials") && exit 8
/bin/sh -c 'touch "$HOME/.fixture/foreign"' && exit 9
/bin/sh -c 'mkdir "$HOME/.linked/not-created"' && exit 10
printf ok > "$HOME/sibling" || exit 11
`
	pkg := filepath.Join(t.TempDir(), "pkg")
	writePackage(t, pkg, meta, script+responseScript(t, meta))
	_, err := newTestStore(t).Install(t.Context(), pkg)
	must(t, err)
	data, err := os.ReadFile(filepath.Join(home, ".fixture", "credentials"))
	must(t, err)
	if string(data) != "synthetic-token" {
		t.Fatal("adapter altered protected credentials")
	}
	assertMissing(t, filepath.Join(home, ".fixture", "foreign"))
	assertMissing(t, filepath.Join(target, "not-created"))
	_, err = os.Stat(filepath.Join(home, "sibling"))
	must(t, err)
}

func TestDeclaredHomeRefreshIsScopedToAuthorizedExecution(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	must(t, os.Mkdir(filepath.Join(home, ".fixture"), 0700))
	creds := filepath.Join(home, ".fixture", "token")
	must(t, os.WriteFile(creds, []byte("synthetic"), 0600))
	meta := hostFixtureMetadata()
	meta.EnvironmentContract.AuthStatePaths = []string{"~/.fixture/token"}
	meta.AuthContract = cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthFile}, SupportsNativeAuthRefresh: true}
	e := pluginExecutor{record: PluginRecord{Manifest: Manifest{PluginMetadata: meta}}}
	e.opts.Auth.Mode = cepp.AuthFile
	e.opts.Auth.AuthSource = creds
	for _, authorized := range []bool{false, true} {
		e.opts.Auth.AllowNativeAuthRefresh = authorized
		cmd, err := e.executionProtection().command("/bin/sh", nil)
		must(t, err)
		cmd.Args = append(cmd.Args, "-c", `
 (printf changed > "$HOME/.fixture/preferences") && exit 22
 if /bin/sh -c 'printf refreshed > "$HOME/.fixture/token"'; then test "$1" = true; else test "$1" = false; fi
 `, "test", strconv.FormatBool(authorized))
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("refresh %v: %v %s", authorized, err, b)
		}
		data, err := os.ReadFile(creds)
		must(t, err)
		if (string(data) == "refreshed") != authorized {
			t.Fatal("authorization mismatch")
		}
	}
	assertMissing(t, filepath.Join(home, ".fixture", "preferences"))
	must(t, os.Remove(creds))
	must(t, os.Symlink("other", creds))
	if _, err := e.executionProtection().command("/bin/sh", nil); err == nil {
		t.Fatal("unsafe auth state redirect was accepted")
	}
}
