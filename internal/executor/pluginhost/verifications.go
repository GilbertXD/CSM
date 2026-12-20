package pluginhost

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

const (
	verificationDir      = ".verifications"
	maxVerificationBytes = 1 << 20
)

type VerificationPlugin struct {
	ManifestSHA256  string `json:"manifest_sha256"`
	EntrySHA256     string `json:"entry_sha256"`
	PluginVersion   string `json:"plugin_version"`
	ProtocolVersion string `json:"protocol_version"`
}

type VerificationCLI struct {
	BinaryPath   string `json:"binary_path"`
	BinarySHA256 string `json:"binary_sha256"`
	Normalized   string `json:"normalized"`
	Raw          string `json:"raw"`
}

type VerificationBinding struct {
	Plugin                 VerificationPlugin `json:"plugin"`
	CLIVersion             VerificationCLI    `json:"cli_version"`
	ConfigSHA256           string             `json:"config_sha256"`
	AuthSelectorSHA256     string             `json:"auth_selector_sha256"`
	AuthMode               registry.AuthMode  `json:"auth_mode"`
	AllowNativeAuthRefresh bool               `json:"allow_native_auth_refresh"`
}

type VerificationRecord struct {
	VerificationBinding `json:",embed"`
	Mode                registry.VerificationMode    `json:"mode"`
	Summary             registry.VerificationSummary `json:"summary"`
	Gates               []registry.GateResult        `json:"gates"`
	VerifiedAt          time.Time                    `json:"verified_at"`
}

// NewVerificationBinding uses effective configuration, preserving JSON numbers
// while ignoring insignificant member order and whitespace. It stores a hash
// of the selector so auth source paths and environment names need not be
// carried by the verification report.
func NewVerificationBinding(plugin registry.PluginMetadata, cli registry.CLIVersionReport, config json.RawMessage, auth registry.AuthSelector) (VerificationBinding, error) {
	if !validObject(config) {
		return VerificationBinding{}, errors.New("verification requires an effective configuration object")
	}
	var object map[string]any
	decoder := json.NewDecoder(bytes.NewReader(config))
	decoder.UseNumber()
	if err := decoder.Decode(&object); err != nil {
		return VerificationBinding{}, errors.New("could not decode effective verification configuration")
	}
	canonical, err := json.Marshal(object)
	if err != nil {
		return VerificationBinding{}, errors.New("could not encode effective verification configuration")
	}
	if err := auth.Validate(); err != nil || !auth.Mode.Valid() {
		return VerificationBinding{}, errors.New("verification requires a resolved authentication selector")
	}
	selector, err := json.Marshal(auth)
	if err != nil {
		return VerificationBinding{}, err
	}
	return VerificationBinding{
		Plugin: verificationPlugin(plugin.ManifestSHA256, plugin.EntrySHA256, plugin.PluginVersion, plugin.ProtocolVersion),
		CLIVersion: VerificationCLI{
			BinaryPath: cli.BinaryPath, BinarySHA256: cli.BinarySHA256, Normalized: cli.Normalized, Raw: cli.Raw,
		},
		ConfigSHA256: fmt.Sprintf("%x", sha256.Sum256(canonical)), AuthSelectorSHA256: fmt.Sprintf("%x", sha256.Sum256(selector)),
		AuthMode: auth.Mode, AllowNativeAuthRefresh: auth.AllowNativeAuthRefresh,
	}, nil
}

func verificationPlugin(manifestSHA, entrySHA, version, protocol string) VerificationPlugin {
	return VerificationPlugin{ManifestSHA256: manifestSHA, EntrySHA256: entrySHA, PluginVersion: version, ProtocolVersion: protocol}
}

func (r VerificationRecord) ValidateBinding(current VerificationBinding) registry.VerificationStatus {
	status := registry.VerificationStatus{Status: "stale", Mode: r.Mode}
	if err := r.validate(); err != nil {
		status.Reason = "Stored verification evidence is invalid."
		return status
	}
	switch {
	case r.Plugin != current.Plugin:
		status.Reason = "Plugin identity changed."
	case r.CLIVersion != current.CLIVersion:
		status.Reason = "Target CLI identity changed."
	case r.ConfigSHA256 != current.ConfigSHA256:
		status.Reason = "Effective configuration changed."
	case r.AuthMode != current.AuthMode || r.AllowNativeAuthRefresh != current.AllowNativeAuthRefresh || r.AuthSelectorSHA256 != current.AuthSelectorSHA256:
		status.Reason = "Authentication selector changed."
	default:
		status.Status = "valid"
		status.OK = r.Summary.OK
		status.LiveAuthVerified = status.OK && r.Summary.LiveAuthVerified
		if !status.OK {
			status.Reason = "Required environment verification gates did not pass."
		}
	}
	return status
}

func (r VerificationRecord) validate() error {
	if r.Mode != registry.VerificationOffline && r.Mode != registry.VerificationLive {
		return errors.New("invalid verification record mode")
	}
	if !validSHA256(r.Plugin.ManifestSHA256) || !validSHA256(r.Plugin.EntrySHA256) || r.Plugin.ProtocolVersion != cepp.ProtocolVersion ||
		!validSHA256(r.ConfigSHA256) || !validSHA256(r.AuthSelectorSHA256) || !r.AuthMode.Valid() || r.VerifiedAt.IsZero() {
		return errors.New("invalid verification record binding")
	}
	if _, err := registry.ParseSemVer(r.Plugin.PluginVersion); err != nil {
		return errors.New("invalid verification record plugin version")
	}
	summary := registry.SummarizeVerification(r.Mode, r.Gates, r.Summary.LiveAuthVerified)
	if len(summary.PassedGates)+len(summary.FailedGates)+len(summary.UnverifiedGates) != 8 || len(r.Gates) != 8 ||
		summary.OK != r.Summary.OK || summary.LiveAuthVerified != r.Summary.LiveAuthVerified ||
		!slices.Equal(summary.PassedGates, r.Summary.PassedGates) || !slices.Equal(summary.FailedGates, r.Summary.FailedGates) ||
		!slices.Equal(summary.UnverifiedGates, r.Summary.UnverifiedGates) {
		return errors.New("verification record summary disagrees with the gates")
	}
	if r.Summary.LiveAuthVerified && (r.AuthMode == registry.AuthNone || r.Mode != registry.VerificationLive) {
		return errors.New("invalid live authentication claim in verification record")
	}
	if summary.OK && (!filepath.IsAbs(r.CLIVersion.BinaryPath) || !validSHA256(r.CLIVersion.BinarySHA256) ||
		r.CLIVersion.Raw == "" || r.CLIVersion.Normalized == "") {
		return errors.New("passing verification requires a bound target CLI version")
	}
	return nil
}

func (s *Store) SaveVerification(ctx context.Context, name string, record VerificationRecord) error {
	if err := s.checkName(name); err != nil {
		return err
	}
	if record.VerifiedAt.IsZero() {
		record.VerifiedAt = time.Now().UTC()
	}
	if err := record.validate(); err != nil {
		return err
	}
	root, lock, err := s.lockRoot(ctx, hostfs.Exclusive)
	if err != nil {
		return err
	}
	defer root.Close()
	defer lock.Close()
	recordOnDisk, err := s.inspect(ctx, root, name)
	if err != nil {
		return err
	}
	return publishVerification(ctx, root, name, recordOnDisk, record)
}

// publishVerification also accepts a checked candidate while the target
// store is locked. The binding only becomes usable with matching binaries.
func publishVerification(ctx context.Context, root *os.Root, name string, recordOnDisk PluginRecord, record VerificationRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(data) > maxVerificationBytes {
		return errors.New("verification record exceeds its size limit")
	}
	manifest := recordOnDisk.Manifest
	if record.Plugin != verificationPlugin(recordOnDisk.ManifestSHA256, manifest.EntrySHA256, manifest.PluginVersion, manifest.ProtocolVersion) {
		return ErrPluginChanged
	}
	if !slices.Contains(manifest.AuthContract.SupportedModes, record.AuthMode) ||
		(record.AllowNativeAuthRefresh && (!manifest.AuthContract.SupportsNativeAuthRefresh ||
			(record.AuthMode != registry.AuthFile && record.AuthMode != registry.AuthIsolatedLogin && record.AuthMode != registry.AuthNativeAmbient))) {
		return errors.New("verification authentication binding disagrees with the installed auth contract")
	}
	if err := root.Mkdir(verificationDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	dir, err := openDir(root, verificationDir, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	// Keep the latest attempt at the original path for diagnostics and
	// migrate previous records lazily under the same exclusive lock.
	if err := dir.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	index, err := openDir(dir, name, true)
	if err != nil {
		return err
	}
	defer index.Close()
	previous, err := readVerification(dir, name+".json")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil && (previous.VerificationBinding != record.VerificationBinding || record.offlineOnly()) {
		if !previous.offlineOnly() || !hasDecisiveRecord(index, previous.VerificationBinding) {
			old, err := json.Marshal(previous)
			if err != nil {
				return err
			}
			if err := writeVerification(index, previous.key(), old); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writeVerification(dir, name+".json", data); err != nil {
		return err
	}
	return syncDir(root, ".")
}

func (b VerificationBinding) key() string {
	data, _ := json.Marshal(b) // only strings and a boolean
	return fmt.Sprintf("%x.json", sha256.Sum256(data))
}

func (r VerificationRecord) offlineOnly() bool {
	return r.Mode == registry.VerificationOffline && len(r.Summary.FailedGates) == 0
}

func hasDecisiveRecord(index *os.Root, binding VerificationBinding) bool {
	r, err := readVerification(index, binding.key())
	return err == nil && r.VerificationBinding == binding && !r.offlineOnly()
}

func writeVerification(dir *os.Root, path string, data []byte) error {
	temp := ".verification-" + rand.Text()
	defer dir.Remove(temp)
	if err := writeFile(dir, temp, bytes.NewReader(data), 0o600); err != nil {
		return err
	}
	if err := dir.Rename(temp, path); err != nil {
		return err
	}
	return syncDir(dir, ".")
}

func (s *Store) LoadVerification(ctx context.Context, name string) (VerificationRecord, error) {
	return s.loadVerification(ctx, name, nil)
}

// BoundVerification returns the effective record, or the latest attempt
// for a useful stale-binding diagnostic if there is no match.
func (s *Store) BoundVerification(ctx context.Context, name string, binding VerificationBinding) (VerificationRecord, error) {
	return s.loadVerification(ctx, name, &binding)
}

func (s *Store) loadVerification(ctx context.Context, name string, binding *VerificationBinding) (VerificationRecord, error) {
	if err := s.checkName(name); err != nil {
		return VerificationRecord{}, err
	}
	root, lock, err := s.lockRoot(ctx, hostfs.Shared)
	if err != nil {
		return VerificationRecord{}, err
	}
	defer root.Close()
	defer lock.Close()
	if _, err := statInstalled(root, name); err != nil {
		return VerificationRecord{}, err
	}
	dir, err := openDir(root, verificationDir, true)
	if err != nil {
		return VerificationRecord{}, err
	}
	defer dir.Close()
	latest, err := readVerification(dir, name+".json")
	if err != nil || binding == nil || (latest.VerificationBinding == *binding && !latest.offlineOnly()) {
		return latest, err
	}
	index, err := openDir(dir, name, true)
	if errors.Is(err, fs.ErrNotExist) {
		return latest, nil
	}
	if err != nil {
		return VerificationRecord{}, err
	}
	defer index.Close()
	previous, err := readVerification(index, binding.key())
	if errors.Is(err, fs.ErrNotExist) {
		return latest, nil
	}
	if err != nil {
		return VerificationRecord{}, err
	}
	if previous.VerificationBinding != *binding {
		return VerificationRecord{}, errors.New("verification index mismatch")
	}
	if latest.VerificationBinding == *binding && previous.Mode != registry.VerificationLive && len(previous.Summary.FailedGates) == 0 {
		return latest, nil
	}
	return previous, nil
}

func readVerification(dir *os.Root, path string) (VerificationRecord, error) {
	file, err := openRegular(dir, path, hostfs.PrivateFile)
	if err != nil {
		return VerificationRecord{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxVerificationBytes+1))
	if err != nil {
		return VerificationRecord{}, err
	}
	var record VerificationRecord
	if len(data) > maxVerificationBytes || cepp.DecodeObject(data, &record) != nil {
		return VerificationRecord{}, errors.New("invalid verification record JSON")
	}
	if err := record.validate(); err != nil {
		return VerificationRecord{}, err
	}
	return record, nil
}

// invalidateVerification requires the exclusive plugin store lock.
func invalidateVerification(root *os.Root, name string) error {
	dir, err := openDir(root, verificationDir, true)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.RemoveAll(name); err != nil {
		return err
	}
	if err := dir.Remove(name + ".json"); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncDir(dir, ".")
}

func (e *pluginExecutor) verificationStatus(ctx context.Context, config json.RawMessage, auth registry.AuthSelector, cli *registry.CLIVersionReport) registry.VerificationStatus {
	if cli == nil || !cli.ProbeOK {
		return registry.VerificationStatus{Status: "stale", Reason: "Current target CLI identity could not be established."}
	}
	plugin := e.record.Manifest
	binding, err := NewVerificationBinding(registry.PluginMetadata{
		ManifestSHA256: e.record.ManifestSHA256, EntrySHA256: plugin.EntrySHA256,
		ProtocolVersion: plugin.ProtocolVersion, PluginVersion: plugin.PluginVersion,
	}, *cli, config, auth)
	if err != nil {
		return registry.VerificationStatus{Status: "stale", Reason: "Current verification binding could not be established."}
	}
	record, err := e.store.BoundVerification(ctx, e.Name(), binding)
	if errors.Is(err, fs.ErrNotExist) {
		return registry.VerificationStatus{Status: "missing"}
	}
	if err != nil {
		return registry.VerificationStatus{Status: "stale", Reason: "Stored verification evidence could not be read."}
	}
	return record.ValidateBinding(binding)
}
