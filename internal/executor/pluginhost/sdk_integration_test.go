package pluginhost

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/GilbertXD/CSM/internal/executor/acceptance"
	"github.com/GilbertXD/CSM/internal/executor/contracttest"
)

func TestSDKReferenceHostAcceptanceAndRecovery(t *testing.T) {
	source := t.TempDir()
	must(t, os.Chmod(source, 0o700))
	binary := filepath.Join(source, "bin", "refplugin")
	must(t, os.Mkdir(filepath.Dir(binary), 0o700))
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./examples/refplugin")
	build.Dir = "../../../sdk/go"
	build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build SDK plugin: %v\n%s", err, out)
	}
	manifest := exec.CommandContext(t.Context(), binary, "--write-manifest", filepath.Join(source, "plugin.json"))
	if runtime.GOOS == "windows" {
		// Copy the linker output into a private package with the SDK's NTFS ACL.
		source = filepath.Join(t.TempDir(), "refplugin")
		manifest = exec.CommandContext(t.Context(), binary, "--stage-package", source)
	}
	if out, err := manifest.CombinedOutput(); err != nil {
		t.Fatalf("write SDK plugin manifest: %v\n%s", err, out)
	}
	host := newTestStore(t)
	record, err := host.Install(t.Context(), source)
	must(t, err)
	reg := host.Registration(record)
	t.Run("controlled offline acceptance", func(t *testing.T) {
		const envName = "REFPLUGIN_TOKEN"
		t.Setenv(envName, "controlled-sdk-credential-fixture")
		report := contracttest.RunEnvironment(t, acceptance.Request{Registration: reg, Workspace: t.TempDir(), RedactionEnv: envName})
		if t.Failed() {
			for _, gate := range report.Gates {
				t.Logf("%s host observations: %+v", gate.ID, gate.HostObserved)
			}
		}
	})
	testForcedKill(t, reg)
}
