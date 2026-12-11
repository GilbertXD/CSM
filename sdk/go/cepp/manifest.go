package cepp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

const (
	ManifestVersion  = 2
	maxManifestBytes = 256 << 10
)

// Manifest declares a plugin and the digest of its package-relative entry.
type Manifest struct {
	SchemaVersion  int `json:"schema_version"`
	PluginMetadata `json:",embed"`
	Entry          string `json:"entry"`
	EntrySHA256    string `json:"entry_sha256"`
}

// StagePackage copies an entry into a private plugin package and writes its
// manifest. The parent of pkgDir must exist. Existing entries are preserved.
func StagePackage(pkgDir string, meta PluginMetadata, entryBinaryPath string) (Manifest, error) {
	base := filepath.Base(entryBinaryPath)
	entry := "bin/" + base
	if err := validateEntryPath(entry); err != nil {
		return Manifest{}, err
	}
	if err := meta.Validate(); err != nil {
		return Manifest{}, err
	}
	if err := isolation.EnsurePrivateDir(pkgDir); err != nil {
		return Manifest{}, err
	}
	pkgDir = filepath.Clean(pkgDir)
	// Serialize publication so two callers cannot both stage different entries
	// into the same package and overwrite each other's manifest.
	lock, err := os.OpenFile(pkgDir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return Manifest{}, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return Manifest{}, fmt.Errorf("lock plugin package: %w", err)
	}
	binDir := filepath.Join(pkgDir, "bin")
	if err := isolation.EnsurePrivateDir(binDir); err != nil {
		return Manifest{}, err
	}
	manifestPath := filepath.Join(pkgDir, "plugin.json")
	if _, err := os.Lstat(manifestPath); err == nil {
		return Manifest{}, fmt.Errorf("plugin manifest %q already exists: %w", manifestPath, fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Manifest{}, err
	}
	destination := filepath.Join(binDir, base)
	if err := isolation.CopyPrivateFile(entryBinaryPath, destination); err != nil {
		return Manifest{}, fmt.Errorf("copy plugin entry: %w", err)
	}
	if err := os.Chmod(destination, 0o700); err != nil {
		return Manifest{}, errors.Join(err, os.Remove(destination))
	}
	manifest, err := BuildManifest(meta, entry, destination)
	if err == nil {
		err = WriteManifest(manifestPath, manifest)
	}
	if err != nil {
		return Manifest{}, errors.Join(err, os.Remove(destination))
	}
	return manifest, nil
}

// BuildManifest hashes the executable and validates the declaration. The
// caller supplies its intended package-relative location separately.
func BuildManifest(meta PluginMetadata, entryRelPath, entryBinaryPath string) (Manifest, error) {
	if err := validateEntryPath(entryRelPath); err != nil {
		return Manifest{}, err
	}
	if err := meta.Validate(); err != nil {
		return Manifest{}, err
	}
	file, err := isolation.OpenNoFollowRegular(entryBinaryPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("open plugin entry: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return Manifest{}, err
	}
	if mode := info.Mode(); mode&0o100 == 0 || mode&0o022 != 0 {
		return Manifest{}, errors.New("plugin entry must be owner-executable and prohibit group and other writes")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return Manifest{}, fmt.Errorf("hash plugin entry: %w", err)
	}
	return Manifest{
		SchemaVersion: ManifestVersion, PluginMetadata: meta,
		Entry: entryRelPath, EntrySHA256: hex.EncodeToString(hash.Sum(nil)),
	}, nil
}

func validateEntryPath(path string) error {
	if !strings.HasPrefix(path, "bin/") || !fs.ValidPath(path) || strings.ContainsAny(path, "\\\x00\r\n") {
		return errors.New("plugin entry must be a relative bin/ path with safe components")
	}
	return nil
}

// Validate checks the declaration without opening the executable.
func (m Manifest) Validate() error {
	if m.SchemaVersion != ManifestVersion {
		return errors.New("unsupported plugin manifest schema version")
	}
	if err := validateEntryPath(m.Entry); err != nil {
		return err
	}
	digest, err := hex.DecodeString(m.EntrySHA256)
	if err != nil || len(digest) != sha256.Size || strings.ToLower(m.EntrySHA256) != m.EntrySHA256 {
		return errors.New("plugin entry_sha256 must be a lowercase SHA-256 digest")
	}
	return m.PluginMetadata.Validate()
}

// WriteManifest validates and atomically writes a private plugin manifest.
func WriteManifest(path string, manifest Manifest) error {
	if err := manifest.Validate(); err != nil {
		return err
	}
	data, err := jsonv2.Marshal(manifest, jsonv2.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > maxManifestBytes {
		return errors.New("plugin.json exceeds 256 KiB")
	}
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return errors.New("plugin manifest path must be a regular file")
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".manifest-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err = temp.Chmod(0o600); err == nil {
		_, err = temp.Write(data)
	}
	if err = errors.Join(err, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}
