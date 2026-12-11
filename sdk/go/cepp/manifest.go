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
