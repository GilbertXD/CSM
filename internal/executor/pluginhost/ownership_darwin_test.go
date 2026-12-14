package pluginhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

// Verify both processes under the real CEPP control and execution launchers.
// A writable synthetic credential makes denial observable without comparing a
// live account directory that may have unrelated concurrent writers.
func TestHostSandboxProtectsCredentialsAcrossProcesses(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".codex")
	must(t, os.Mkdir(root, 0o700))
	source := filepath.Join(root, "auth.json")
	const original = `{"token":"fixture-only-secret"}`
	must(t, os.WriteFile(source, []byte(original), 0o600))

	meta := hostFixtureMetadata()
	meta.AuthContract = cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthFile}}
	meta.EnvironmentContract.SandboxOwner = cepp.SandboxHost
	meta.EnvironmentContract.ProtectedHostPaths = []string{"~/.codex"}
	meta.EnvironmentContract.AuthStatePaths = []string{"~/.codex/auth.json"}
	meta.SecurityDefaults.SandboxMode = "workspace-write"

	req := fixtureRequest(t)
	req.Policy.SandboxMode = meta.SecurityDefaults.SandboxMode
	must(t, os.Symlink(root, filepath.Join(req.Workspace, "profile")))
	// Use literal scratch paths. Never redirect a write through inherited HOME.
	probe := "target=" + shellQuote(source) + `
test -s "$target" || exit 20
printf changed > "$target" && exit 21
/bin/sh -c 'printf changed > "$1"' tool "$target" && exit 22
/bin/sh -c 'printf permitted > "$TMPDIR/probe"' || exit 23
`
	execute := probe + "cd " + shellQuote(req.Workspace) + ` || exit 24
printf changed > profile/config.toml && exit 25
/bin/sh -c 'printf changed > profile/auth.json' && exit 26
/bin/sh -c 'printf permitted > output' || exit 27
`
	prereq := hostFixturePrerequisites(cepp.AuthFile, true)
	prereq.AuthFilePresent = true
	local := cepp.InspectLocalResult{AuthPrerequisites: prereq, EffectiveConfig: meta.DefaultConfig}
	reply := cepp.ExecuteRunResult{
		OK: new(true), ErrorDetail: cepp.ErrorDetail{Outcome: cepp.OutcomeCompleted, FailureKind: cepp.FailureNone},
		Output: &cepp.AgentOutput{Text: "fixture-only-secret"}, Reported: &cepp.ExecutionReport{SecurityBoundary: meta.SecurityDefaults},
	}
	reg, _ := installHostFixture(t, meta, hostFixtureReply(t, cepp.MethodInspectLocal, local, probe)+
		hostFixtureReply(t, cepp.MethodExecuteRun, reply, execute))
	ex, err := reg.Build(meta.DefaultConfig, registry.BuildOptions{Auth: registry.AuthSelector{Mode: registry.AuthFile, AuthSource: source}})
	must(t, err)
	result, err := ex.Execute(t.Context(), req)
	must(t, err)
	if !result.OK || result.Output == nil || result.Output.Text != "[REDACTED]" ||
		!strings.Contains(strings.Join(result.Observed.SecurityBoundary.Notes, " "), "loopback proxy ports") {
		t.Fatal("execution, redaction, or proxy disclosure failed")
	}
	for path, want := range map[string]string{source: original, filepath.Join(req.Workspace, "output"): "permitted"} {
		raw, err := os.ReadFile(path)
		must(t, err)
		if string(raw) != want {
			t.Fatalf("unexpected contents of %s", path)
		}
	}
	assertMissing(t, filepath.Join(root, "config.toml"))
}

func TestHostReadOnlyNarrowing(t *testing.T) {
	req := fixtureRequest(t)
	record := PluginRecord{}
	record.Manifest.EnvironmentContract.SandboxOwner = cepp.SandboxHost
	record.Manifest.SecurityDefaults.SandboxMode = "workspace-write"
	for _, readOnly := range []bool{false, true} {
		req.Policy.HostReadOnly = readOnly
		cmd, err := guardedCommand("/bin/sh", nil, record.executionScope(req))
		must(t, err)
		file := filepath.Join(req.Workspace, "output")
		cmd.Args = append(cmd.Args, "-c", `printf ok > "$1" || exit 2; printf ok > "$2"`, "test", filepath.Join(req.Dirs.StepArtifactDir, "receipt"), file)
		err = cmd.Run()
		if (err != nil) != readOnly {
			t.Fatalf("read-only %v: %v", readOnly, err)
		}
		if readOnly {
			assertMissing(t, file)
		} else {
			must(t, os.Remove(file))
		}
	}
}
