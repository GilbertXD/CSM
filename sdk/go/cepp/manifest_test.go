package cepp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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
	dir := t.TempDir()
	entry := filepath.Join(dir, "sample")
	binary := []byte("executable contents")
	if err := os.WriteFile(entry, binary, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := manifestMetadata()
	manifest, err := BuildManifest(meta, "bin/tools/sample", entry)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.SchemaVersion != 2 || manifest.Entry != "bin/tools/sample" ||
		manifest.EntrySHA256 != fmt.Sprintf("%x", sha256.Sum256(binary)) || !reflect.DeepEqual(manifest.PluginMetadata, meta) {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	path := filepath.Join(dir, "plugin.json")
	if err := WriteManifest(path, manifest); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode() != 0o600 {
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

func TestManifestRejectsInvalidInputs(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "sample")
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
		if _, err := BuildManifest(bad, "bin/sample", entry); err == nil {
			t.Errorf("accepted invalid metadata %+v", bad)
		}
	}
	manifest, err := BuildManifest(meta, "bin/sample", entry)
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
	for _, path := range []string{alias, entry, dir, filepath.Join(dir, "missing")} {
		if _, err := BuildManifest(meta, "bin/sample", path); err == nil {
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
