package pluginhost

import (
	"os"
	"path/filepath"
	"testing"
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
	m.EnvironmentContract.ConfigRedirectEnvVars = []string{"CODEX_HOME"}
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
