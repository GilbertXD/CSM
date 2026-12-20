package resources

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/GilbertXD/CSM/sdk/go/cepp"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

// LoadedSnapshot holds verified content. It is safe to stage more than once.
type LoadedSnapshot struct {
	instructions  []byte
	rules, skills map[string][]byte
	mcp           []byte
	mcpEnabled    bool
}

// LoadSnapshot captures verified resources before any session files are
// written. A disabled MCP declaration is verified but will not be staged.
func LoadSnapshot(systemInstruction string, res cepp.ManagedResources) (LoadedSnapshot, error) {
	snapshot := LoadedSnapshot{mcpEnabled: res.MCPEnabled}
	if systemInstruction != "" {
		snapshot.instructions = []byte(systemInstruction)
	}
	if res.InstructionsFile != "" || res.InstructionsDigest != "" {
		data, err := VerifyFile(res.InstructionsFile, res.InstructionsDigest)
		if err != nil {
			return LoadedSnapshot{}, err
		}
		if string(data) != systemInstruction {
			return LoadedSnapshot{}, errors.New("system instruction differs from its verified snapshot")
		}
		snapshot.instructions = data
	}
	for _, tree := range []struct {
		path    string
		digests map[string]string
		files   *map[string][]byte
	}{
		{res.RulesDir, res.RuleDigests, &snapshot.rules},
		{res.SkillsDir, res.SkillDigests, &snapshot.skills},
	} {
		if tree.path != "" || len(tree.digests) != 0 {
			files := make(map[string][]byte)
			if err := walkVerifiedTree(tree.path, tree.digests, func(path string, data []byte) {
				files[path] = data
			}); err != nil {
				return LoadedSnapshot{}, err
			}
			*tree.files = files
		}
	}
	if res.MCPEnabled || res.MCPFile != "" || res.MCPDigest != "" || len(res.MCPServerNames) != 0 {
		data, err := VerifyFile(res.MCPFile, res.MCPDigest)
		if err != nil {
			return LoadedSnapshot{}, err
		}
		cfg, err := DecodeMCP(data)
		if err != nil {
			return LoadedSnapshot{}, err
		}
		names := slices.Clone(res.MCPServerNames)
		slices.Sort(names)
		if !slices.Equal(names, slices.Sorted(maps.Keys(cfg.Servers))) {
			return LoadedSnapshot{}, errors.New("MCP server names differ from the verified snapshot")
		}
		snapshot.mcp = data
	}
	return snapshot, nil
}

// StageLayout names entries relative to the new private staging directory.
// Empty fields use instructions.md, rules, skills and mcp.json respectively.
type StageLayout struct {
	InstructionsFile, RulesDir, SkillsDir, MCPFile string
}

// StagedPaths contains the staging directory and the populated resource paths.
type StagedPaths struct {
	Dir, InstructionsFile, RulesDir, SkillsDir, MCPFile string
}

// StageToSession writes a verified snapshot into a fresh private subdirectory
// of sessionDataDir. The caller owns cleanup after successful staging.
func StageToSession(snapshot LoadedSnapshot, sessionDataDir, workspace, instanceConfigDir string, layout StageLayout) (StagedPaths, error) {
	if sessionDataDir == "" {
		return StagedPaths{}, errors.New("session data directory is required")
	}
	for _, path := range []string{workspace, instanceConfigDir} {
		if path == "" {
			continue
		}
		overlap, err := isolation.PathOverlaps(sessionDataDir, path)
		if err != nil || overlap {
			return StagedPaths{}, errors.New("session data directory must be disjoint from workspace and instance configuration")
		}
	}
	info, err := os.Lstat(sessionDataDir)
	if err != nil || !hostfs.PrivateDir(sessionDataDir, info) {
		return StagedPaths{}, errors.New("session data directory must be a private 0700 directory")
	}
	root, err := os.OpenRoot(sessionDataDir)
	if err != nil {
		return StagedPaths{}, err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || opened.Mode() != info.Mode() {
		return StagedPaths{}, errors.New("session data directory changed while opening")
	}
	paths := StagedPaths{}
	type entry struct {
		name, fallback string
		data           []byte
		tree           map[string][]byte
		path           *string
	}
	entries := []entry{
		{layout.InstructionsFile, "instructions.md", snapshot.instructions, nil, &paths.InstructionsFile},
		{layout.RulesDir, "rules", nil, snapshot.rules, &paths.RulesDir},
		{layout.SkillsDir, "skills", nil, snapshot.skills, &paths.SkillsDir},
		{layout.MCPFile, "mcp.json", nil, nil, &paths.MCPFile},
	}
	if snapshot.mcpEnabled {
		entries[3].data = snapshot.mcp
	}
	name := "resources-" + rand.Text()
	paths.Dir = filepath.Join(sessionDataDir, name)
	var targets []string
	for i := range entries {
		e := &entries[i]
		if e.name == "" {
			e.name = e.fallback
		}
		if !cleanRelative(e.name) {
			return StagedPaths{}, errors.New("invalid staging layout path")
		}
		targets = append(targets, filepath.Join(paths.Dir, filepath.FromSlash(e.name)))
	}
	if err := isolation.ValidateNonOverlappingDirs(targets...); err != nil {
		return StagedPaths{}, err
	}
	if err := root.Mkdir(name, 0o700); err != nil {
		return StagedPaths{}, err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			_ = root.RemoveAll(name)
		}
	}()
	stage, err := root.OpenRoot(name)
	if err != nil {
		return StagedPaths{}, err
	}
	defer stage.Close()
	for _, e := range entries {
		switch {
		case e.tree != nil:
			if err := stage.MkdirAll(e.name, 0o700); err != nil {
				return StagedPaths{}, err
			}
			for _, child := range slices.Sorted(maps.Keys(e.tree)) {
				if err := stageFile(stage, filepath.Join(e.name, child), e.tree[child]); err != nil {
					return StagedPaths{}, err
				}
			}
		case e.data != nil:
			if err := stageFile(stage, e.name, e.data); err != nil {
				return StagedPaths{}, err
			}
		default:
			continue
		}
		*e.path = filepath.Join(paths.Dir, e.name)
	}
	succeeded = true
	return paths, nil
}

func stageFile(root *os.Root, path string, data []byte) error {
	if err := root.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeStable(root, path, data, 0o600)
}

// WriteStable publishes data atomically using a temporary file in the
// destination directory. The destination and its immediate parent must
// identify their entries directly. Group and other permissions are refused.
func WriteStable(path string, data []byte, perm os.FileMode) error {
	if perm != perm.Perm() || perm&0o077 != 0 {
		return errors.New("resource file permissions must be private")
	}
	parent := filepath.Dir(path)
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() {
		return errors.New("resource destination parent must be a directory")
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("resource destination directory changed while opening")
	}
	return writeStable(root, filepath.Base(path), data, perm)
}

func writeStable(root *os.Root, name string, data []byte, perm os.FileMode) error {
	checkTarget := func() error {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil && !hostfs.SingleAt(root, name, info) {
			return errors.New("resource destination must be a regular single-link file")
		}
		return err
	}
	if err := checkTarget(); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(name), ".resource-"+rand.Text())
	file, err := hostfs.OpenAt(root, tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = file.Write(data)
	if err == nil {
		err = file.Chmod(perm)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := checkTarget(); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}
