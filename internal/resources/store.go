// Package resources implements CSM's user-level content-addressed resource
// store for reusable skills, MCP declarations, rules, and system instructions.
package resources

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
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/internal/instance"
)

const (
	SchemaVersion = 1

	indexFileName     = "index.json"
	objectsDirName    = "objects"
	lockFileName      = ".resources.lock"
	stagingPrefix     = ".staging-"
	maxIndexBytes     = 8 << 20
	maxInstructionSz  = 256 << 10
	maxMCPBytes       = 1 << 20
	maxFileBytes      = 4 << 20
	maxTreeTotalBytes = 16 << 20
	maxTreeFiles      = 256
)

// Type is one of the four managed resource kinds.
type Type string

const (
	TypeSkill        Type = "skill"
	TypeMCP          Type = "mcp"
	TypeRules        Type = "rules"
	TypeInstructions Type = "instructions"
)

func (t Type) Valid() bool {
	switch t {
	case TypeSkill, TypeMCP, TypeRules, TypeInstructions:
		return true
	}
	return false
}

var (
	namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

	ErrNotFound        = errors.New("resource not found")
	ErrAlreadyExists   = errors.New("resource already exists")
	ErrVersionConflict = errors.New("resource version conflict")
	ErrPreviewStale    = errors.New("resource preview digest is stale")
	ErrInUse           = errors.New("resource is referenced by an active instance")
	ErrCorruptStore    = errors.New("resource store integrity error")
)

type codedError struct {
	code string
	err  error
}

func (e codedError) Error() string     { return e.err.Error() }
func (e codedError) Unwrap() error     { return e.err }
func (e codedError) ErrorCode() string { return e.code }

func ValidName(name string) bool {
	return namePattern.MatchString(name) && name != "." && name != ".." && !strings.Contains(name, "..")
}

// ParseID splits a stable resource ID of the form "<type>/<name>".
func ParseID(id string) (Type, string, error) {
	rawType, name, ok := strings.Cut(id, "/")
	if !ok {
		return "", "", fmt.Errorf("invalid resource ID %q (expected <type>/<name>)", id)
	}
	t := Type(rawType)
	if !t.Valid() || !ValidName(name) {
		return "", "", fmt.Errorf("invalid resource ID %q", id)
	}
	return t, name, nil
}

// FormatID builds a canonical resource ID.
func FormatID(t Type, name string) string {
	return string(t) + "/" + name
}

// Provenance records where a resource version came from without storing secrets.
type Provenance struct {
	Origin          string    `json:"origin,omitempty"`
	SourcePath      string    `json:"source_path,omitempty"`
	License         string    `json:"license,omitempty"`
	UpstreamVersion string    `json:"upstream_version,omitempty"`
	ImportedAt      time.Time `json:"imported_at"`
}

// FileEntry describes one canonical file inside a content-addressed object.
type FileEntry struct {
	Path   string `json:"path"`
	Mode   string `json:"mode"` // "0600" or "0700"
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Version records one immutable published version of a resource.
type Version struct {
	Version      int         `json:"version"`
	SHA256       string      `json:"sha256"`
	SizeBytes    int64       `json:"size_bytes"`
	FileCount    int         `json:"file_count"`
	Files        []FileEntry `json:"files,omitempty"`
	Provenance   Provenance  `json:"provenance"`
	CreatedAt    time.Time   `json:"created_at"`
	Deduplicated bool        `json:"deduplicated"`
}

// Entry is one logical resource tracked in index.json.
type Entry struct {
	ID             string    `json:"id"`
	Type           Type      `json:"type"`
	Name           string    `json:"name"`
	Purpose        string    `json:"purpose,omitempty"`
	CurrentVersion int       `json:"current_version"`
	Removed        bool      `json:"removed,omitempty"`
	RemovedAt      time.Time `json:"removed_at,omitzero"`
	Versions       []Version `json:"versions"`
}

func (e Entry) Version(n int) (Version, bool) {
	if n == 0 {
		n = e.CurrentVersion
	}
	for _, v := range e.Versions {
		if v.Version == n {
			return v, true
		}
	}
	return Version{}, false
}

type storeIndex struct {
	SchemaVersion int              `json:"schema_version"`
	Resources     map[string]Entry `json:"resources"`
	Checksum      string           `json:"checksum,omitzero"`
}

func (idx storeIndex) computeChecksum() string {
	copyIdx := idx
	copyIdx.Checksum = ""
	data, _ := json.Marshal(copyIdx)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (idx storeIndex) validate() error {
	if idx.SchemaVersion != SchemaVersion || idx.Resources == nil {
		return fmt.Errorf("%w: invalid schema version or missing resources map", ErrCorruptStore)
	}
	if idx.Checksum != idx.computeChecksum() {
		return fmt.Errorf("%w: index.json checksum mismatch", ErrCorruptStore)
	}
	for id, entry := range idx.Resources {
		t, name, err := ParseID(id)
		if err != nil || entry.ID != id || entry.Type != t || entry.Name != name || entry.CurrentVersion < 1 || len(entry.Versions) == 0 {
			return fmt.Errorf("%w: invalid resource entry %q", ErrCorruptStore, id)
		}
		if _, ok := entry.Version(entry.CurrentVersion); !ok {
			return fmt.Errorf("%w: missing current version for %q", ErrCorruptStore, id)
		}
	}
	return nil
}

// Store manages a private user-level resource library.
type Store struct {
	dir string
}

// DefaultDir returns ~/.csm/resources.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".csm", "resources"), nil
}

// ResolveDir resolves CLI flag > CSM_RESOURCES_DIR > ~/.csm/resources without
// creating the directory.
func ResolveDir(explicit string) (string, error) {
	dir := strings.TrimSpace(explicit)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("CSM_RESOURCES_DIR"))
	}
	if dir == "" {
		var err error
		dir, err = DefaultDir()
		if err != nil {
			return "", err
		}
	}
	return filepath.Abs(dir)
}

// New resolves a Store handle without creating any directories on disk.
func New(dir string) (*Store, error) {
	resolved, err := ResolveDir(dir)
	if err != nil {
		return nil, err
	}
	return &Store{dir: resolved}, nil
}

func (s *Store) Dir() string { return s.dir }

// ListItem is the summary returned by List.
type ListItem struct {
	ID             string    `json:"id"`
	Type           Type      `json:"type"`
	Name           string    `json:"name"`
	Purpose        string    `json:"purpose,omitempty"`
	CurrentVersion int       `json:"current_version"`
	SHA256         string    `json:"sha256"`
	SizeBytes      int64     `json:"size_bytes"`
	FileCount      int       `json:"file_count"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// AddOptions configures resource import/registration.
type AddOptions struct {
	Type            Type
	Name            string
	FromPath        string
	Purpose         string
	Origin          string
	License         string
	UpstreamVersion string
}

// AddResult reports the outcome of Add or Update.
type AddResult struct {
	ID           string  `json:"id"`
	Type         Type    `json:"type"`
	Name         string  `json:"name"`
	Version      int     `json:"version"`
	SHA256       string  `json:"sha256"`
	Deduplicated bool    `json:"deduplicated"`
	NoChange     bool    `json:"no_change,omitempty"`
	Entry        Version `json:"version_detail"`
}

// UpdateOptions configures optimistic-locked updates.
type UpdateOptions struct {
	ID              string
	FromPath        string
	IfVersion       int
	Purpose         string
	Origin          string
	License         string
	UpstreamVersion string
}

// ReferenceInfo describes a discovered reference from an Instance or Run.
type ReferenceInfo struct {
	Kind    string `json:"kind"` // "instance" or "run"
	ID      string `json:"id"`
	Version int    `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Active  bool   `json:"active,omitempty"`
	Root    string `json:"root"`
}

// ScanScope documents which roots were inspected and what remains outside coverage.
type ScanScope struct {
	ScannedRoots  []string `json:"scanned_roots"`
	UnknownScopes []string `json:"unknown_scopes"`
	ScanErrors    []string `json:"scan_errors,omitempty"`
}

// InspectResult is returned by Inspect.
type InspectResult struct {
	Entry           Entry             `json:"entry"`
	SelectedVersion Version           `json:"selected_version"`
	RedactedContent map[string]string `json:"redacted_content"`
	References      []ReferenceInfo   `json:"references"`
	Scope           ScanScope         `json:"scope"`
	IntegrityOK     bool              `json:"integrity_ok"`
	IntegrityError  string            `json:"integrity_error,omitempty"`
}

// RemoveResult reports preview or applied removal.
type RemoveResult struct {
	ID            string          `json:"id"`
	CurrentVer    int             `json:"current_version"`
	Applied       bool            `json:"applied"`
	PreviewDigest string          `json:"preview_digest"`
	References    []ReferenceInfo `json:"references"`
	Scope         ScanScope       `json:"scope"`
	BlockedBy     []string        `json:"blocked_by,omitempty"`
	Note          string          `json:"note"`
}

// PruneCandidate describes one object considered during prune.
type PruneCandidate struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	Reason    string `json:"reason"`
	Action    string `json:"action"` // "delete" or "skip"
}

// PruneResult reports preview or applied garbage collection.
type PruneResult struct {
	Applied            bool             `json:"applied"`
	PreviewDigest      string           `json:"preview_digest"`
	Candidates         []PruneCandidate `json:"candidates"`
	Skipped            []PruneCandidate `json:"skipped"`
	EstimatedFreeBytes int64            `json:"estimated_free_bytes"`
	FreedBytes         int64            `json:"freed_bytes"`
	Scope              ScanScope        `json:"scope"`
}

// List searches active (non-removed) resources. An empty/nonexistent store
// returns an empty slice without creating the directory.
func (s *Store) List(ctx context.Context, filterType Type, query string) ([]ListItem, error) {
	if filterType != "" && !filterType.Valid() {
		return nil, fmt.Errorf("invalid resource type %q", filterType)
	}
	idx, exists, err := s.readIndexReadOnly(ctx)
	if err != nil {
		return nil, err
	}
	items := []ListItem{}
	if !exists {
		return items, nil
	}
	q := strings.ToLower(strings.TrimSpace(query))
	ids := make([]string, 0, len(idx.Resources))
	for id := range idx.Resources {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		entry := idx.Resources[id]
		if entry.Removed {
			continue
		}
		if filterType != "" && entry.Type != filterType {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(entry.ID), q) &&
			!strings.Contains(strings.ToLower(entry.Name), q) &&
			!strings.Contains(strings.ToLower(entry.Purpose), q) {
			continue
		}
		cur, ok := entry.Version(entry.CurrentVersion)
		if !ok {
			continue
		}
		items = append(items, ListItem{
			ID:             entry.ID,
			Type:           entry.Type,
			Name:           entry.Name,
			Purpose:        entry.Purpose,
			CurrentVersion: entry.CurrentVersion,
			SHA256:         cur.SHA256,
			SizeBytes:      cur.SizeBytes,
			FileCount:      cur.FileCount,
			UpdatedAt:      cur.CreatedAt,
		})
	}
	return items, nil
}

// Add imports a new resource from local disk into the store.
func (s *Store) Add(ctx context.Context, opts AddOptions) (AddResult, error) {
	if !opts.Type.Valid() {
		return AddResult{}, fmt.Errorf("invalid resource type %q", opts.Type)
	}
	if !ValidName(opts.Name) {
		return AddResult{}, fmt.Errorf("invalid resource name %q", opts.Name)
	}
	if strings.TrimSpace(opts.FromPath) == "" {
		return AddResult{}, errors.New("--from path is required")
	}
	payload, err := readAndValidateSource(opts.Type, opts.Name, opts.FromPath)
	if err != nil {
		return AddResult{}, err
	}
	return s.commitAddOrUpdate(ctx, FormatID(opts.Type, opts.Name), opts.Type, opts.Name, payload, opts.Purpose, opts.Origin, opts.FromPath, opts.License, opts.UpstreamVersion, 0, false)
}

// Update publishes a new version of an existing resource under optimistic
// version locking (--if-version N). Identical content creates no hollow version.
func (s *Store) Update(ctx context.Context, opts UpdateOptions) (AddResult, error) {
	t, name, err := ParseID(opts.ID)
	if err != nil {
		return AddResult{}, err
	}
	if opts.IfVersion < 1 {
		return AddResult{}, errors.New("--if-version must be >= 1")
	}
	if strings.TrimSpace(opts.FromPath) == "" {
		return AddResult{}, errors.New("--from path is required")
	}
	payload, err := readAndValidateSource(t, name, opts.FromPath)
	if err != nil {
		return AddResult{}, err
	}
	return s.commitAddOrUpdate(ctx, opts.ID, t, name, payload, opts.Purpose, opts.Origin, opts.FromPath, opts.License, opts.UpstreamVersion, opts.IfVersion, true)
}

func (s *Store) commitAddOrUpdate(
	ctx context.Context,
	id string,
	resType Type,
	name string,
	payload validatedPayload,
	purpose, origin, fromPath, license, upstreamVer string,
	ifVersion int,
	isUpdate bool,
) (AddResult, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return AddResult{}, err
	}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_EX)
	if err != nil {
		return AddResult{}, err
	}
	defer root.Close()
	defer lock.Close()

	cleanupStaleStaging(root)

	idx, exists, err := readIndexFromRoot(root)
	if err != nil {
		return AddResult{}, err
	}
	if !exists {
		idx = storeIndex{SchemaVersion: SchemaVersion, Resources: map[string]Entry{}}
	}

	existing, found := idx.Resources[id]
	if isUpdate {
		if !found || existing.Removed {
			return AddResult{}, codedError{"resource_not_found", fmt.Errorf("%w: %s", ErrNotFound, id)}
		}
		if existing.CurrentVersion != ifVersion {
			return AddResult{}, codedError{"version_conflict", fmt.Errorf("%w: %s is at version %d, expected %d", ErrVersionConflict, id, existing.CurrentVersion, ifVersion)}
		}
		cur, _ := existing.Version(existing.CurrentVersion)
		if cur.SHA256 == payload.digest {
			// Same content: do not create an empty/hollow version.
			if purpose != "" && purpose != existing.Purpose {
				existing.Purpose = purpose
				idx.Resources[id] = existing
				if err := writeIndexAtomic(root, idx); err != nil {
					return AddResult{}, err
				}
			}
			return AddResult{
				ID:           id,
				Type:         resType,
				Name:         name,
				Version:      cur.Version,
				SHA256:       cur.SHA256,
				Deduplicated: true,
				NoChange:     true,
				Entry:        cur,
			}, nil
		}
	} else {
		if found && !existing.Removed {
			return AddResult{}, codedError{"resource_exists", fmt.Errorf("%w: %s (use resources update)", ErrAlreadyExists, id)}
		}
	}

	// Stage and atomically publish immutable content object under objects/<digest>.
	dedup, err := publishObject(root, payload)
	if err != nil {
		return AddResult{}, err
	}

	now := time.Now().UTC()
	absFrom, _ := filepath.Abs(fromPath)
	if origin == "" {
		origin = "local_import"
	}
	nextVersion := 1
	if found {
		nextVersion = existing.CurrentVersion + 1
	}
	ver := Version{
		Version:   nextVersion,
		SHA256:    payload.digest,
		SizeBytes: payload.totalBytes,
		FileCount: len(payload.files),
		Files:     payload.entries,
		Provenance: Provenance{
			Origin:          origin,
			SourcePath:      absFrom,
			License:         license,
			UpstreamVersion: upstreamVer,
			ImportedAt:      now,
		},
		CreatedAt:    now,
		Deduplicated: dedup,
	}

	entry := Entry{
		ID:             id,
		Type:           resType,
		Name:           name,
		Purpose:        purpose,
		CurrentVersion: nextVersion,
		Removed:        false,
		Versions:       []Version{ver},
	}
	if found {
		if entry.Purpose == "" {
			entry.Purpose = existing.Purpose
		}
		entry.Versions = append(slices.Clone(existing.Versions), ver)
	}
	idx.Resources[id] = entry
	if err := writeIndexAtomic(root, idx); err != nil {
		return AddResult{}, err
	}
	return AddResult{
		ID:           id,
		Type:         resType,
		Name:         name,
		Version:      ver.Version,
		SHA256:       ver.SHA256,
		Deduplicated: dedup,
		Entry:        ver,
	}, nil
}

// Resolve retrieves a specific (or current) version of an active resource and
// verifies its immutable content digest on disk before returning.
func (s *Store) Resolve(ctx context.Context, id string, version int) (Entry, Version, error) {
	if _, _, err := ParseID(id); err != nil {
		return Entry{}, Version{}, err
	}
	idx, exists, err := s.readIndexReadOnly(ctx)
	if err != nil {
		return Entry{}, Version{}, err
	}
	if !exists {
		return Entry{}, Version{}, codedError{"resource_not_found", fmt.Errorf("%w: %s", ErrNotFound, id)}
	}
	entry, ok := idx.Resources[id]
	if !ok || entry.Removed {
		return Entry{}, Version{}, codedError{"resource_not_found", fmt.Errorf("%w: %s", ErrNotFound, id)}
	}
	ver, ok := entry.Version(version)
	if !ok {
		return Entry{}, Version{}, codedError{"resource_version_not_found", fmt.Errorf("%w: %s version %d", ErrNotFound, id, version)}
	}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
	if err != nil {
		return Entry{}, Version{}, err
	}
	defer root.Close()
	defer lock.Close()
	if err := verifyObject(root, ver); err != nil {
		return Entry{}, Version{}, fmt.Errorf("%w: %s@v%d: %v", ErrCorruptStore, id, ver.Version, err)
	}
	return entry, ver, nil
}

// Materialize copies a verified resource version's immutable files into destDir
// (never symlinks) while verifying SHA-256 digests.
func (s *Store) Materialize(ctx context.Context, id string, version int, destDir string) (Entry, Version, error) {
	entry, ver, err := s.Resolve(ctx, id, version)
	if err != nil {
		return Entry{}, Version{}, err
	}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
	if err != nil {
		return Entry{}, Version{}, err
	}
	defer root.Close()
	defer lock.Close()

	files, err := readVerifiedObjectFiles(root, ver)
	if err != nil {
		return Entry{}, Version{}, err
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return Entry{}, Version{}, err
	}
	destRoot, err := os.OpenRoot(destDir)
	if err != nil {
		return Entry{}, Version{}, err
	}
	defer destRoot.Close()

	for _, f := range ver.Files {
		data := files[f.Path]
		if dir := filepath.Dir(f.Path); dir != "." {
			if err := destRoot.MkdirAll(dir, 0o700); err != nil {
				return Entry{}, Version{}, err
			}
		}
		mode := fs.FileMode(0o600)
		if f.Mode == "0700" {
			mode = 0o700
		}
		if err := writePrivateFile(destRoot, f.Path, data, mode); err != nil {
			return Entry{}, Version{}, err
		}
	}
	return entry, ver, nil
}

// ReadFiles returns the verified in-memory file bytes for a resource version.
func (s *Store) ReadFiles(ctx context.Context, id string, version int) (Entry, Version, map[string][]byte, error) {
	entry, ver, err := s.Resolve(ctx, id, version)
	if err != nil {
		return Entry{}, Version{}, nil, err
	}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
	if err != nil {
		return Entry{}, Version{}, nil, err
	}
	defer root.Close()
	defer lock.Close()
	files, err := readVerifiedObjectFiles(root, ver)
	return entry, ver, files, err
}

// Inspect shows manifest, redacted content, provenance, versions, and visible
// references across the supplied roots. Never creates an empty store dir.
func (s *Store) Inspect(ctx context.Context, id string, version int, instancesDir, stateDir string) (InspectResult, error) {
	if _, _, err := ParseID(id); err != nil {
		return InspectResult{}, err
	}
	idx, exists, err := s.readIndexReadOnly(ctx)
	if err != nil {
		return InspectResult{}, err
	}
	if !exists {
		return InspectResult{}, codedError{"resource_not_found", fmt.Errorf("%w: %s", ErrNotFound, id)}
	}
	entry, ok := idx.Resources[id]
	if !ok {
		return InspectResult{}, codedError{"resource_not_found", fmt.Errorf("%w: %s", ErrNotFound, id)}
	}
	ver, ok := entry.Version(version)
	if !ok {
		return InspectResult{}, codedError{"resource_version_not_found", fmt.Errorf("%w: %s version %d", ErrNotFound, id, version)}
	}
	refs, scope := scanReferences(instancesDir, stateDir, id, ver.SHA256)
	res := InspectResult{
		Entry:           entry,
		SelectedVersion: ver,
		RedactedContent: map[string]string{},
		References:      refs,
		Scope:           scope,
		IntegrityOK:     true,
	}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
	if err != nil {
		res.IntegrityOK = false
		res.IntegrityError = err.Error()
		return res, nil
	}
	defer root.Close()
	defer lock.Close()
	files, err := readVerifiedObjectFiles(root, ver)
	if err != nil {
		res.IntegrityOK = false
		res.IntegrityError = err.Error()
		return res, nil
	}
	for path, data := range files {
		res.RedactedContent[path] = redactContentPreview(entry.Type, data)
	}
	return res, nil
}

// Remove previews (default) or removes global visibility of a resource.
// Pinned Run snapshots continue working independently. Persistent Instance
// references block removal until unbound/rebound.
func (s *Store) Remove(ctx context.Context, id string, apply bool, ifVersion int, instancesDir, stateDir string) (RemoveResult, error) {
	if _, _, err := ParseID(id); err != nil {
		return RemoveResult{}, err
	}
	if !apply {
		idx, exists, err := s.readIndexReadOnly(ctx)
		if err != nil {
			return RemoveResult{}, err
		}
		if !exists {
			return RemoveResult{}, codedError{"resource_not_found", fmt.Errorf("%w: %s", ErrNotFound, id)}
		}
		entry, ok := idx.Resources[id]
		if !ok || entry.Removed {
			return RemoveResult{}, codedError{"resource_not_found", fmt.Errorf("%w: %s", ErrNotFound, id)}
		}
		if ifVersion > 0 && entry.CurrentVersion != ifVersion {
			return RemoveResult{}, codedError{"version_conflict", fmt.Errorf("%w: %s is at version %d, expected %d", ErrVersionConflict, id, entry.CurrentVersion, ifVersion)}
		}
		cur, _ := entry.Version(entry.CurrentVersion)
		refs, scope := scanReferences(instancesDir, stateDir, id, cur.SHA256)
		blocked := instanceBlockers(refs)
		return RemoveResult{
			ID:            id,
			CurrentVer:    entry.CurrentVersion,
			Applied:       false,
			PreviewDigest: digestJSON(map[string]any{"id": id, "version": entry.CurrentVersion, "sha": cur.SHA256, "refs": refs}),
			References:    refs,
			Scope:         scope,
			BlockedBy:     blocked,
			Note:          "Preview only. Pass --apply to remove global visibility; pinned Run snapshots remain unaffected.",
		}, nil
	}

	root, lock, err := s.lockRoot(ctx, syscall.LOCK_EX)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return RemoveResult{}, codedError{"resource_not_found", fmt.Errorf("%w: %s", ErrNotFound, id)}
		}
		return RemoveResult{}, err
	}
	defer root.Close()
	defer lock.Close()

	idx, exists, err := readIndexFromRoot(root)
	if err != nil {
		return RemoveResult{}, err
	}
	if !exists {
		return RemoveResult{}, codedError{"resource_not_found", fmt.Errorf("%w: %s", ErrNotFound, id)}
	}
	entry, ok := idx.Resources[id]
	if !ok || entry.Removed {
		return RemoveResult{}, codedError{"resource_not_found", fmt.Errorf("%w: %s", ErrNotFound, id)}
	}
	if ifVersion > 0 && entry.CurrentVersion != ifVersion {
		return RemoveResult{}, codedError{"version_conflict", fmt.Errorf("%w: %s is at version %d, expected %d", ErrVersionConflict, id, entry.CurrentVersion, ifVersion)}
	}
	cur, _ := entry.Version(entry.CurrentVersion)
	refs, scope := scanReferences(instancesDir, stateDir, id, cur.SHA256)
	blocked := instanceBlockers(refs)
	if len(blocked) > 0 {
		return RemoveResult{
			ID: id, CurrentVer: entry.CurrentVersion, Applied: false, References: refs, Scope: scope, BlockedBy: blocked,
			Note: "Unbind or rebind dependent instances before removing this resource.",
		}, codedError{"resource_in_use", fmt.Errorf("%w: referenced by instances %v", ErrInUse, blocked)}
	}
	entry.Removed = true
	entry.RemovedAt = time.Now().UTC()
	idx.Resources[id] = entry
	if err := writeIndexAtomic(root, idx); err != nil {
		return RemoveResult{}, err
	}
	return RemoveResult{
		ID:            id,
		CurrentVer:    entry.CurrentVersion,
		Applied:       true,
		PreviewDigest: digestJSON(map[string]any{"id": id, "version": entry.CurrentVersion, "sha": cur.SHA256, "refs": refs}),
		References:    refs,
		Scope:         scope,
		Note:          "Global visibility removed. Existing pinned Run snapshots remain intact. Use resources prune to reclaim unreferenced objects.",
	}, nil
}

// Prune previews (default) or reclaims unreferenced content objects from
// removed resources. Active resources, shared objects, staging imports, and
// objects with uncertain references are always protected.
func (s *Store) Prune(ctx context.Context, apply bool, expectedPreviewDigest, instancesDir, stateDir string) (PruneResult, error) {
	if !apply {
		idx, exists, err := s.readIndexReadOnly(ctx)
		if err != nil {
			return PruneResult{}, err
		}
		if !exists {
			_, scope := scanReferences(instancesDir, stateDir, "", "")
			res := PruneResult{
				Applied:    false,
				Candidates: []PruneCandidate{},
				Skipped:    []PruneCandidate{},
				Scope:      scope,
			}
			res.PreviewDigest = digestJSON(res.Candidates)
			return res, nil
		}
		root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
		if err != nil {
			return PruneResult{}, err
		}
		defer root.Close()
		defer lock.Close()
		return planPrune(root, idx, instancesDir, stateDir), nil
	}

	root, lock, err := s.lockRoot(ctx, syscall.LOCK_EX)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			_, scope := scanReferences(instancesDir, stateDir, "", "")
			res := PruneResult{Applied: true, Candidates: []PruneCandidate{}, Skipped: []PruneCandidate{}, Scope: scope}
			res.PreviewDigest = digestJSON(res.Candidates)
			return res, nil
		}
		return PruneResult{}, err
	}
	defer root.Close()
	defer lock.Close()

	idx, exists, err := readIndexFromRoot(root)
	if err != nil {
		return PruneResult{}, err
	}
	if !exists {
		_, scope := scanReferences(instancesDir, stateDir, "", "")
		res := PruneResult{Applied: true, Candidates: []PruneCandidate{}, Skipped: []PruneCandidate{}, Scope: scope}
		res.PreviewDigest = digestJSON(res.Candidates)
		return res, nil
	}

	plan := planPrune(root, idx, instancesDir, stateDir)
	if expectedPreviewDigest != "" && expectedPreviewDigest != plan.PreviewDigest {
		return plan, codedError{"preview_stale", fmt.Errorf("%w: recompute preview before --apply (got %s, current %s)", ErrPreviewStale, expectedPreviewDigest, plan.PreviewDigest)}
	}
	objRoot, err := openDir(root, objectsDirName, true)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return plan, err
	}
	var freed int64
	if objRoot != nil {
		defer objRoot.Close()
		for _, cand := range plan.Candidates {
			if cand.Action != "delete" {
				continue
			}
			if err := objRoot.RemoveAll(cand.SHA256); err != nil {
				return plan, err
			}
			freed += cand.SizeBytes
		}
		if err := syncDir(objRoot, "."); err != nil {
			return plan, err
		}
	}
	// Remove fully-pruned removed resource entries whose objects are all gone.
	deletedSet := make(map[string]bool, len(plan.Candidates))
	for _, c := range plan.Candidates {
		if c.Action == "delete" {
			deletedSet[c.SHA256] = true
		}
	}
	changed := false
	for id, entry := range idx.Resources {
		if !entry.Removed {
			continue
		}
		allPruned := true
		for _, v := range entry.Versions {
			if !deletedSet[v.SHA256] {
				allPruned = false
				break
			}
		}
		if allPruned {
			delete(idx.Resources, id)
			changed = true
		}
	}
	if changed {
		if err := writeIndexAtomic(root, idx); err != nil {
			return plan, err
		}
	}
	plan.Applied = true
	plan.FreedBytes = freed
	return plan, nil
}

func planPrune(root *os.Root, idx storeIndex, instancesDir, stateDir string) PruneResult {
	refs, scope := scanReferences(instancesDir, stateDir, "", "")
	activeDigests := map[string]string{}
	for _, entry := range idx.Resources {
		if entry.Removed {
			continue
		}
		for _, v := range entry.Versions {
			activeDigests[v.SHA256] = entry.ID
		}
	}
	refDigests := map[string]string{}
	for _, r := range refs {
		if r.Digest != "" {
			refDigests[r.Digest] = r.Kind + ":" + r.ID
		}
	}

	// Detect any active staging directories in the store.
	stagingActive := false
	if entries, err := fs.ReadDir(root.FS(), "."); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), stagingPrefix) {
				stagingActive = true
				break
			}
		}
	}

	res := PruneResult{
		Applied:    false,
		Candidates: []PruneCandidate{},
		Skipped:    []PruneCandidate{},
		Scope:      scope,
	}

	objRoot, err := openDir(root, objectsDirName, true)
	if err != nil {
		res.PreviewDigest = digestJSON(res.Candidates)
		return res
	}
	defer objRoot.Close()
	objEntries, err := fs.ReadDir(objRoot.FS(), ".")
	if err != nil {
		res.PreviewDigest = digestJSON(res.Candidates)
		return res
	}
	for _, e := range objEntries {
		if !e.IsDir() {
			continue
		}
		sha := e.Name()
		size := dirSize(objRoot, sha)
		if owner, ok := activeDigests[sha]; ok {
			res.Skipped = append(res.Skipped, PruneCandidate{SHA256: sha, SizeBytes: size, Action: "skip", Reason: "referenced by active resource " + owner})
			continue
		}
		if owner, ok := refDigests[sha]; ok {
			res.Skipped = append(res.Skipped, PruneCandidate{SHA256: sha, SizeBytes: size, Action: "skip", Reason: "referenced by " + owner})
			continue
		}
		if len(scope.ScanErrors) > 0 {
			res.Skipped = append(res.Skipped, PruneCandidate{SHA256: sha, SizeBytes: size, Action: "skip", Reason: "reference scan incomplete: " + strings.Join(scope.ScanErrors, "; ")})
			continue
		}
		if stagingActive {
			res.Skipped = append(res.Skipped, PruneCandidate{SHA256: sha, SizeBytes: size, Action: "skip", Reason: "active import staging present"})
			continue
		}
		res.Candidates = append(res.Candidates, PruneCandidate{
			SHA256:    sha,
			SizeBytes: size,
			Action:    "delete",
			Reason:    "unreferenced content object from removed or orphaned resource",
		})
		res.EstimatedFreeBytes += size
	}
	slices.SortFunc(res.Candidates, func(a, b PruneCandidate) int { return strings.Compare(a.SHA256, b.SHA256) })
	slices.SortFunc(res.Skipped, func(a, b PruneCandidate) int { return strings.Compare(a.SHA256, b.SHA256) })
	res.PreviewDigest = digestJSON(map[string]any{
		"candidates": res.Candidates,
		"active":     len(activeDigests),
		"refs":       len(refDigests),
	})
	return res
}

// --- Validation & Content-Addressed Storage Helpers ---

type validatedPayload struct {
	digest     string
	totalBytes int64
	entries    []FileEntry
	files      map[string][]byte
}

func readAndValidateSource(resType Type, name, fromPath string) (validatedPayload, error) {
	info, err := os.Lstat(fromPath)
	if err != nil {
		return validatedPayload{}, fmt.Errorf("inspect source %q: %w", fromPath, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return validatedPayload{}, errors.New("resource source must not be a symlink")
	}

	files := map[string][]byte{}
	modes := map[string]string{}
	var totalBytes int64

	switch resType {
	case TypeInstructions:
		if !info.Mode().IsRegular() {
			return validatedPayload{}, errors.New("instructions resource requires a regular UTF-8 file")
		}
		data, err := readSingleRegularFile(fromPath, maxInstructionSz)
		if err != nil {
			return validatedPayload{}, err
		}
		if !utf8.Valid(data) || strings.TrimSpace(string(data)) == "" {
			return validatedPayload{}, errors.New("instructions must be nonblank valid UTF-8")
		}
		files["instructions.md"] = data
		modes["instructions.md"] = "0600"
		totalBytes = int64(len(data))

	case TypeMCP:
		if !info.Mode().IsRegular() {
			return validatedPayload{}, errors.New("mcp resource requires a regular JSON file")
		}
		data, err := readSingleRegularFile(fromPath, maxMCPBytes)
		if err != nil {
			return validatedPayload{}, err
		}
		cfg, err := instance.DecodeMCP(data)
		if err != nil {
			return validatedPayload{}, fmt.Errorf("invalid MCP declaration: %w", err)
		}
		if err := validateMCPNoSecrets(cfg); err != nil {
			return validatedPayload{}, err
		}
		canonical, err := json.Marshal(cfg)
		if err != nil {
			return validatedPayload{}, err
		}
		files["mcp.json"] = canonical
		modes["mcp.json"] = "0600"
		totalBytes = int64(len(canonical))

	case TypeSkill:
		if !info.IsDir() {
			return validatedPayload{}, errors.New("skill resource requires a directory containing SKILL.md")
		}
		if err := walkValidatedTree(fromPath, files, modes, &totalBytes); err != nil {
			return validatedPayload{}, err
		}
		skillMD, ok := files["SKILL.md"]
		if !ok || !utf8.Valid(skillMD) || strings.TrimSpace(string(skillMD)) == "" {
			return validatedPayload{}, errors.New("skill directory must contain a nonblank UTF-8 SKILL.md")
		}

	case TypeRules:
		if info.Mode().IsRegular() {
			data, err := readSingleRegularFile(fromPath, maxFileBytes)
			if err != nil {
				return validatedPayload{}, err
			}
			if !utf8.Valid(data) || strings.TrimSpace(string(data)) == "" {
				return validatedPayload{}, errors.New("rule file must be nonblank valid UTF-8")
			}
			base := filepath.Base(fromPath)
			if !strings.HasSuffix(strings.ToLower(base), ".md") && !strings.HasSuffix(strings.ToLower(base), ".txt") {
				base = name + ".md"
			}
			files[base] = data
			modes[base] = "0600"
			totalBytes = int64(len(data))
		} else if info.IsDir() {
			if err := walkValidatedTree(fromPath, files, modes, &totalBytes); err != nil {
				return validatedPayload{}, err
			}
			if len(files) == 0 {
				return validatedPayload{}, errors.New("rules directory must contain at least one rule file")
			}
		} else {
			return validatedPayload{}, errors.New("rules resource requires a regular file or directory")
		}
	}

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	h := sha256.New()
	entries := make([]FileEntry, 0, len(paths))
	for _, p := range paths {
		data := files[p]
		sum := fmt.Sprintf("%x", sha256.Sum256(data))
		mode := modes[p]
		entries = append(entries, FileEntry{Path: p, Mode: mode, Size: int64(len(data)), SHA256: sum})
		// Canonical tree digest: relative path, file type, essential mode, size, and SHA-256 of bytes.
		fmt.Fprintf(h, "file %s %s %d %s\n", p, mode, len(data), sum)
	}
	return validatedPayload{
		digest:     fmt.Sprintf("%x", h.Sum(nil)),
		totalBytes: totalBytes,
		entries:    entries,
		files:      files,
	}, nil
}

func readSingleRegularFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("path must be a regular file (no symlinks or special files)")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
		return nil, errors.New("resource file must not be a hardlink")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("resource file exceeds %d byte limit", maxBytes)
	}
	return data, nil
}

func walkValidatedTree(rootPath string, files map[string][]byte, modes map[string]string, totalBytes *int64) error {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()

	var walk func(rel string) error
	walk = func(rel string) error {
		entries, err := fs.ReadDir(root.FS(), rel)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if name == ".DS_Store" {
				continue
			}
			child := name
			if rel != "." {
				child = rel + "/" + name
			}
			if !fs.ValidPath(child) || strings.ContainsAny(child, "\\\x00\r\n") {
				return fmt.Errorf("invalid path %q in resource tree", child)
			}
			info, err := root.Lstat(child)
			if err != nil {
				return err
			}
			mode := info.Mode()
			switch {
			case mode&fs.ModeSymlink != 0:
				return fmt.Errorf("symlink %q is not allowed in resource", child)
			case mode.IsDir():
				if err := walk(child); err != nil {
					return err
				}
			case mode.IsRegular():
				if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
					return fmt.Errorf("hardlink %q is not allowed in resource", child)
				}
				if len(files) >= maxTreeFiles {
					return fmt.Errorf("resource exceeds maximum %d files", maxTreeFiles)
				}
				f, err := root.OpenFile(child, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
				if err != nil {
					return err
				}
				data, readErr := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
				f.Close()
				if readErr != nil {
					return readErr
				}
				if int64(len(data)) > maxFileBytes {
					return fmt.Errorf("file %q exceeds %d byte limit", child, maxFileBytes)
				}
				*totalBytes += int64(len(data))
				if *totalBytes > maxTreeTotalBytes {
					return fmt.Errorf("resource tree exceeds %d byte limit", maxTreeTotalBytes)
				}
				files[child] = data
				if mode.Perm()&0o111 != 0 {
					modes[child] = "0700"
				} else {
					modes[child] = "0600"
				}
			default:
				return fmt.Errorf("special file %q is not allowed in resource", child)
			}
		}
		return nil
	}
	return walk(".")
}

func validateMCPNoSecrets(cfg instance.MCPConfig) error {
	for serverName, srv := range cfg.Servers {
		if srv.URL != "" {
			parsed, err := url.Parse(srv.URL)
			if err != nil {
				return fmt.Errorf("MCP server %q has invalid URL", serverName)
			}
			if parsed.User != nil {
				return fmt.Errorf("MCP server %q URL must not embed credentials", serverName)
			}
			q := strings.ToLower(parsed.RawQuery)
			for _, bad := range []string{"token=", "api_key=", "apikey=", "secret=", "password="} {
				if strings.Contains(q, bad) {
					return fmt.Errorf("MCP server %q URL query must not embed secrets", serverName)
				}
			}
		}
		for _, arg := range srv.Args {
			low := strings.ToLower(arg)
			if strings.Contains(low, "sk-") || strings.Contains(low, "bearer ") || strings.Contains(low, "ghp_") {
				return fmt.Errorf("MCP server %q args must not embed credentials (use env_vars instead)", serverName)
			}
		}
	}
	return nil
}

func publishObject(root *os.Root, payload validatedPayload) (deduplicated bool, err error) {
	if err := root.Mkdir(objectsDirName, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return false, err
	}
	objRoot, err := openDir(root, objectsDirName, true)
	if err != nil {
		return false, err
	}
	defer objRoot.Close()

	// Fast-path dedup: if immutable object already exists and passes verification, reuse it!
	if info, statErr := objRoot.Lstat(payload.digest); statErr == nil && info.IsDir() {
		if verifyErr := verifyObject(root, Version{SHA256: payload.digest, Files: payload.entries}); verifyErr == nil {
			return true, nil
		}
		return false, fmt.Errorf("%w: existing content object %s failed integrity check", ErrCorruptStore, payload.digest)
	}

	stageName := stagingPrefix + rand.Text()
	if err := root.Mkdir(stageName, 0o700); err != nil {
		return false, err
	}
	defer root.RemoveAll(stageName)

	stage, err := openDir(root, stageName, true)
	if err != nil {
		return false, err
	}
	defer stage.Close()

	for _, entry := range payload.entries {
		if dir := filepath.Dir(entry.Path); dir != "." {
			if err := stage.MkdirAll(dir, 0o700); err != nil {
				return false, err
			}
		}
		mode := fs.FileMode(0o600)
		if entry.Mode == "0700" {
			mode = 0o700
		}
		if err := writePrivateFile(stage, entry.Path, payload.files[entry.Path], mode); err != nil {
			return false, err
		}
	}
	if err := syncDir(stage, "."); err != nil {
		return false, err
	}
	// Atomic rename on the same filesystem from .staging-<rand> into objects/<digest>.
	if err := root.Rename(stageName, objectsDirName+"/"+payload.digest); err != nil {
		return false, err
	}
	return false, errors.Join(syncDir(objRoot, "."), syncDir(root, "."))
}

func verifyObject(root *os.Root, ver Version) error {
	_, err := readVerifiedObjectFiles(root, ver)
	return err
}

func readVerifiedObjectFiles(root *os.Root, ver Version) (map[string][]byte, error) {
	objRoot, err := openDir(root, objectsDirName, true)
	if err != nil {
		return nil, err
	}
	defer objRoot.Close()
	dir, err := openDir(objRoot, ver.SHA256, true)
	if err != nil {
		return nil, err
	}
	defer dir.Close()

	out := make(map[string][]byte, len(ver.Files))
	h := sha256.New()
	for _, entry := range ver.Files {
		f, err := dir.OpenFile(entry.Path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return nil, fmt.Errorf("missing object file %q: %w", entry.Path, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
		f.Close()
		if readErr != nil {
			return nil, readErr
		}
		sum := fmt.Sprintf("%x", sha256.Sum256(data))
		if sum != entry.SHA256 || int64(len(data)) != entry.Size {
			return nil, fmt.Errorf("object file %q digest mismatch", entry.Path)
		}
		fmt.Fprintf(h, "file %s %s %d %s\n", entry.Path, entry.Mode, len(data), sum)
		out[entry.Path] = data
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != ver.SHA256 {
		return nil, errors.New("object tree SHA-256 mismatch")
	}
	return out, nil
}

func (s *Store) readIndexReadOnly(ctx context.Context) (storeIndex, bool, error) {
	if _, err := os.Lstat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return storeIndex{}, false, nil
	}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
	if errors.Is(err, fs.ErrNotExist) {
		return storeIndex{}, false, nil
	}
	if err != nil {
		return storeIndex{}, false, err
	}
	defer root.Close()
	defer lock.Close()
	return readIndexFromRoot(root)
}

func readIndexFromRoot(root *os.Root) (storeIndex, bool, error) {
	f, err := root.OpenFile(indexFileName, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return storeIndex{}, false, nil
	}
	if err != nil {
		return storeIndex{}, false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxIndexBytes+1))
	if err != nil {
		return storeIndex{}, false, err
	}
	if len(data) > maxIndexBytes {
		return storeIndex{}, false, fmt.Errorf("%w: index.json exceeds size limit", ErrCorruptStore)
	}
	var idx storeIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		return storeIndex{}, false, fmt.Errorf("%w: parse index.json: %v", ErrCorruptStore, err)
	}
	if err := idx.validate(); err != nil {
		return storeIndex{}, false, err
	}
	return idx, true, nil
}

func writeIndexAtomic(root *os.Root, idx storeIndex) error {
	idx.SchemaVersion = SchemaVersion
	idx.Checksum = idx.computeChecksum()
	data, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	temp := ".index-" + rand.Text()
	defer root.Remove(temp)
	if err := writePrivateFile(root, temp, data, 0o600); err != nil {
		return err
	}
	if err := root.Rename(temp, indexFileName); err != nil {
		return err
	}
	return syncDir(root, ".")
}

func (s *Store) lockRoot(ctx context.Context, mode int) (*os.Root, *os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	root, err := openDir(nil, s.dir, true)
	if err != nil {
		return nil, nil, err
	}
	flags := os.O_RDONLY | syscall.O_NOFOLLOW
	if mode == syscall.LOCK_EX {
		flags = os.O_RDWR | os.O_CREATE | syscall.O_NOFOLLOW
	}
	lockFile, err := root.OpenFile(lockFileName, flags, 0o600)
	if errors.Is(err, fs.ErrNotExist) && mode == syscall.LOCK_SH {
		// Store exists without lock file (e.g. read-only check before any writes).
		return root, nil, nil
	}
	if err != nil {
		root.Close()
		return nil, nil, err
	}
	if err := syscall.Flock(int(lockFile.Fd()), mode); err != nil {
		lockFile.Close()
		root.Close()
		return nil, nil, err
	}
	return root, lockFile, nil
}

func openDir(parent *os.Root, name string, requirePrivate bool) (*os.Root, error) {
	var info fs.FileInfo
	var err error
	if parent == nil {
		info, err = os.Lstat(name)
	} else {
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("path must be a directory without symlinks")
	}
	if requirePrivate && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("directory %q must be private (0700)", name)
	}
	if parent == nil {
		return os.OpenRoot(name)
	}
	return parent.OpenRoot(name)
}

func writePrivateFile(root *os.Root, path string, data []byte, mode fs.FileMode) error {
	f, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Sync(), f.Close())
}

func syncDir(root *os.Root, name string) error {
	d, err := root.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func cleanupStaleStaging(root *os.Root) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stagingPrefix) || strings.HasPrefix(e.Name(), ".index-") {
			_ = root.RemoveAll(e.Name())
		}
	}
}

func dirSize(parent *os.Root, name string) int64 {
	var total int64
	sub, err := parent.OpenRoot(name)
	if err != nil {
		return 0
	}
	defer sub.Close()
	_ = fs.WalkDir(sub.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, e := d.Info(); e == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func redactContentPreview(t Type, data []byte) string {
	text := string(data)
	if len(text) > 4096 {
		text = text[:4096] + "\n...[truncated]"
	}
	if t == TypeMCP {
		// MCP declarations are already validated secret-free; return canonical JSON.
		return text
	}
	return text
}

func digestJSON(v any) string {
	data, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func instanceBlockers(refs []ReferenceInfo) []string {
	var out []string
	for _, r := range refs {
		if r.Kind == "instance" && !slices.Contains(out, r.ID) {
			out = append(out, r.ID)
		}
	}
	slices.Sort(out)
	return out
}

// scanReferences inspects visible Instance and Run roots for resource references
// (both explicit resource_refs and matching content SHA-256 digests).
func scanReferences(instancesDir, stateDir, filterID, filterDigest string) ([]ReferenceInfo, ScanScope) {
	refs := []ReferenceInfo{}
	scope := ScanScope{
		ScannedRoots: []string{},
		UnknownScopes: []string{
			"Custom --instances-dir or --state-dir roots outside the scanned roots are not inspected.",
		},
	}

	if instancesDir != "" {
		abs, err := filepath.Abs(instancesDir)
		if err == nil {
			scope.ScannedRoots = append(scope.ScannedRoots, "instances:"+abs)
			found, scanErr := scanInstanceRoot(abs, filterID, filterDigest)
			refs = append(refs, found...)
			if scanErr != nil {
				scope.ScanErrors = append(scope.ScanErrors, "instances: "+scanErr.Error())
			}
		}
	}
	if stateDir != "" {
		abs, err := filepath.Abs(stateDir)
		if err == nil {
			scope.ScannedRoots = append(scope.ScannedRoots, "runs:"+abs)
			found, scanErr := scanRunsRoot(abs, filterID, filterDigest)
			refs = append(refs, found...)
			if scanErr != nil {
				scope.ScanErrors = append(scope.ScanErrors, "runs: "+scanErr.Error())
			}
		}
	}
	return refs, scope
}

type refStub struct {
	ID      string `json:"id"`
	Version int    `json:"version,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
}

func scanInstanceRoot(dir, filterID, filterDigest string) ([]ReferenceInfo, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var refs []ReferenceInfo
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		defPath := filepath.Join(dir, e.Name(), "instance.json")
		data, err := os.ReadFile(defPath)
		if err != nil {
			continue
		}
		var doc struct {
			Name         string    `json:"name"`
			ResourceRefs []refStub `json:"resource_refs"`
		}
		if json.Unmarshal(data, &doc) != nil {
			continue
		}
		for _, r := range doc.ResourceRefs {
			if (filterID == "" || r.ID == filterID) && (filterDigest == "" || r.SHA256 == "" || r.SHA256 == filterDigest) {
				refs = append(refs, ReferenceInfo{
					Kind: "instance", ID: e.Name(), Version: r.Version, Digest: r.SHA256, Active: true, Root: dir,
				})
			}
		}
	}
	return refs, nil
}

func scanRunsRoot(dir, filterID, filterDigest string) ([]ReferenceInfo, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var refs []ReferenceInfo
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		metaPath := filepath.Join(dir, e.Name(), "run.json")
		data, err := os.ReadFile(metaPath)
		if err != nil {
			continue
		}
		// Check both direct resource_refs and embedded plan_state resource_refs.
		var raw map[string]json.RawMessage
		if json.Unmarshal(data, &raw) != nil {
			continue
		}
		active := isNonTerminalRunStatus(raw["status"])
		foundRefs := extractResourceRefs(data)
		for _, r := range foundRefs {
			if (filterID == "" || r.ID == filterID) && (filterDigest == "" || r.SHA256 == "" || r.SHA256 == filterDigest) {
				refs = append(refs, ReferenceInfo{
					Kind: "run", ID: e.Name(), Version: r.Version, Digest: r.SHA256, Active: active, Root: dir,
				})
			}
		}
	}
	return refs, nil
}

func isNonTerminalRunStatus(raw json.RawMessage) bool {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return true
	}
	switch s {
	case "completed", "failed", "aborted", "timed_out", "canceled", "max_steps_exceeded":
		return false
	default:
		return true
	}
}

func extractResourceRefs(data []byte) []refStub {
	// Quick check to avoid full recursive walk on unrelated legacy run files.
	if !bytes.Contains(data, []byte(`"resource_refs"`)) && !bytes.Contains(data, []byte(`"pinned_resources"`)) {
		return nil
	}
	var anyVal any
	if json.Unmarshal(data, &anyVal) != nil {
		return nil
	}
	var out []refStub
	seen := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case map[string]any:
			for k, val := range node {
				if k == "resource_refs" || k == "pinned_resources" {
					if arr, ok := val.([]any); ok {
						for _, elem := range arr {
							b, _ := json.Marshal(elem)
							var stub refStub
							if json.Unmarshal(b, &stub) == nil && stub.ID != "" {
								key := fmt.Sprintf("%s@%d:%s", stub.ID, stub.Version, stub.SHA256)
								if !seen[key] {
									seen[key] = true
									out = append(out, stub)
								}
							}
						}
					}
				} else {
					walk(val)
				}
			}
		case []any:
			for _, elem := range node {
				walk(elem)
			}
		}
	}
	walk(anyVal)
	return out
}
