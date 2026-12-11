package instance

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const (
	configFileName = "config.json"
	maxJSONSize    = 1 << 20
)

type Store struct {
	dir      string
	registry *registry.Registry
}

// New resolves a store path without opening or creating a directory.
func New(dir string, reg *registry.Registry) (*Store, error) {
	if reg == nil {
		return nil, errors.New("executor registry is required")
	}
	var err error
	if dir == "" {
		dir, err = DefaultDir()
		if err != nil {
			return nil, err
		}
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return &Store{dir: dir, registry: reg}, nil
}

func (s *Store) Dir() string { return s.dir }

func (s *Store) validateName(name string) error {
	if !registry.ValidName(name) || filepath.Dir(filepath.Join(s.dir, name)) != s.dir {
		return errors.New("instance name must be a safe direct-child directory name")
	}
	return nil
}

func (s *Store) Create(def Definition, opts CreateOptions) error {
	if err := s.validateName(def.Name); err != nil {
		return err
	}
	if def.SchemaVersion == 0 {
		def.SchemaVersion = SchemaVersion
	}
	if def.ExecutorConfig == nil {
		def.ExecutorConfig = json.RawMessage("{}")
	}
	reg, err := s.validateDefinition(&def, def.Name, true)
	if err != nil {
		return err
	}
	if err := def.validatePolicy(reg); err != nil {
		return err
	}
	if def.Auth.AuthSource != "" {
		def.Auth.AuthSource, err = filepath.Abs(def.Auth.AuthSource)
		if err != nil {
			return errors.New("cannot resolve instance authentication source")
		}
	}
	decl, err := readCreateMCP(opts.MCPFile)
	if err != nil {
		return err
	}
	if err := validateMCPDeclaration(def, decl); err != nil {
		return err
	}

	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	root, lock, err := s.lockRoot(syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer root.Close()
	defer lock.Close()
	if err := requireMissing(root, def.Name); errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%w: %q", ErrInstanceExists, def.Name)
	} else if err != nil {
		return err
	}

	stage, release, err := stagingDir(root)
	if err != nil {
		return err
	}
	defer release()
	if err := writeDefinition(stage, def, opts, decl); err != nil {
		return err
	}
	// The directory lock serializes publications and removals by CSM.
	// Check the name again in case it was created outside the store.
	if err := requireMissing(root, def.Name); errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%w: %q", ErrInstanceExists, def.Name)
	} else if err != nil {
		return err
	}
	if err := root.Rename(filepath.Base(stage.Name()), def.Name); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: %q", ErrInstanceExists, def.Name)
		}
		return fmt.Errorf("publish instance: %w", err)
	}
	return lock.Sync()
}

func writeDefinition(stage *os.Root, def Definition, opts CreateOptions, decl mcpDeclaration) error {
	data, err := json.MarshalIndent(def, "", "  ")
	if err != nil {
		return err
	}
	if len(data)+1 > maxJSONSize {
		return errors.New("instance config.json exceeds the 1 MiB JSON limit")
	}
	if err := writePrivateFile(stage, configFileName, append(data, '\n')); err != nil {
		return err
	}
	if err := stage.Mkdir(skillsDirectory, 0o700); err != nil {
		return err
	}
	dest, err := openDirectory(stage, skillsDirectory, true)
	if err != nil {
		return err
	}
	defer dest.Close()
	if opts.SkillsDir != "" {
		source, err := openDirectory(nil, opts.SkillsDir, false)
		if err != nil {
			return err
		}
		defer source.Close()
		if _, err := readSkills(source, dest, false); err != nil {
			return err
		}
	}
	if err := syncSkillDirectories(dest); err != nil {
		return err
	}
	if decl.raw != nil {
		if err := writePrivateFile(stage, mcpFileName, decl.raw); err != nil {
			return err
		}
	}
	return syncDirectory(stage, ".")
}

func readCreateMCP(file string) (mcpDeclaration, error) {
	if file == "" {
		return mcpDeclaration{}, nil
	}
	dir, err := os.OpenRoot(filepath.Dir(file))
	if err != nil {
		return mcpDeclaration{}, err
	}
	defer dir.Close()
	return readMCP(dir, filepath.Base(file), false)
}

// List reads each entry independently so a malformed instance can be
// reported alongside valid instances.
func (s *Store) List() ([]ListItem, error) {
	items := []ListItem{}
	root, lock, err := s.lockRoot(syscall.LOCK_SH)
	if errors.Is(err, fs.ErrNotExist) {
		return items, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	defer lock.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		// Private staging entries are never published as instances.
		if len(name) > 0 && name[0] == '.' {
			continue
		}
		item := ListItem{Name: name}
		info, err := s.inspect(root, name, false)
		if err != nil {
			item.Error = err.Error()
		} else {
			item.Executor, item.Description = info.Executor, info.Description
			item.Error = info.PolicyError
		}
		item.Valid = item.Error == ""
		items = append(items, item)
	}
	return items, nil
}

func (s *Store) Inspect(name string) (Inspection, error) {
	return s.inspectNamed(name, true)
}

func (s *Store) InspectStatic(name string) (Inspection, error) {
	return s.inspectNamed(name, false)
}

func (s *Store) inspectNamed(name string, local bool) (Inspection, error) {
	if err := s.validateName(name); err != nil {
		return Inspection{}, err
	}
	root, lock, err := s.lockRoot(syscall.LOCK_SH)
	if err != nil {
		return Inspection{}, err
	}
	defer root.Close()
	defer lock.Close()
	return s.inspect(root, name, local)
}

func (s *Store) inspect(root *os.Root, name string, local bool) (Inspection, error) {
	dir, err := s.openInstanceDir(root, name)
	if err != nil {
		return Inspection{}, err
	}
	defer dir.Close()
	def, reg, err := s.readDefinition(dir, name, local)
	if err != nil {
		return Inspection{}, err
	}
	decl, err := optionalMCP(dir)
	if err != nil {
		return Inspection{}, err
	}
	skills, err := optionalSkills(dir, false)
	if err != nil {
		return Inspection{}, err
	}
	if skills != nil {
		defer skills.Close()
	}
	tree, err := readSkills(skills, nil, false)
	if err != nil {
		return Inspection{}, err
	}
	result := Inspection{
		Definition: def, Skills: tree.skills, MCPRuntimeSupported: reg.Capabilities.ManagedMCP,
		MCP: MCPInfo{Declared: decl.raw != nil, ServerNames: append([]string{}, decl.names...)},
	}
	if local {
		inspection := reg.InspectLocal(def.ExecutorConfig, def.Auth)
		result.Binary = inspection.Binary
		result.AuthPrerequisites = inspection.AuthPrerequisites
		result.AuthPrerequisites.LiveAuthVerified = false
		result.EffectiveConfig = inspection.EffectiveConfig
	}
	if err := def.validatePolicy(reg); err != nil {
		result.PolicyError = err.Error()
	} else if err := validateMCPDeclaration(def, decl); err != nil {
		result.PolicyError = err.Error()
	}
	return result, nil
}

func (s *Store) openInstanceDir(root *os.Root, name string) (*os.Root, error) {
	if err := s.validateName(name); err != nil {
		return nil, err
	}
	return openDirectory(root, name, true)
}

func (s *Store) readDefinition(dir *os.Root, name string, live bool) (Definition, registry.Registration, error) {
	var def Definition
	data, err := readJSONFile(dir, configFileName, true)
	if err != nil {
		return def, registry.Registration{}, err
	}
	if err := registry.DecodeConfig(data, &def); err != nil {
		// Legacy definitions may also contain fields removed from this version.
		var header struct {
			SchemaVersion int `json:"schema_version"`
		}
		if json.Unmarshal(data, &header) == nil && header.SchemaVersion != 0 && header.SchemaVersion != SchemaVersion {
			return def, registry.Registration{}, errSchemaVersion
		}
		return def, registry.Registration{}, errors.New("invalid instance config.json or unknown field")
	}
	reg, err := s.validateDefinition(&def, name, live)
	if err != nil {
		return def, registry.Registration{}, err
	}
	if def.Auth.AuthSource != "" && !filepath.IsAbs(def.Auth.AuthSource) {
		def.Auth.AuthSource = filepath.Join(dir.Name(), def.Auth.AuthSource)
	}
	return def, reg, nil
}

// Instance holds a shared store lock. A run's caller retains the handle until
// the run has a locked metadata record referencing the instance.
type Instance struct {
	def  Definition
	root *os.Root
	lock *os.File
	mcp  mcpDeclaration
}

// Open validates the definition and pins the MCP declaration. SnapshotToRun
// validates and copies the skill files before the run starts.
func (s *Store) Open(name string) (*Instance, error) {
	if err := s.validateName(name); err != nil {
		return nil, err
	}
	root, lock, err := s.lockRoot(syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	instance, err := s.openInstance(root, lock, name)
	if err != nil {
		lock.Close()
	}
	return instance, err
}

func (s *Store) openInstance(root *os.Root, lock *os.File, name string) (*Instance, error) {
	dir, err := s.openInstanceDir(root, name)
	if err != nil {
		return nil, err
	}
	def, reg, err := s.readDefinition(dir, name, false)
	if err == nil {
		err = def.validatePolicy(reg)
	}
	var decl mcpDeclaration
	if err == nil {
		decl, err = optionalMCP(dir)
	}
	if err == nil {
		err = validateMCPDeclaration(def, decl)
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return &Instance{def: def, root: dir, lock: lock, mcp: decl}, nil
}

func (i *Instance) Definition() Definition {
	def := i.def
	def.ExecutorConfig = slices.Clone(def.ExecutorConfig)
	return def
}

func (i *Instance) Close() error {
	if i.lock == nil {
		return nil
	}
	err := errors.Join(i.root.Close(), i.lock.Close())
	i.root, i.lock = nil, nil
	return err
}

func (s *Store) Remove(name string, activeRun ActiveRunLookup) error {
	if err := s.validateName(name); err != nil {
		return err
	}
	if activeRun == nil {
		return errors.New("active run lookup is required for instance removal")
	}
	root, lock, err := s.lockRoot(syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer root.Close()
	defer lock.Close()
	dir, err := s.openInstanceDir(root, name)
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(entries, func(entry fs.DirEntry) bool { return entry.Name() == name }) {
		return fmt.Errorf("instance %q: %w", name, fs.ErrNotExist)
	}
	if config, err := dir.Lstat(configFileName); err != nil || !config.Mode().IsRegular() {
		return errors.New("instance removal requires a regular config.json")
	}
	if runID, active := activeRun(name); active {
		return &ErrInstanceInUse{Name: name, RunID: runID}
	}
	stage, release, err := stagingDir(root)
	if err != nil {
		return err
	}
	defer release()
	info, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if current, err := root.Lstat(name); err != nil || !current.IsDir() || !os.SameFile(info, current) {
		return errors.New("instance directory changed during removal")
	}
	removed := filepath.Join(filepath.Base(stage.Name()), "removed")
	if err := root.Rename(name, removed); err != nil {
		return err
	}
	if err := lock.Sync(); err != nil {
		return err
	}
	return stage.RemoveAll("removed")
}

func (s *Store) SnapshotToRun(name, configDir string) (ResourceSnapshot, error) {
	instance, err := s.Open(name)
	if err != nil {
		return ResourceSnapshot{}, err
	}
	defer instance.Close()
	return instance.SnapshotToRun(configDir)
}

// SnapshotToRun copies declared resources into a prepared run config
// directory. The caller holds the run lock during publication.
func (i *Instance) SnapshotToRun(configDir string) (ResourceSnapshot, error) {
	if i.root == nil {
		return ResourceSnapshot{}, errors.New("instance is closed")
	}
	if configDir == "" {
		return ResourceSnapshot{}, errors.New("run config directory is required")
	}
	configDir, err := filepath.Abs(configDir)
	if err != nil {
		return ResourceSnapshot{}, err
	}
	dest, err := openDirectory(nil, configDir, true)
	if err != nil {
		return ResourceSnapshot{}, err
	}
	defer dest.Close()
	for _, name := range []string{skillsDirectory, mcpFileName} {
		if err := requireMissing(dest, name); err != nil {
			return ResourceSnapshot{}, fmt.Errorf("snapshot path %q must be unused: %w", name, err)
		}
	}

	stage, release, err := stagingDir(dest)
	if err != nil {
		return ResourceSnapshot{}, err
	}
	defer release()

	snapshot := ResourceSnapshot{MCPEnabled: i.def.Resources.MCPEnabled, MCPDigest: i.mcp.digest(), MCPServerNames: slices.Clone(i.mcp.names)}
	if i.def.Resources.SkillsEnabled {
		tree, err := i.snapshotSkills(stage)
		if err != nil {
			return ResourceSnapshot{}, err
		}
		snapshot.SkillsDir = filepath.Join(configDir, skillsDirectory)
		snapshot.SkillDigests = tree.digests
	}
	if i.mcp.raw != nil {
		if err := writePrivateFile(stage, mcpFileName, i.mcp.raw); err != nil {
			return ResourceSnapshot{}, err
		}
	}
	if err := publishSnapshot(dest, stage, snapshot); err != nil {
		return ResourceSnapshot{}, err
	}
	return snapshot, nil
}

func (i *Instance) snapshotSkills(stage *os.Root) (skillTree, error) {
	source, err := optionalSkills(i.root, false)
	if err != nil {
		return skillTree{}, err
	}
	if source != nil {
		defer source.Close()
	}
	if err := stage.Mkdir(skillsDirectory, 0o700); err != nil {
		return skillTree{}, err
	}
	dest, err := openDirectory(stage, skillsDirectory, true)
	if err != nil {
		return skillTree{}, err
	}
	defer dest.Close()
	tree, err := readSkills(source, dest, false)
	if err != nil {
		return skillTree{}, err
	}
	return tree, syncSkillDirectories(dest)
}

func publishSnapshot(dest, stage *os.Root, snapshot ResourceSnapshot) (err error) {
	if err := syncDirectory(stage, "."); err != nil {
		return err
	}
	var published []string
	defer func() {
		if err != nil {
			for _, name := range published {
				err = errors.Join(err, dest.RemoveAll(name))
			}
		}
	}()
	for _, item := range []struct {
		name    string
		present bool
	}{{skillsDirectory, snapshot.SkillsDir != ""}, {mcpFileName, snapshot.MCPDigest != ""}} {
		if !item.present {
			continue
		}
		if err := requireMissing(dest, item.name); err != nil {
			return err
		}
		if err := dest.Rename(filepath.Join(filepath.Base(stage.Name()), item.name), item.name); err != nil {
			return err
		}
		published = append(published, item.name)
	}
	return syncDirectory(dest, ".")
}

// VerifySnapshot validates the run-local copies without reading the instance
// definitions. configDir is derived from the locked run and its selection.
func VerifySnapshot(configDir string, snapshot ResourceSnapshot) error {
	if configDir == "" {
		return errors.New("run config directory is required")
	}
	configDir, err := filepath.Abs(configDir)
	if err != nil {
		return err
	}
	dir, err := openDirectory(nil, configDir, true)
	if err != nil {
		return fmt.Errorf("open instance snapshot: %w", err)
	}
	defer dir.Close()

	skills, err := optionalSkills(dir, true)
	if err != nil {
		return fmt.Errorf("inspect skill snapshot: %w", err)
	}
	if skills != nil {
		defer skills.Close()
	}
	if snapshot.SkillsDir == "" {
		if skills != nil || len(snapshot.SkillDigests) != 0 {
			return errors.New("unexpected skills in instance snapshot")
		}
	} else {
		if skills == nil || snapshot.SkillsDir != filepath.Join(configDir, skillsDirectory) {
			return errors.New("instance skill snapshot directory is missing or invalid")
		}
		tree, err := readSkills(skills, nil, true)
		if err != nil {
			return fmt.Errorf("verify skill snapshot: %w", err)
		}
		if !maps.Equal(tree.digests, snapshot.SkillDigests) {
			return errors.New("instance skill snapshot SHA-256 digest mismatch")
		}
	}

	decl, err := optionalMCP(dir)
	if err != nil {
		return fmt.Errorf("verify MCP snapshot: %w", err)
	}
	if (snapshot.MCPEnabled && decl.raw == nil) || decl.digest() != snapshot.MCPDigest ||
		!slices.Equal(decl.names, snapshot.MCPServerNames) {
		return errors.New("MCP snapshot declaration or SHA-256 digest mismatch")
	}
	return nil
}

func validateMCPDeclaration(def Definition, decl mcpDeclaration) error {
	if def.Resources.MCPEnabled && decl.raw == nil {
		return errors.New("enabled MCP requires an mcp.json declaration")
	}
	return nil
}

func optionalSkills(root *os.Root, private bool) (*os.Root, error) {
	skills, err := openDirectory(root, skillsDirectory, private)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return skills, err
}

func (s *Store) lockRoot(mode int) (*os.Root, *os.File, error) {
	root, err := openDirectory(nil, s.dir, true)
	if err != nil {
		return nil, nil, err
	}
	lock, err := root.Open(".")
	if err == nil {
		for {
			err = syscall.Flock(int(lock.Fd()), mode)
			if !errors.Is(err, syscall.EINTR) {
				break
			}
		}
		if err != nil {
			lock.Close()
		}
	}
	if err != nil {
		root.Close()
		return nil, nil, err
	}
	return root, lock, nil
}

func openDirectory(parent *os.Root, name string, private bool) (*os.Root, error) {
	lstat, open := os.Lstat, os.OpenRoot
	if parent != nil {
		lstat, open = parent.Lstat, parent.OpenRoot
	}
	info, err := lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || (private && info.Mode() != os.ModeDir|0o700) {
		if private {
			return nil, fmt.Errorf("%q must be a private 0700 directory without symlinks", name)
		}
		return nil, fmt.Errorf("%q must be a directory without symlinks", name)
	}
	root, err := open(name)
	if err != nil {
		return nil, err
	}
	if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, fmt.Errorf("directory %q changed while opening", name)
	}
	return root, nil
}

func openRegularFile(root *os.Root, name string, private bool) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !validRegularFile(info, private) {
		return nil, fmt.Errorf("%q must be a single-link regular file without symlinks%s", name, privateFileMode(private))
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if opened, err := file.Stat(); err != nil || !validRegularFile(opened, private) || !os.SameFile(info, opened) {
		file.Close()
		return nil, fmt.Errorf("file %q changed while opening", name)
	}
	return file, nil
}

func validRegularFile(info fs.FileInfo, private bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return info.Mode().IsRegular() && ok && stat.Nlink == 1 && (!private || info.Mode() == 0o600)
}

func privateFileMode(private bool) string {
	if private {
		return " with 0600 permissions"
	}
	return ""
}

func readJSONFile(root *os.Root, name string, private bool) ([]byte, error) {
	file, err := openRegularFile(root, name, private)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxJSONSize+1))
	if len(data) > maxJSONSize {
		return nil, fmt.Errorf("%q exceeds the 1 MiB JSON limit", name)
	}
	return data, err
}

func writePrivateFile(root *os.Root, name string, data []byte) error {
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Sync(), file.Close())
}

func requireMissing(root *os.Root, name string) error {
	_, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err == nil:
		return fs.ErrExist
	default:
		return err
	}
}

func stagingDir(parent *os.Root) (*os.Root, func(), error) {
	dir, err := os.MkdirTemp(parent.Name(), ".csm-stage-")
	if err != nil {
		return nil, nil, err
	}
	name := filepath.Base(dir)
	stage, err := openDirectory(parent, name, true)
	if err != nil {
		parent.RemoveAll(name)
		return nil, nil, err
	}
	return stage, func() {
		stage.Close()
		parent.RemoveAll(name)
	}, nil
}

func syncDirectory(root *os.Root, name string) error {
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
