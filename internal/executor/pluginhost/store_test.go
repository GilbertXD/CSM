package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

func metadata(name, version string) cepp.PluginMetadata {
	return cepp.PluginMetadata{
		Name: name, PluginVersion: version, ProtocolVersion: cepp.ProtocolVersion, Summary: "store test plugin",
		Simulated: true, VersionSupport: cepp.VersionSupport{VerifiedVersions: []string{"1.0.0"}},
		AuthContract: cepp.AuthContract{SupportedModes: []cepp.AuthMode{cepp.AuthNone}},
		EnvironmentContract: cepp.EnvironmentContract{StandardProfile: cepp.StandardEnvironmentProfile,
			Mechanism: cepp.IsolationBuiltinSimulated, ProtectedHostPaths: []string{}},
		ConfigSchema: map[string]string{"number": "number"}, DefaultConfig: json.RawMessage(`{"number":1e999999,"other":9007199254740993}`),
		UnsupportedPolicies: []string{},
	}
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func responseScript(t *testing.T, meta cepp.PluginMetadata) string {
	t.Helper()
	meta.DefaultConfig = json.RawMessage("{\n\t\"other\":9007199254740993,\"number\":1e999999\n}")
	reply, err := cepp.EncodeResultFor(1, cepp.MethodHandshake, meta)
	if err != nil {
		t.Fatal(err)
	}
	return "IFS= read -r request\n" +
		"case \"$request\" in *plugin/handshake*" + cepp.ProtocolVersion + "*) ;; *) exit 12;; esac\n" +
		"test -z \"${CEPP_TEST_TOKEN+x}\" || exit 13\n" +
		"printf %s " + shellQuote(string(reply)) + "\n"
}

func writePackage(t *testing.T, dir string, meta cepp.PluginMetadata, body string) Manifest {
	t.Helper()
	const entry = "bin/nested/entry"
	binary := []byte("#!/bin/sh\n" + body)
	if err := os.MkdirAll(filepath.Join(dir, "bin", "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, entry), binary, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{SchemaVersion: manifestVersion, PluginMetadata: meta, Entry: entry, EntrySHA256: fmt.Sprintf("%x", sha256.Sum256(binary))}
	data, err := jsonv2.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, manifestFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return manifest
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(filepath.Join(t.TempDir(), "plugins"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func inactive(string) (string, bool, error) { return "", false, nil }

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected %s to be absent, got %v", path, err)
	}
}

func assertCleanStore(t *testing.T, s *Store) {
	t.Helper()
	entries, err := os.ReadDir(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stagingPrefix) || strings.HasPrefix(e.Name(), backupPrefix) {
			t.Errorf("unexpected transaction directory %s", e.Name())
		}
	}
}

func TestStoreResolution(t *testing.T) {
	base := t.TempDir()
	envDir := filepath.Join(base, "env")
	t.Setenv("CSM_PLUGINS_DIR", envDir)
	store, err := New("")
	if err != nil || store.Dir() != envDir {
		t.Fatalf("env resolution = %v, %v", store, err)
	}
	flagDir := filepath.Join(base, "flag")
	store, err = New(flagDir)
	if err != nil || store.Dir() != flagDir {
		t.Fatalf("explicit resolution = %v, %v", store, err)
	}
	t.Setenv("CSM_PLUGINS_DIR", "")
	t.Setenv("HOME", base)
	store, err = New("")
	if err != nil || store.Dir() != filepath.Join(base, ".csm", "plugins") {
		t.Fatalf("default resolution = %v, %v", store, err)
	}
	plugins, diagnostics, err := store.Discover(t.Context())
	if err != nil || len(plugins) != 0 || len(diagnostics) != 0 {
		t.Fatalf("absent store discovery = %v, %v, %v", plugins, diagnostics, err)
	}
	assertMissing(t, store.Dir())
}

func TestStoreLifecycle(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	t.Setenv("CEPP_TEST_TOKEN", "must-only-be-in-host")
	firstMeta := metadata("current", "1.0.0")
	first := filepath.Join(t.TempDir(), "package")
	want := writePackage(t, first, firstMeta, responseScript(t, firstMeta))
	installed, err := s.Install(ctx, first)
	if err != nil || installed.Manifest.EntrySHA256 != want.EntrySHA256 || len(installed.ManifestSHA256) != 64 ||
		installed.EntryPath != filepath.Join(s.Dir(), "current", want.Entry) {
		t.Fatalf("Install = %+v, %v", installed, err)
	}
	if _, err := s.Verify(ctx, "current"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Install(ctx, first); !errors.Is(err, ErrPluginExists) {
		t.Fatalf("duplicate install = %v", err)
	}
	secondMeta := metadata("current", "2.0.0")
	second := filepath.Join(t.TempDir(), "package")
	writePackage(t, second, secondMeta, responseScript(t, secondMeta))
	active := func(name string) (string, bool, error) {
		if name != "current" {
			t.Errorf("callback name = %q", name)
		}
		return "run-live", true, nil
	}
	var inUse *ErrPluginInUse
	if _, err := s.Upgrade(ctx, second, active); !errors.As(err, &inUse) || inUse.RunID != "run-live" {
		t.Fatalf("active upgrade = %v", err)
	}
	if err := s.Remove(ctx, "current", active); !errors.As(err, &inUse) || inUse.RunID != "run-live" {
		t.Fatalf("active removal = %v", err)
	}
	if err := s.Remove(ctx, "CURRENT", inactive); err == nil {
		t.Fatal("a differently spelled directory name bypassed the active run check")
	}
	if got, err := s.Inspect(ctx, "current"); err != nil || got.ManifestSHA256 != installed.ManifestSHA256 {
		t.Fatalf("current changed despite active run: %+v, %v", got, err)
	}
	upgraded, err := s.Upgrade(ctx, second, inactive)
	if err != nil || upgraded.Manifest.PluginVersion != "2.0.0" || upgraded.ManifestSHA256 == installed.ManifestSHA256 {
		t.Fatalf("upgrade = %+v, %v", upgraded, err)
	}
	if err := s.start(ctx, installed, func(string) error { t.Error("stale plugin started"); return nil }); !errors.Is(err, ErrPluginChanged) {
		t.Fatalf("old launch pin check = %v", err)
	}
	must(t, os.WriteFile(upgraded.EntryPath, []byte("tampered"), 0o700))
	if err := s.start(ctx, upgraded, func(string) error { t.Error("tampered plugin started"); return nil }); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("tampered launch = %v", err)
	}
	if err := s.Remove(ctx, "current", inactive); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, installed.EntryPath)
	assertCleanStore(t, s)
}

func TestDiscoveryIsStaticAndFaultIsolated(t *testing.T) {
	s := newTestStore(t)
	marker := filepath.Join(t.TempDir(), "started")
	writePackage(t, filepath.Join(s.Dir(), "healthy"), metadata("healthy", "1.0.0"), "touch "+shellQuote(marker)+"\n")
	broken := filepath.Join(s.Dir(), "broken")
	manifest := writePackage(t, broken, metadata("broken", "1.0.0"), "exit 1\n")
	if err := os.WriteFile(filepath.Join(broken, manifest.Entry), []byte("tampered"), 0o700); err != nil {
		t.Fatal(err)
	}
	writePackage(t, filepath.Join(s.Dir(), "fake"), metadata("fake", "1.0.0"), "exit 1\n")
	if err := os.Symlink("healthy", filepath.Join(s.Dir(), "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.Dir(), ".staging-incomplete"), 0o700); err != nil {
		t.Fatal(err)
	}
	plugins, diagnostics, err := s.Discover(t.Context())
	if err != nil || len(plugins) != 1 || plugins[0].Manifest.Name != "healthy" || len(diagnostics) != 3 {
		t.Fatalf("Discover = %+v, %+v, %v", plugins, diagnostics, err)
	}
	if diagnostics[0].Name != "broken" || !strings.Contains(diagnostics[0].Error, "SHA-256") || diagnostics[1].Name != "fake" || diagnostics[2].Name != "linked" {
		t.Fatalf("diagnostics = %+v", diagnostics)
	}
	if _, err := s.Inspect(t.Context(), "healthy"); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, marker)
}

func TestManifestAndEntryChecks(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, string, Manifest)
	}{
		{"manifest mode", func(t *testing.T, dir string, _ Manifest) { must(t, os.Chmod(filepath.Join(dir, manifestFile), 0o644)) }},
		{"manifest link", func(t *testing.T, dir string, _ Manifest) {
			must(t, os.Link(filepath.Join(dir, manifestFile), filepath.Join(dir, "copy")))
		}},
		{"manifest oversize", func(t *testing.T, dir string, _ Manifest) {
			must(t, os.WriteFile(filepath.Join(dir, manifestFile), []byte(strings.Repeat(" ", maxManifestBytes+1)), 0o600))
		}},
		{"manifest duplicate", func(t *testing.T, dir string, _ Manifest) {
			editManifest(t, dir, func(data string) string { return `{"name":"sample",` + data[1:] })
		}},
		{"manifest unknown", func(t *testing.T, dir string, _ Manifest) {
			editManifest(t, dir, func(data string) string { return `{"unexpected":false,` + data[1:] })
		}},
		{"manifest null boolean", func(t *testing.T, dir string, _ Manifest) {
			editManifest(t, dir, func(data string) string { return strings.Replace(data, `"simulated":true`, `"simulated":null`, 1) })
		}},
		{"manifest v1", func(t *testing.T, dir string, _ Manifest) {
			editManifest(t, dir, func(data string) string {
				return strings.Replace(data, `"schema_version":2`, `"schema_version":1`, 1)
			})
		}},
		{"protocol v1", func(t *testing.T, dir string, _ Manifest) {
			editManifest(t, dir, func(data string) string { return strings.Replace(data, cepp.ProtocolVersion, "cepp/v1", 1) })
		}},
		{"invalid protected path", func(t *testing.T, dir string, _ Manifest) {
			editManifest(t, dir, func(data string) string {
				return strings.Replace(data, `"protected_host_paths":[]`, `"protected_host_paths":["~"]`, 1)
			})
		}},
		{"duplicate auth mode", func(t *testing.T, dir string, _ Manifest) {
			editManifest(t, dir, func(data string) string {
				return strings.Replace(data, `"supported_modes":["none"]`, `"supported_modes":["none","none"]`, 1)
			})
		}},
		{"invalid plugin version", func(t *testing.T, dir string, _ Manifest) {
			editManifest(t, dir, func(data string) string {
				return strings.Replace(data, `"plugin_version":"1.0.0"`, `"plugin_version":"1.1"`, 1)
			})
		}},
		{"entry traversal", func(t *testing.T, dir string, m Manifest) {
			editManifest(t, dir, func(data string) string { return strings.Replace(data, m.Entry, "bin/../entry", 1) })
		}},
		{"entry symlink", func(t *testing.T, dir string, m Manifest) {
			entry := filepath.Join(dir, m.Entry)
			must(t, os.Rename(entry, entry+"-real"))
			must(t, os.Symlink(filepath.Base(entry)+"-real", entry))
		}},
		{"entry link", func(t *testing.T, dir string, m Manifest) {
			entry := filepath.Join(dir, m.Entry)
			must(t, os.Link(entry, entry+"-alias"))
		}},
		{"entry mode", func(t *testing.T, dir string, m Manifest) { must(t, os.Chmod(filepath.Join(dir, m.Entry), 0o720)) }},
		{"entry nonexecutable", func(t *testing.T, dir string, m Manifest) { must(t, os.Chmod(filepath.Join(dir, m.Entry), 0o600)) }},
		{"bin symlink", func(t *testing.T, dir string, _ Manifest) {
			must(t, os.Rename(filepath.Join(dir, "bin"), filepath.Join(dir, "other")))
			must(t, os.Symlink("other", filepath.Join(dir, "bin")))
		}},
		{"bin mode", func(t *testing.T, dir string, _ Manifest) { must(t, os.Chmod(filepath.Join(dir, "bin"), 0o755)) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			pkg := filepath.Join(t.TempDir(), "package")
			marker := filepath.Join(t.TempDir(), "started")
			meta := metadata("sample", "1.0.0")
			m := writePackage(t, pkg, meta, "touch "+shellQuote(marker)+"\n"+responseScript(t, meta))
			tc.mutate(t, pkg, m)
			if _, err := s.Install(t.Context(), pkg); err == nil {
				t.Fatal("invalid package installed")
			}
			assertMissing(t, marker)
			assertMissing(t, filepath.Join(s.Dir(), "sample"))
			assertCleanStore(t, s)
		})
	}
}

func editManifest(t *testing.T, dir string, edit func(string) string) {
	t.Helper()
	path := filepath.Join(dir, manifestFile)
	data, err := os.ReadFile(path)
	must(t, err)
	must(t, os.WriteFile(path, []byte(edit(string(data))), 0o600))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestFailedHandshakePreservesPublishedPlugin(t *testing.T) {
	s := newTestStore(t)
	oldMeta := metadata("current", "1.0.0")
	old := filepath.Join(t.TempDir(), "old")
	writePackage(t, old, oldMeta, responseScript(t, oldMeta))
	first, err := s.Install(t.Context(), old)
	must(t, err)
	response, err := cepp.EncodeResultFor(1, cepp.MethodHandshake, oldMeta)
	must(t, err)
	for _, tc := range []struct {
		name, script, wantErr string
	}{
		{"mismatch", responseScript(t, oldMeta), "metadata disagrees"},
		{"duplicate", responseScript(t, oldMeta) + "printf %s " + shellQuote(string(response)) + "\n", "unexpected data"},
		// Exit after receiving the request so this case exercises a missing
		// reply regardless of which process the scheduler runs first.
		{"crash", "IFS= read -r request\nexit 1\n", "read control response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := filepath.Join(t.TempDir(), "new")
			writePackage(t, pkg, metadata("current", "2.0.0"), tc.script)
			if _, err := s.Upgrade(t.Context(), pkg, inactive); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("failed upgrade = %v, want %q", err, tc.wantErr)
			}
			got, err := s.Verify(t.Context(), "current")
			if err != nil || got.ManifestSHA256 != first.ManifestSHA256 {
				t.Fatalf("failed upgrade displaced the original: %+v, %v", got, err)
			}
			assertCleanStore(t, s)
		})
	}
}

func TestHandshakeClosedInput(t *testing.T) {
	reader, writer, err := os.Pipe()
	must(t, err)
	must(t, reader.Close())
	// A plugin may also exit before the host writes the request.
	err = exchangeControl(writer, strings.NewReader(""), []byte("{}\n"), cepp.MethodHandshake, nil)
	if err == nil || err.Error() != "write plugin control request" {
		t.Fatalf("closed handshake pipe: %v", err)
	}
}

func TestHandshakeTimeoutTerminatesGroup(t *testing.T) {
	s := newTestStore(t)
	marker := filepath.Join(t.TempDir(), "helper-survived")
	started := filepath.Join(t.TempDir(), "helper-started")
	pkg := filepath.Join(t.TempDir(), "package")
	writePackage(t, pkg, metadata("hung", "1.0.0"), "(touch "+shellQuote(started)+"; sleep 1; touch "+shellQuote(marker)+") &\nwait\n")
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if _, err := s.Install(ctx, pkg); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hanging install = %v", err)
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatalf("expected helper to start: %v", err)
	}
	time.Sleep(time.Second)
	assertMissing(t, marker)
	assertMissing(t, filepath.Join(s.Dir(), "hung"))
	assertCleanStore(t, s)
}

func TestSharedLaunchLockAndCrashRecovery(t *testing.T) {
	s := newTestStore(t)
	meta := metadata("current", "1.0.0")
	pkg := filepath.Join(t.TempDir(), "package")
	writePackage(t, pkg, meta, responseScript(t, meta))
	pin, err := s.Install(t.Context(), pkg)
	must(t, err)
	if err := s.start(t.Context(), pin, func(path string) error {
		if path != pin.EntryPath {
			t.Errorf("start path = %q, want %q", path, pin.EntryPath)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := s.Remove(ctx, "current", inactive); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("remove raced with launch: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	root, lock, err := s.lockRoot(t.Context(), hostfs.Exclusive)
	must(t, err)
	defer root.Close()
	defer lock.Close()
	previous, err := root.Lstat("current")
	must(t, err)
	if err := publish(root, ".absent-stage", "current", previous); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("publish with a missing stage = %v", err)
	}
	if restored, err := root.Lstat("current"); err != nil || !os.SameFile(previous, restored) {
		t.Fatalf("failed publication did not restore the original directory: %v", err)
	}
	must(t, root.Rename("current", ".backup-crash.current"))
	must(t, root.Mkdir(".staging-crash", 0o700))
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := s.Discover(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("discovery raced with publication: %v", err)
	}
	must(t, lock.Close())
	must(t, root.Close())

	if _, err := s.Install(t.Context(), pkg); !errors.Is(err, ErrPluginExists) {
		t.Fatalf("expected recovery to restore original plugin, got %v", err)
	}
	if got, err := s.Inspect(t.Context(), "current"); err != nil || got.ManifestSHA256 != pin.ManifestSHA256 {
		t.Fatalf("recovered plugin = %+v, %v", got, err)
	}
	assertCleanStore(t, s)
}

func TestVerificationRecordLifecycleAndBinding(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	meta := metadata("record", "1.0.0")
	meta.AuthContract.SupportedModes = []cepp.AuthMode{cepp.AuthNone, cepp.AuthEnvVar}
	pkg := filepath.Join(t.TempDir(), "package")
	writePackage(t, pkg, meta, responseScript(t, meta))
	plugin, err := store.Install(ctx, pkg)
	must(t, err)
	pluginIdentity := store.Registration(plugin).Plugin
	cli := registry.CLIVersionReport{
		BinaryPath: "/bin/sh", BinarySHA256: strings.Repeat("a", 64),
		Raw: "fixture 1.0.0", Normalized: "1.0.0", ProbeOK: true,
	}
	config := json.RawMessage(`{"secret_label":"private-config-value","count":9007199254740993}`)
	auth := registry.AuthSelector{Mode: registry.AuthEnvVar, EnvVar: "FIXTURE_TOKEN"}
	binding, err := NewVerificationBinding(*pluginIdentity, cli, config, auth)
	must(t, err)
	sameConfig, err := NewVerificationBinding(*pluginIdentity, cli,
		json.RawMessage(`{ "count" : 9007199254740993, "secret_label" : "private-config-value" }`), auth)
	must(t, err)
	if binding != sameConfig {
		t.Fatal("equivalent JSON config produces a different binding")
	}
	var gates []registry.GateResult
	for i := 1; i <= 8; i++ {
		gates = append(gates, registry.GateResult{ID: fmt.Sprintf("G%d", i), Status: registry.GatePassed})
	}
	gates[6].Checks = []registry.GateCheck{{Name: "live_auth_probe", Status: registry.GateUnverified}}
	summary := registry.SummarizeVerification(registry.VerificationOffline, gates, false)
	record := VerificationRecord{VerificationBinding: binding, Mode: registry.VerificationOffline, Summary: summary, Gates: gates}
	must(t, store.SaveVerification(ctx, plugin.Manifest.Name, record))
	loaded, err := store.LoadVerification(ctx, plugin.Manifest.Name)
	must(t, err)
	if result := loaded.ValidateBinding(binding); result.Status != "valid" || !result.OK || result.LiveAuthVerified ||
		len(loaded.Summary.PassedGates) != 8 || len(loaded.Summary.UnverifiedGates) != 0 ||
		len(loaded.Gates[6].Checks) != 1 || loaded.Gates[6].Checks[0].Status != registry.GateUnverified {
		t.Fatalf("offline verification = %+v, %+v", result, loaded.Summary)
	}
	dir := filepath.Join(store.Dir(), verificationDir)
	info, err := os.Stat(dir)
	must(t, err)
	if info.Mode() != os.ModeDir|0o700 {
		t.Fatalf("verification directory mode = %v", info.Mode())
	}
	file := filepath.Join(dir, "record.json")
	info, err = os.Stat(file)
	must(t, err)
	if info.Mode() != 0o600 {
		t.Fatalf("record mode = %v", info.Mode())
	}
	data, err := os.ReadFile(file)
	must(t, err)
	for _, sensitive := range []string{"private-config-value", "FIXTURE_TOKEN"} {
		if strings.Contains(string(data), sensitive) {
			t.Fatalf("unhashed value persisted in verification record: %q", sensitive)
		}
	}
	for _, change := range []func(*VerificationBinding){
		func(b *VerificationBinding) { b.Plugin.ManifestSHA256 = strings.Repeat("b", 64) },
		func(b *VerificationBinding) { b.Plugin.EntrySHA256 = strings.Repeat("b", 64) },
		func(b *VerificationBinding) { b.Plugin.PluginVersion = "2.0.0" },
		func(b *VerificationBinding) { b.Plugin.ProtocolVersion = "cepp/v1" },
		func(b *VerificationBinding) { b.CLIVersion.BinaryPath = "/bin/bash" },
		func(b *VerificationBinding) { b.CLIVersion.BinarySHA256 = strings.Repeat("b", 64) },
		func(b *VerificationBinding) { b.CLIVersion.Normalized = "2.0.0" },
		func(b *VerificationBinding) { b.CLIVersion.Raw = "different output" },
		func(b *VerificationBinding) { b.ConfigSHA256 = strings.Repeat("b", 64) },
		func(b *VerificationBinding) { b.AuthMode = registry.AuthNone },
		func(b *VerificationBinding) { b.AuthSelectorSHA256 = strings.Repeat("b", 64) },
		func(b *VerificationBinding) { b.AllowNativeAuthRefresh = true },
	} {
		current := binding
		change(&current)
		if result := loaded.ValidateBinding(current); result.Status != "stale" || result.OK || result.LiveAuthVerified {
			t.Fatalf("changed binding was accepted: %+v", result)
		}
	}
	record.Summary.LiveAuthVerified = true
	if err := store.SaveVerification(ctx, plugin.Manifest.Name, record); err == nil {
		t.Fatal("accepted offline live-auth claim")
	}
	gates[6].Status = registry.GateUnverified
	record.Summary = registry.SummarizeVerification(record.Mode, gates, false)
	must(t, store.SaveVerification(ctx, plugin.Manifest.Name, record))
	loaded, err = store.LoadVerification(ctx, plugin.Manifest.Name)
	must(t, err)
	if result := loaded.ValidateBinding(binding); result.OK || len(loaded.Summary.PassedGates) != 7 {
		t.Fatalf("required unverified gate was counted as passed: %+v", result)
	}
	gates[6].Status, gates[6].Checks[0].Status = registry.GatePassed, registry.GatePassed
	record.Mode = registry.VerificationLive
	record.Summary = registry.SummarizeVerification(record.Mode, gates, true)
	must(t, store.SaveVerification(ctx, plugin.Manifest.Name, record))
	loaded, err = store.LoadVerification(ctx, plugin.Manifest.Name)
	must(t, err)
	if result := loaded.ValidateBinding(binding); result.Status != "valid" || !result.OK || !result.LiveAuthVerified {
		t.Fatalf("live verification binding = %+v", result)
	}

	t.Run("independent bindings and offline attempts", func(t *testing.T) {
		name := plugin.Manifest.Name
		other := record
		other.ConfigSHA256 = strings.Repeat("c", 64)
		must(t, store.SaveVerification(ctx, name, other))
		attempt := record
		attempt.Mode = registry.VerificationOffline
		attempt.Gates = slices.Clone(record.Gates)
		attempt.Gates[6].Status = registry.GateUnverified
		attempt.Summary = registry.SummarizeVerification(attempt.Mode, attempt.Gates, false)
		must(t, store.SaveVerification(ctx, name, attempt))
		for _, want := range []VerificationRecord{record, other} {
			got, err := store.BoundVerification(ctx, name, want.VerificationBinding)
			must(t, err)
			if !got.ValidateBinding(want.VerificationBinding).LiveAuthVerified {
				t.Fatal("lost approval after changing instances or offline attempt")
			}
		}
		attempt.Gates[2].Status = registry.GateFailed
		attempt.Summary = registry.SummarizeVerification(attempt.Mode, attempt.Gates, false)
		must(t, store.SaveVerification(ctx, name, attempt))
		must(t, store.SaveVerification(ctx, name, other))
		got, err := store.BoundVerification(ctx, name, binding)
		must(t, err)
		if got.Summary.OK || len(got.Summary.FailedGates) != 1 {
			t.Fatal("retained an unsafe approval")
		}
		must(t, store.SaveVerification(ctx, name, record))
	})
	storeRoot, lock, err := store.lockRoot(ctx, hostfs.Exclusive)
	must(t, err)
	deadline, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, err := store.LoadVerification(deadline, plugin.Manifest.Name); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("verification read bypassed store lock: %v", err)
	}
	must(t, errors.Join(lock.Close(), storeRoot.Close()))
	must(t, os.Chmod(file, 0o644))
	if _, err := store.LoadVerification(ctx, plugin.Manifest.Name); err == nil {
		t.Fatal("loaded a public record")
	}
	must(t, os.Chmod(file, 0o600))
	_, err = store.Upgrade(ctx, pkg, inactive)
	must(t, err)
	assertMissing(t, file)
	must(t, store.SaveVerification(ctx, plugin.Manifest.Name, record))
	must(t, store.Remove(ctx, plugin.Manifest.Name, inactive))
	assertMissing(t, file)
}
