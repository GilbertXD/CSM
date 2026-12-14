package pluginhost

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const (
	storeLockFile = ".plugins.lock"
	stagingPrefix = ".staging-"
	backupPrefix  = ".backup-"
)

var (
	ErrPluginExists  = errors.New("plugin is already installed")
	ErrPluginChanged = errors.New("installed plugin changed since verification")
)

type Diagnostic struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

type ActiveRunCheck func(pluginName string) (runID string, active bool, err error)

type ErrPluginInUse struct {
	Name  string
	RunID string
}

func (e *ErrPluginInUse) Error() string {
	return fmt.Sprintf("plugin %q is in use by active run %q", e.Name, e.RunID)
}

type Store struct {
	dir      string
	reserved map[string]bool
}

func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".csm", "plugins"), nil
}

// New resolves the selected store without creating it.
func New(dir string, builtins ...string) (*Store, error) {
	if dir == "" {
		dir = os.Getenv("CSM_PLUGINS_DIR")
	}
	if dir == "" {
		var err error
		dir, err = DefaultDir()
		if err != nil {
			return nil, err
		}
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	s := &Store{dir: absolute, reserved: map[string]bool{"fake": true}}
	for _, name := range builtins {
		s.reserved[name] = true
	}
	return s, nil
}

func (s *Store) Dir() string { return s.dir }

func (s *Store) Discover(ctx context.Context) ([]PluginRecord, []Diagnostic, error) {
	plugins, diagnostics := []PluginRecord{}, []Diagnostic{}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
	if errors.Is(err, fs.ErrNotExist) {
		return plugins, diagnostics, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	defer lock.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		record, err := s.inspect(ctx, root, name)
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, nil, contextErr
		}
		if err != nil {
			diagnostics = append(diagnostics, Diagnostic{Name: name, Error: err.Error()})
			continue
		}
		plugins = append(plugins, record)
	}
	return plugins, diagnostics, nil
}

func (s *Store) Inspect(ctx context.Context, name string) (PluginRecord, error) {
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
	if err != nil {
		return PluginRecord{}, err
	}
	defer root.Close()
	defer lock.Close()
	return s.inspect(ctx, root, name)
}

func (s *Store) Verify(ctx context.Context, name string) (PluginRecord, error) {
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
	if err != nil {
		return PluginRecord{}, err
	}
	defer root.Close()
	defer lock.Close()
	record, err := s.inspect(ctx, root, name)
	if err == nil {
		err = s.handshake(ctx, record)
	}
	return record, err
}

func (s *Store) inspect(ctx context.Context, root *os.Root, name string) (PluginRecord, error) {
	if err := s.checkName(name); err != nil {
		return PluginRecord{}, err
	}
	dir, err := openDir(root, name, true)
	if err != nil {
		return PluginRecord{}, err
	}
	defer dir.Close()
	plugin, err := s.checkPlugin(ctx, dir, name)
	if err != nil {
		return PluginRecord{}, err
	}
	defer plugin.entry.Close()
	return plugin.record, nil
}

// start verifies both pinned digests while holding the store lock through
// process startup. startProcess must return once the OS has launched the entry.
func (s *Store) start(ctx context.Context, pinned PluginRecord, startProcess func(path string) error) error {
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_SH)
	if err != nil {
		return err
	}
	defer root.Close()
	defer lock.Close()
	current, err := s.inspect(ctx, root, pinned.Manifest.Name)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPluginChanged, err)
	}
	if current.ManifestSHA256 != pinned.ManifestSHA256 || current.Manifest.EntrySHA256 != pinned.Manifest.EntrySHA256 || current.EntryPath != pinned.EntryPath {
		return ErrPluginChanged
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return startProcess(current.EntryPath)
}

// WithPinned holds the plugin store lock while the caller publishes state
// referencing a verified plugin. The callback must use no live plugin hooks.
func (s *Store) WithPinned(ctx context.Context, pinned PluginRecord, publish func() error) error {
	return s.start(ctx, pinned, func(string) error { return publish() })
}

func (s *Store) Install(ctx context.Context, from string) (PluginRecord, error) {
	return s.install(ctx, from, false, nil, nil)
}

func (s *Store) Upgrade(ctx context.Context, from string, active ActiveRunCheck) (PluginRecord, error) {
	if active == nil {
		return PluginRecord{}, errors.New("active run check is required for plugin upgrade")
	}
	return s.install(ctx, from, true, active, nil)
}

// Promote publishes a live-verified candidate from a private scratch
// store, without rerunning paid probes or removing a working installation.
func (s *Store) Promote(ctx context.Context, from string, upgrade bool, active ActiveRunCheck) (PluginRecord, error) {
	from, err := filepath.Abs(from)
	if err != nil {
		return PluginRecord{}, err
	}
	scratch, err := New(filepath.Dir(from))
	if err != nil {
		return PluginRecord{}, err
	}
	if scratch.Dir() == s.Dir() || (upgrade && active == nil) {
		return PluginRecord{}, errors.New("promotion requires a separate scratch store and upgrade lock checks")
	}
	record, err := scratch.LoadVerification(ctx, filepath.Base(from))
	if err != nil {
		return PluginRecord{}, fmt.Errorf("read scratch verification: %w", err)
	}
	if record.Mode != registry.VerificationLive || !record.Summary.OK || (record.AuthMode != registry.AuthNone && !record.Summary.LiveAuthVerified) {
		return PluginRecord{}, errors.New("candidate requires passing live verification for the selected authentication")
	}
	path, digest, err := targetIdentity(ctx, record.CLIVersion.BinaryPath)
	if err != nil || path != record.CLIVersion.BinaryPath || digest != record.CLIVersion.BinarySHA256 {
		return PluginRecord{}, errors.New("verified target CLI changed or is unavailable")
	}
	var scratchAudit *AuditRecord
	if rec, auditErr := scratch.LoadAudit(ctx, filepath.Base(from)); auditErr == nil && rec.VerificationBinding == record.VerificationBinding {
		scratchAudit = &rec
	}
	installed, err := s.install(ctx, from, upgrade, active, &record)
	if err != nil {
		return installed, err
	}
	if scratchAudit != nil {
		_ = s.SaveAudit(ctx, installed.Manifest.Name, *scratchAudit)
	}
	return installed, nil
}

func (s *Store) install(ctx context.Context, from string, upgrade bool, active ActiveRunCheck, approval *VerificationRecord) (record PluginRecord, err error) {
	if from == "" {
		return PluginRecord{}, errors.New("plugin installation requires a source directory")
	}
	sourceDir, err := openDir(nil, from, true)
	if err != nil {
		return PluginRecord{}, fmt.Errorf("open plugin source: %w", err)
	}
	defer sourceDir.Close()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return PluginRecord{}, err
	}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_EX)
	if err != nil {
		return PluginRecord{}, err
	}
	defer root.Close()
	defer lock.Close()
	if err := recoverStore(root); err != nil {
		return PluginRecord{}, err
	}
	source, err := s.checkPlugin(ctx, sourceDir, "")
	if err != nil {
		return PluginRecord{}, err
	}
	defer source.entry.Close()
	name := source.record.Manifest.Name
	current, err := statInstalled(root, name)
	switch {
	case err == nil && !upgrade:
		return PluginRecord{}, ErrPluginExists
	case err == nil && !current.IsDir():
		return PluginRecord{}, errors.New("installed plugin path must be a directory without symlinks")
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return PluginRecord{}, err
	}
	if upgrade {
		if err := checkActiveRun(name, active); err != nil {
			return PluginRecord{}, err
		}
	}
	stage := stagingPrefix + rand.Text()
	if err := root.Mkdir(stage, 0o700); err != nil {
		return PluginRecord{}, err
	}
	defer func() {
		if cleanupErr := root.RemoveAll(stage); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove plugin staging directory: %w", cleanupErr))
		}
	}()
	record, err = s.stagePlugin(ctx, root, stage, source)
	if err != nil {
		return PluginRecord{}, err
	}
	if err := ctx.Err(); err != nil {
		return PluginRecord{}, err
	}
	if upgrade {
		if err := checkActiveRun(name, active); err != nil {
			return PluginRecord{}, err
		}
	}
	if approval != nil {
		if record.Manifest.Simulated || name != filepath.Base(from) {
			return PluginRecord{}, errors.New("expected a non-simulated scratch install under its registered name")
		}
		if err := publishVerification(ctx, root, name, record, *approval); err != nil {
			return PluginRecord{}, err
		}
	}
	if err := publish(root, stage, name, current); err != nil {
		return PluginRecord{}, err
	}
	if upgrade && approval == nil {
		if err := errors.Join(invalidateVerification(root, name), invalidateAudit(root, name)); err != nil {
			return PluginRecord{}, fmt.Errorf("plugin published but could not invalidate old evidence: %w", err)
		}
	}
	record.EntryPath = filepath.Join(s.dir, name, filepath.FromSlash(record.Manifest.Entry))
	return record, nil
}

func (s *Store) stagePlugin(ctx context.Context, root *os.Root, name string, source checkedPlugin) (PluginRecord, error) {
	stage, err := openDir(root, name, true)
	if err != nil {
		return PluginRecord{}, err
	}
	defer stage.Close()
	entryPath := filepath.FromSlash(source.record.Manifest.Entry)
	if err := writeFile(stage, manifestFile, bytes.NewReader(source.manifest), 0o600); err != nil {
		return PluginRecord{}, err
	}
	if err := stage.MkdirAll(filepath.Dir(entryPath), 0o700); err != nil {
		return PluginRecord{}, err
	}
	if _, err := source.entry.Seek(0, io.SeekStart); err != nil {
		return PluginRecord{}, err
	}
	if err := writeFile(stage, entryPath, contextReader{ctx, source.entry}, 0o700); err != nil {
		return PluginRecord{}, err
	}
	staged, err := s.checkPlugin(ctx, stage, source.record.Manifest.Name)
	if err != nil {
		return PluginRecord{}, err
	}
	defer staged.entry.Close()
	if err := s.handshake(ctx, staged.record); err != nil {
		return PluginRecord{}, err
	}
	// Verify again after running code in the staging tree, before publication.
	verified, err := s.checkPlugin(ctx, stage, source.record.Manifest.Name)
	if err != nil {
		return PluginRecord{}, err
	}
	defer verified.entry.Close()
	if verified.record.ManifestSHA256 != source.record.ManifestSHA256 {
		return PluginRecord{}, errors.New("staged plugin manifest changed during install")
	}
	for dir := filepath.Dir(entryPath); ; dir = filepath.Dir(dir) {
		if err := syncDir(stage, dir); err != nil {
			return PluginRecord{}, err
		}
		if dir == "." {
			break
		}
	}
	return verified.record, nil
}

func writeFile(root *os.Root, name string, data io.Reader, mode fs.FileMode) error {
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, data)
	return errors.Join(err, file.Sync(), file.Close())
}

func syncDir(root *os.Root, name string) error {
	dir, err := root.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func publish(root *os.Root, stage, name string, previous os.FileInfo) error {
	current, err := root.Lstat(name)
	if previous == nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return errors.Join(ErrPluginExists, err)
		}
	} else if err != nil || !os.SameFile(previous, current) {
		return ErrPluginChanged
	}
	var backup string
	if previous != nil {
		backup = backupPrefix + rand.Text() + "." + name
		if err := root.Rename(name, backup); err != nil {
			return err
		}
		if err := syncDir(root, "."); err != nil {
			return errors.Join(err, restoreBackup(root, backup, name))
		}
	}
	if err := root.Rename(stage, name); err != nil {
		return errors.Join(err, restoreBackup(root, backup, name))
	}
	if err := syncDir(root, "."); err != nil {
		if revertErr := root.Rename(name, stage); revertErr != nil {
			return errors.Join(err, revertErr)
		}
		return errors.Join(err, restoreBackup(root, backup, name))
	}
	if backup == "" {
		return nil
	}
	return errors.Join(root.RemoveAll(backup), syncDir(root, "."))
}

func restoreBackup(root *os.Root, backup, name string) error {
	if backup == "" {
		return syncDir(root, ".")
	}
	if _, err := root.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(errors.New("cannot restore plugin backup because the destination is occupied"), err)
	}
	if err := root.Rename(backup, name); err != nil {
		return err
	}
	return syncDir(root, ".")
}

func (s *Store) Remove(ctx context.Context, name string, active ActiveRunCheck) error {
	if err := s.checkName(name); err != nil {
		return err
	}
	if active == nil {
		return errors.New("active run check is required for plugin removal")
	}
	root, lock, err := s.lockRoot(ctx, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer root.Close()
	defer lock.Close()
	if err := recoverStore(root); err != nil {
		return err
	}
	info, err := statInstalled(root, name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("installed plugin path must be a directory without symlinks")
	}
	if err := checkActiveRun(name, active); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if current, err := root.Lstat(name); err != nil || !os.SameFile(info, current) {
		return ErrPluginChanged
	}
	if err := errors.Join(invalidateVerification(root, name), invalidateAudit(root, name)); err != nil {
		return err
	}
	removed := stagingPrefix + rand.Text()
	if err := root.Rename(name, removed); err != nil {
		return err
	}
	if err := syncDir(root, "."); err != nil {
		return errors.Join(err, restoreBackup(root, removed, name))
	}
	return errors.Join(root.RemoveAll(removed), syncDir(root, "."))
}

func (s *Store) checkName(name string) error {
	if !registry.ValidName(name) || s.reserved[name] {
		return errors.New("invalid or reserved plugin name")
	}
	return nil
}

func statInstalled(root *os.Root, name string) (os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	// A spelling alias on a case-insensitive filesystem must not bypass the
	// active-run lookup, which matches the exact executor name.
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Name() == name {
			return info, nil
		}
	}
	return nil, errors.New("installed plugin directory name must match exactly")
}

func checkActiveRun(name string, active ActiveRunCheck) error {
	runID, inUse, err := active(name)
	if err != nil {
		return fmt.Errorf("check active plugin runs: %w", err)
	}
	if inUse {
		return &ErrPluginInUse{Name: name, RunID: runID}
	}
	return nil
}

// recoverStore runs under the exclusive lock. An upgrade interrupted before
// publication leaves a backup with no counterpart at its public name.
func recoverStore(root *os.Root) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	changed := false
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, stagingPrefix) {
			if err := root.RemoveAll(name); err != nil {
				return err
			}
			changed = true
			continue
		}
		if suffix, ok := strings.CutPrefix(name, backupPrefix); ok && entry.IsDir() {
			_, installed, ok := strings.Cut(suffix, ".")
			if !ok || !registry.ValidName(installed) {
				continue
			}
			_, err := root.Lstat(installed)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				err = root.Rename(name, installed)
			case err == nil:
				err = root.RemoveAll(name)
			}
			if err != nil {
				return err
			}
			changed = true
		}
	}
	if changed {
		return syncDir(root, ".")
	}
	return nil
}

func (s *Store) lockRoot(ctx context.Context, mode int) (*os.Root, *os.File, error) {
	root, err := openDir(nil, s.dir, false)
	if err != nil {
		return nil, nil, err
	}
	if info, err := root.Lstat(storeLockFile); (err == nil && !privateFile(info)) || (err != nil && !errors.Is(err, fs.ErrNotExist)) {
		root.Close()
		return nil, nil, errors.New("plugin store lock must be a private single-link 0600 file")
	}
	lock, err := root.OpenFile(storeLockFile, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		root.Close()
		return nil, nil, err
	}
	if err := lockStoreFile(ctx, root, lock, mode); err != nil {
		lock.Close()
		root.Close()
		return nil, nil, err
	}
	return root, lock, nil
}

func lockStoreFile(ctx context.Context, root *os.Root, lock *os.File, mode int) error {
	info, err := lock.Stat()
	if err != nil || !privateFile(info) {
		return errors.New("plugin store lock must be a private single-link 0600 file")
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(lock.Fd()), mode|syscall.LOCK_NB)
		switch {
		case err == nil:
			current, err := root.Lstat(storeLockFile)
			if err != nil || !privateFile(current) || !os.SameFile(info, current) {
				return errors.New("plugin store lock changed while opening")
			}
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			timer := time.NewTimer(10 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		default:
			return err
		}
	}
}
