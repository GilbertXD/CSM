package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"syscall"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/audit"
	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/cepp"
)

const (
	auditDir      = ".audits"
	maxAuditBytes = 2 << 20
)

// AuditBinding binds capability audit evidence to the plugin, target CLI,
// config, auth selector, catalog version, host policy, policy digest, and
// runtime environment fingerprint. Legacy .verifications files are never mutated.
type AuditBinding struct {
	VerificationBinding `json:",embed"`
	CatalogVersion      string `json:"catalog_version"`
	HostPolicyVersion   string `json:"host_policy_version"`
	PolicyDigest        string `json:"policy_digest,omitempty"`
	RuntimeFingerprint  string `json:"runtime_fingerprint"`
}

// AuditRecord persists per-capability evidence separately from .verifications.
type AuditRecord struct {
	AuditBinding `json:",embed"`
	Capabilities []audit.CapabilityRecord `json:"capabilities"`
	AuditedAt    time.Time                `json:"audited_at"`
	Checksum     string                   `json:"checksum,omitzero"`
}

// DefaultRuntimeFingerprint captures host OS, architecture, and sandbox owner.
func DefaultRuntimeFingerprint(sandboxOwner cepp.SandboxOwner) string {
	return fmt.Sprintf("%s/%s/sandbox=%s", runtime.GOOS, runtime.GOARCH, sandboxOwner)
}

// NewAuditBinding constructs a canonical AuditBinding for the given selection.
func NewAuditBinding(vb VerificationBinding, policyDigest string, sandboxOwner cepp.SandboxOwner) AuditBinding {
	return AuditBinding{
		VerificationBinding: vb,
		CatalogVersion:      audit.CatalogVersion,
		HostPolicyVersion:   audit.HostPolicyVersion,
		PolicyDigest:        policyDigest,
		RuntimeFingerprint:  DefaultRuntimeFingerprint(sandboxOwner),
	}
}

func (b AuditBinding) key() string {
	data, _ := json.Marshal(b)
	return fmt.Sprintf("%x.json", sha256.Sum256(data))
}

func (r AuditRecord) digest() string {
	copyRec := r
	copyRec.Checksum = ""
	data, _ := json.Marshal(copyRec)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (r AuditRecord) validate() error {
	if !validSHA256(r.Plugin.ManifestSHA256) || !validSHA256(r.Plugin.EntrySHA256) ||
		r.Plugin.ProtocolVersion != cepp.ProtocolVersion ||
		!validSHA256(r.ConfigSHA256) || !validSHA256(r.AuthSelectorSHA256) ||
		!r.AuthMode.Valid() || r.AuditedAt.IsZero() {
		return errors.New("invalid audit record binding")
	}
	if _, err := registry.ParseSemVer(r.Plugin.PluginVersion); err != nil {
		return errors.New("invalid audit record plugin version")
	}
	if r.CatalogVersion == "" || r.HostPolicyVersion == "" || r.RuntimeFingerprint == "" {
		return errors.New("invalid audit record metadata")
	}
	if r.Checksum == "" || r.Checksum != r.digest() {
		return errors.New("audit record checksum mismatch")
	}
	seen := make(map[string]bool, len(r.Capabilities))
	for _, rec := range r.Capabilities {
		if rec.Capability == "" || seen[rec.Capability] || !rec.Status.Valid() {
			return errors.New("invalid capability entry in audit record")
		}
		seen[rec.Capability] = true
		if rec.EvidenceDigest != "" && rec.EvidenceDigest != rec.ComputeDigest() {
			return fmt.Errorf("evidence digest mismatch for capability %q", rec.Capability)
		}
	}
	return nil
}

// ValidateBinding compares a persisted AuditRecord against a current binding.
func (r AuditRecord) ValidateBinding(current AuditBinding) (bool, string) {
	if err := r.validate(); err != nil {
		return false, err.Error()
	}
	switch {
	case r.Plugin != current.Plugin:
		return false, "Plugin identity changed."
	case r.CLIVersion != current.CLIVersion:
		return false, "Target CLI identity changed."
	case r.ConfigSHA256 != current.ConfigSHA256:
		return false, "Effective configuration changed."
	case r.AuthMode != current.AuthMode || r.AllowNativeAuthRefresh != current.AllowNativeAuthRefresh || r.AuthSelectorSHA256 != current.AuthSelectorSHA256:
		return false, "Authentication selector changed."
	case r.CatalogVersion != current.CatalogVersion:
		return false, fmt.Sprintf("Capability catalog version changed (%s -> %s).", r.CatalogVersion, current.CatalogVersion)
	case r.HostPolicyVersion != current.HostPolicyVersion:
		return false, "Host audit policy version changed."
	case r.PolicyDigest != current.PolicyDigest:
		return false, "Adapter policy description changed."
	case r.RuntimeFingerprint != current.RuntimeFingerprint:
		return false, "Runtime environment fingerprint changed."
	default:
		return true, ""
	}
}

// SaveAudit atomically persists a validated AuditRecord under .audits/ without
// touching .verifications/.
func (s *Store) SaveAudit(ctx context.Context, name string, record AuditRecord) error {
	if err := s.checkName(name); err != nil {
		return err
	}
	if record.AuditedAt.IsZero() {
		record.AuditedAt = time.Now().UTC()
	}
	for i := range record.Capabilities {
		record.Capabilities[i].EvidenceDigest = record.Capabilities[i].ComputeDigest()
	}
	record.Checksum = record.digest()
	if err := record.validate(); err != nil {
		return err
	}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer root.Close()
	defer lock.Close()
	installed, err := s.inspect(ctx, root, name)
	if err != nil {
		return err
	}
	manifest := installed.Manifest
	if record.Plugin != verificationPlugin(installed.ManifestSHA256, manifest.EntrySHA256, manifest.PluginVersion, manifest.ProtocolVersion) {
		return ErrPluginChanged
	}
	if !slices.Contains(manifest.AuthContract.SupportedModes, record.AuthMode) {
		return errors.New("audit authentication binding disagrees with installed auth contract")
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(data) > maxAuditBytes {
		return errors.New("audit record exceeds size limit")
	}
	if err := root.Mkdir(auditDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	dir, err := openDir(root, auditDir, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	index, err := openDir(dir, name, true)
	if err != nil {
		return err
	}
	defer index.Close()
	if err := writeVerification(index, record.AuditBinding.key(), data); err != nil {
		return err
	}
	if err := writeVerification(dir, name+".json", data); err != nil {
		return err
	}
	return syncDir(root, ".")
}

// LoadAudit returns the latest saved AuditRecord for historical/static summary
// without launching the plugin.
func (s *Store) LoadAudit(ctx context.Context, name string) (AuditRecord, error) {
	return s.loadAudit(ctx, name, nil)
}

// BoundAudit returns the AuditRecord matching binding, or falls back to the
// latest record for stale-binding diagnostics.
func (s *Store) BoundAudit(ctx context.Context, name string, binding AuditBinding) (AuditRecord, error) {
	return s.loadAudit(ctx, name, &binding)
}

func (s *Store) loadAudit(ctx context.Context, name string, binding *AuditBinding) (AuditRecord, error) {
	if err := s.checkName(name); err != nil {
		return AuditRecord{}, err
	}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
	if err != nil {
		return AuditRecord{}, err
	}
	defer root.Close()
	defer lock.Close()
	if _, err := statInstalled(root, name); err != nil {
		return AuditRecord{}, err
	}
	dir, err := openDir(root, auditDir, true)
	if err != nil {
		return AuditRecord{}, err
	}
	defer dir.Close()
	if binding != nil {
		index, indexErr := openDir(dir, name, true)
		if indexErr == nil {
			defer index.Close()
			if exact, exactErr := readAudit(index, binding.key()); exactErr == nil && exact.AuditBinding == *binding {
				return exact, nil
			}
		}
	}
	return readAudit(dir, name+".json")
}

func readAudit(dir *os.Root, path string) (AuditRecord, error) {
	file, err := openRegular(dir, path, privateFile)
	if err != nil {
		return AuditRecord{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxAuditBytes+1))
	if err != nil {
		return AuditRecord{}, err
	}
	var record AuditRecord
	if len(data) > maxAuditBytes || cepp.DecodeObject(data, &record) != nil {
		return AuditRecord{}, errors.New("invalid audit record JSON")
	}
	if err := record.validate(); err != nil {
		return AuditRecord{}, err
	}
	return record, nil
}

// invalidateAudit requires the exclusive plugin store lock.
func invalidateAudit(root *os.Root, name string) error {
	dir, err := openDir(root, auditDir, true)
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
