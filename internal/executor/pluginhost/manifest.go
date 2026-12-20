// Package pluginhost manages installed CEPP executor plugins.
package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

const (
	manifestFile     = "plugin.json"
	manifestVersion  = cepp.ManifestVersion
	maxManifestBytes = 256 << 10
)

type Manifest = cepp.Manifest

type PluginRecord struct {
	Manifest       Manifest `json:"manifest"`
	ManifestSHA256 string   `json:"manifest_sha256"`
	EntryPath      string   `json:"entry_path"`
}

type checkedPlugin struct {
	record   PluginRecord
	manifest []byte
	entry    *os.File
}

func (s *Store) parseManifest(data []byte) (Manifest, error) {
	var manifest Manifest
	if err := cepp.DecodeObject(data, &manifest); err != nil {
		return Manifest{}, errors.New("invalid plugin.json or unknown member")
	}
	if manifest.SchemaVersion != manifestVersion {
		return Manifest{}, errors.New("unsupported plugin manifest schema version")
	}
	if err := (cepp.HandshakeParams{ProtocolVersion: manifest.ProtocolVersion}).Validate(); err != nil {
		return Manifest{}, err
	}
	fields, err := cepp.ValidateMetadataMembers(data)
	if err != nil {
		return Manifest{}, err
	}
	if err := cepp.RequireMembers(fields, []string{"schema_version", "entry", "entry_sha256"}); err != nil {
		return Manifest{}, err
	}
	if err := s.validateManifest(manifest); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

func (s *Store) validateManifest(m Manifest) error {
	switch {
	case !registry.ValidName(m.Name):
		return errors.New("invalid plugin name")
	case s.reserved[m.Name]:
		return errors.New("plugin name conflicts with a built-in executor")
	case strings.TrimSpace(m.Summary) == "":
		return errors.New("plugin summary must be nonblank")
	case !strings.HasPrefix(m.Entry, "bin/") || !fs.ValidPath(m.Entry) || strings.ContainsAny(m.Entry, "\\\x00\r\n"):
		return errors.New("plugin entry must be a relative bin/ path with safe components")
	case !validSHA256(m.EntrySHA256):
		return errors.New("plugin entry_sha256 must be a lowercase SHA-256 digest")
	case jsontext.Value(m.DefaultConfig).Kind() != '{':
		return errors.New("plugin default_config must be a JSON object")
	case m.SecurityDefaults.WorkspacePath != "":
		return errors.New("plugin security defaults must omit workspace_path")
	case m.SecurityDefaults.NativeSandboxEnforced && !m.Capabilities.NativeSandbox:
		return errors.New("plugin security defaults require native_sandbox capability")
	case m.SecurityDefaults.NetworkIsolated && !m.Capabilities.NetworkIsolation:
		return errors.New("plugin security defaults require network_isolation capability")
	}
	if err := m.ValidateSandboxOwner(); err != nil {
		return err
	}
	if _, err := registry.ParseSemVer(m.PluginVersion); err != nil {
		return fmt.Errorf("invalid plugin_version: %w", err)
	}
	if err := registry.VersionSupport(m.VersionSupport).Validate(); err != nil {
		return fmt.Errorf("invalid plugin version_support: %w", err)
	}
	if err := registry.AuthContract(m.AuthContract).Validate(); err != nil {
		return fmt.Errorf("invalid plugin auth_contract: %w", err)
	}
	if err := registry.EnvironmentContract(m.EnvironmentContract).Validate(m.Simulated); err != nil {
		return fmt.Errorf("invalid plugin environment_contract: %w", err)
	}
	if len(m.VersionSupport.VerifiedVersions) == 0 &&
		(!m.Simulated || len(m.VersionSupport.IncompatibleVersions) == 0 && m.VersionSupport.MinVersion == "") {
		return errors.New("plugin must declare target CLI version support")
	}
	for key, description := range m.ConfigSchema {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(description) == "" {
			return errors.New("plugin config_schema requires nonblank keys and descriptions")
		}
	}
	return nil
}

func validSHA256(value string) bool {
	if len(value) != 2*sha256.Size || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (s *Store) checkPlugin(ctx context.Context, dir *os.Root, name string) (checkedPlugin, error) {
	file, err := openRegular(dir, manifestFile, hostfs.PrivateFile)
	if err != nil {
		return checkedPlugin{}, fmt.Errorf("open plugin manifest: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxManifestBytes+1))
	if err != nil {
		return checkedPlugin{}, fmt.Errorf("read plugin manifest: %w", err)
	}
	if len(data) > maxManifestBytes {
		return checkedPlugin{}, errors.New("plugin.json exceeds 256 KiB")
	}
	manifest, err := s.parseManifest(data)
	if err != nil {
		return checkedPlugin{}, err
	}
	if name != "" && manifest.Name != name {
		return checkedPlugin{}, errors.New("plugin name must match its installed directory")
	}
	entry, err := openEntry(dir, manifest.Entry)
	if err != nil {
		return checkedPlugin{}, fmt.Errorf("open plugin entry: %w", err)
	}
	digest := sha256.New()
	_, err = io.Copy(digest, contextReader{ctx, entry})
	if err == nil && hex.EncodeToString(digest.Sum(nil)) != manifest.EntrySHA256 {
		err = errors.New("plugin entry SHA-256 mismatch")
	}
	if err != nil {
		entry.Close()
		return checkedPlugin{}, err
	}
	return checkedPlugin{
		record: PluginRecord{Manifest: manifest, ManifestSHA256: fmt.Sprintf("%x", sha256.Sum256(data)),
			EntryPath: filepath.Join(dir.Name(), filepath.FromSlash(manifest.Entry))},
		manifest: data, entry: entry,
	}, nil
}

func openEntry(root *os.Root, entry string) (*os.File, error) {
	dir := root
	for component := range strings.SplitSeq(path.Dir(entry), "/") {
		next, err := openDir(dir, component, true)
		if dir != root {
			dir.Close()
		}
		if err != nil {
			return nil, err
		}
		dir = next
	}
	defer dir.Close()
	return openRegular(dir, path.Base(entry), hostfs.PrivateExecutable)
}

// openDir compares a no-follow directory descriptor with the rooted handle.
func openDir(parent *os.Root, name string, private bool) (*os.Root, error) {
	path := name
	lstat := os.Lstat
	openFile, openRoot := hostfs.OpenFile, os.OpenRoot
	if parent != nil {
		path = filepath.Join(parent.Name(), name)
		lstat = parent.Lstat
		openFile = func(name string, flags int, mode os.FileMode) (*os.File, error) {
			return hostfs.OpenAt(parent, name, flags, mode)
		}
		openRoot = parent.OpenRoot
	}
	expected, err := lstat(name)
	if err != nil {
		return nil, err
	}
	if !expected.IsDir() {
		return nil, fmt.Errorf("plugin directory %q has mode %04o and must be a directory without symlinks", path, directoryMode(expected))
	}
	f, err := openFile(name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !os.SameFile(expected, info) {
		return nil, errors.New("plugin directory changed while opening")
	}
	if private && !hostfs.PrivateDir(path, info) {
		return nil, fmt.Errorf("plugin directory %q has mode %04o and must be private 0700", path, directoryMode(info))
	}
	if !hostfs.SafeDir(path, info) {
		return nil, fmt.Errorf("plugins directory %q has mode %04o and must prohibit group and other writes", path, directoryMode(info))
	}
	root, err := openRoot(name)
	if err != nil {
		return nil, err
	}
	current, err := root.Lstat(".")
	if err != nil || !os.SameFile(info, current) {
		root.Close()
		return nil, errors.New("plugin directory changed while opening")
	}
	return root, nil
}

func directoryMode(info os.FileInfo) uint32 {
	return uint32(info.Mode().Perm())
}

func openRegular(root *os.Root, name string, valid func(string, os.FileInfo) bool) (*os.File, error) {
	const invalid = "plugin file must be a regular file with one link and safe permissions"
	expected, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root.Name(), name)
	if !valid(path, expected) {
		return nil, errors.New(invalid)
	}
	file, err := hostfs.OpenAt(root, name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !valid(path, info) || !hostfs.SingleFile(file, info) || !os.SameFile(expected, info) {
		file.Close()
		return nil, errors.New(invalid)
	}
	return file, nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(data)
}
