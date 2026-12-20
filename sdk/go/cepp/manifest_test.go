package cepp

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

func manifestMetadata() PluginMetadata {
	return PluginMetadata{
		ProtocolVersion: ProtocolVersion, Name: "sample", PluginVersion: "1.1.0", Summary: "Sample executor",
		AuthContract: AuthContract{SupportedModes: []AuthMode{AuthNone}},
		EnvironmentContract: EnvironmentContract{
			StandardProfile: StandardEnvironmentProfile, Mechanism: IsolationHomeOverride,
			PreservesNativeTools: true, ProtectedHostPaths: []string{"~/.sample"},
		},
		VersionSupport: VersionSupport{VerifiedVersions: []string{"2.4.0"}},
		ConfigSchema:   map[string]string{"value": "number"}, DefaultConfig: json.RawMessage(`{"value":1e999999}`),
	}
}

func TestBuildAndWriteManifest(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "staging")
	if err := isolation.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dir, "sample.exe")
	binary := []byte("executable contents")
	if err := os.WriteFile(entry, binary, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := manifestMetadata()
	manifest, err := BuildManifest(meta, "bin/tools/sample.exe", entry)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.SchemaVersion != 2 || manifest.Entry != "bin/tools/sample.exe" ||
		manifest.EntrySHA256 != fmt.Sprintf("%x", sha256.Sum256(binary)) || !reflect.DeepEqual(manifest.PluginMetadata, meta) {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	path := filepath.Join(dir, "plugin.json")
	if err := WriteManifest(path, manifest); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || !hostfs.PrivateFile(path, info) {
		t.Fatalf("manifest mode: %v (%v)", info, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Manifest
	if err := DecodeObject(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := decoded.Validate(); err != nil || decoded.Name != meta.Name || decoded.EntrySHA256 != manifest.EntrySHA256 {
		t.Fatalf("decoded manifest: %+v (%v)", decoded, err)
	}
	manifest.Summary = "Updated summary"
	if err := WriteManifest(path, manifest); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), manifest.Summary) {
		t.Fatalf("updated manifest: %s (%v)", raw, err)
	}
}

func TestStagePackage(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "staging")
	if err := isolation.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "sample.exe")
	contents := []byte("sample executable")
	if err := os.WriteFile(source, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "package")
	meta := manifestMetadata()
	manifest, err := StagePackage(pkg, meta, source)
	if err != nil || manifest.Entry != "bin/sample.exe" || manifest.SchemaVersion != ManifestVersion ||
		manifest.EntrySHA256 != fmt.Sprintf("%x", sha256.Sum256(contents)) {
		t.Fatalf("staged manifest: %+v, %v", manifest, err)
	}
	for path, want := range map[string]os.FileMode{".": os.ModeDir | 0o700, "bin": os.ModeDir | 0o700, "bin/sample.exe": 0o700, "plugin.json": 0o600} {
		name := filepath.Join(pkg, filepath.FromSlash(path))
		info, err := os.Lstat(name)
		if err != nil {
			t.Fatal(err)
		}
		valid := info.Mode() == want
		if runtime.GOOS == "windows" {
			switch want {
			case os.ModeDir | 0o700:
				valid = hostfs.PrivateDir(name, info)
			case 0o700:
				valid = hostfs.PrivateExecutable(name, info)
			case 0o600:
				valid = hostfs.PrivateFile(name, info)
			}
		}
		if !valid {
			t.Fatalf("%s: got %v, %v, want mode %v", path, info, err, want)
		}
	}
	entry, err := isolation.OpenNoFollowRegular(filepath.Join(pkg, "bin", "sample.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if err := entry.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(pkg, "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded Manifest
	if err := DecodeObject(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := decoded.Validate(); err != nil || decoded.Entry != manifest.Entry || decoded.EntrySHA256 != manifest.EntrySHA256 {
		t.Fatalf("written manifest: %+v, %v", decoded, err)
	}
	if _, err := StagePackage(pkg, meta, source); !errors.Is(err, os.ErrExist) {
		t.Fatalf("replaced existing package: %v", err)
	}
}

func TestStagePackageRejectsUnsafeDestinationAndCleansFailedWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "staging")
	if err := isolation.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "sample.exe")
	if err := os.WriteFile(source, []byte("test"), 0o700); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "package")
	if err := os.Mkdir(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := manifestMetadata()
	if runtime.GOOS != "windows" {
		if _, err := StagePackage(pkg, meta, source); err == nil {
			t.Fatal("accepted a public package directory")
		}
	}
	if err := os.Chmod(pkg, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(pkg, "bin")
	if err := os.Symlink(dir, bin); err != nil {
		t.Fatal(err)
	}
	if _, err := StagePackage(pkg, meta, source); err == nil {
		t.Fatal("accepted a symlink to the bin directory")
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	invalid := meta
	invalid.Summary = strings.Repeat("x", maxManifestBytes)
	if _, err := StagePackage(pkg, invalid, source); err == nil {
		t.Fatal("accepted an oversized manifest")
	}
	if _, err := os.Stat(filepath.Join(bin, "sample.exe")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed stage left an entry: %v", err)
	}
	if _, err := StagePackage(pkg, meta, source); err != nil {
		t.Fatalf("could not retry package staging: %v", err)
	}
}

func TestStagePackageConcurrentPublication(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "staging")
	if err := isolation.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "package")
	meta := manifestMetadata()
	results := make(chan error, 2)
	var stages sync.WaitGroup
	for _, name := range []string{"first.exe", "second.exe"} {
		source := filepath.Join(dir, name)
		if err := os.WriteFile(source, []byte(name), 0o700); err != nil {
			t.Fatal(err)
		}
		stages.Go(func() {
			_, err := StagePackage(pkg, meta, source)
			results <- err
		})
	}
	stages.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(pkg, "bin"))
	if err != nil || winners != 1 || len(entries) != 1 {
		t.Fatalf("expected one published entry, got %d successful calls and %d entries: %v", winners, len(entries), err)
	}
}

func TestManifestRejectsInvalidInputs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "staging")
	if err := isolation.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dir, "sample.exe")
	if err := os.WriteFile(entry, []byte("sample"), 0o700); err != nil {
		t.Fatal(err)
	}
	meta := manifestMetadata()
	for _, path := range []string{"", "sample", "/bin/sample", "bin/", "bin/../sample", "bin/sub//sample", "bin/sub\\sample", "bin/a\nsample"} {
		if _, err := BuildManifest(meta, path, entry); err == nil {
			t.Errorf("accepted invalid entry %q", path)
		}
	}
	for _, change := range []func(*PluginMetadata){
		func(m *PluginMetadata) { m.ProtocolVersion = "cepp/v1" },
		func(m *PluginMetadata) { m.Name = "../sample" },
		func(m *PluginMetadata) { m.PluginVersion = "1.0" },
		func(m *PluginMetadata) { m.AuthContract.SupportedModes = nil },
		func(m *PluginMetadata) { m.EnvironmentContract.StandardProfile = "" },
		func(m *PluginMetadata) { m.VersionSupport.VerifiedVersions = nil },
		func(m *PluginMetadata) { m.DefaultConfig = json.RawMessage(`{"field":1,"field":2}`) },
		func(m *PluginMetadata) { m.SecurityDefaults.NativeSandboxEnforced = true },
	} {
		bad := manifestMetadata()
		change(&bad)
		if _, err := BuildManifest(bad, "bin/sample.exe", entry); err == nil {
			t.Errorf("accepted invalid metadata %+v", bad)
		}
	}
	manifest, err := BuildManifest(meta, "bin/sample.exe", entry)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(entry, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(entry, 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		entry = filepath.Join(dir, "sample.txt")
		if err := os.WriteFile(entry, []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{alias, entry, dir, filepath.Join(dir, "missing")} {
		if _, err := BuildManifest(meta, "bin/sample.exe", path); err == nil {
			t.Errorf("accepted unsafe binary %q", path)
		}
	}
	if err := WriteManifest(alias, manifest); err == nil {
		t.Error("accepted a manifest destination symlink")
	}
	manifest.EntrySHA256 = strings.ToUpper(manifest.EntrySHA256)
	if err := WriteManifest(filepath.Join(dir, "plugin.json"), manifest); err == nil {
		t.Error("accepted a noncanonical digest")
	}
	manifest.EntrySHA256 = strings.ToLower(manifest.EntrySHA256)
	manifest.Summary = strings.Repeat("a", maxManifestBytes)
	if err := WriteManifest(filepath.Join(dir, "plugin.json"), manifest); err == nil {
		t.Error("accepted an oversized manifest")
	}
}

func TestValidateMetadataMembers(t *testing.T) {
	frame, err := EncodeResultFor(1, MethodHandshake, manifestMetadata())
	if err != nil {
		t.Fatal(err)
	}
	message, err := DecodeFrame(frame[:len(frame)-1], MethodHandshake)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := ValidateMetadataMembers(message.Result)
	if err != nil {
		t.Fatal(err)
	}
	var capabilities map[string]json.RawMessage
	if err := DecodeObject(fields["capabilities"], &capabilities); err != nil {
		t.Fatal(err)
	}
	delete(capabilities, "streaming_events")
	fields["capabilities"], err = json.Marshal(capabilities)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateMetadataMembers(raw); err == nil {
		t.Fatal("metadata missing a required capability was accepted")
	}
}

func TestSandboxOwners(t *testing.T) {
	legacy := manifestMetadata()
	legacy.Capabilities.NativeSandbox = false
	legacy.SecurityDefaults.NativeSandboxEnforced = false
	if legacy.EffectiveSandboxOwner() != SandboxConfiguration {
		t.Fatal("legacy plugin acquired extra isolation")
	}
	legacy.SecurityDefaults.NativeSandboxEnforced = true
	if legacy.EffectiveSandboxOwner() != SandboxNative {
		t.Fatal("legacy native sandbox lost")
	}
	for _, test := range []struct {
		owner           SandboxOwner
		native, network bool
		mode            string
		ok              bool
	}{
		{SandboxNative, true, false, "workspace-write", true},
		{SandboxNative, false, false, "workspace-write", false},
		{SandboxConfiguration, false, false, "", true},
		{SandboxConfiguration, true, false, "", false},
		{SandboxHost, false, false, "workspace-write", true},
		{SandboxHost, false, false, "read-only", true},
		{SandboxHost, true, false, "workspace-write", false},
		{SandboxHost, false, true, "workspace-write", false},
		{SandboxHost, false, false, "", false},
		{"other", false, false, "", false},
	} {
		m := manifestMetadata()
		m.EnvironmentContract.SandboxOwner = test.owner
		m.SecurityDefaults = SecurityBoundary{SandboxMode: test.mode, NativeSandboxEnforced: test.native, NetworkIsolated: test.network}
		m.Capabilities.NativeSandbox = test.native
		m.Capabilities.NetworkIsolation = test.network
		if err := m.Validate(); (err == nil) != test.ok {
			t.Fatalf("%+v: %v", test, err)
		}
	}
}
