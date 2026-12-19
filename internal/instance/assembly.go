package instance

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/internal/executor"
	"github.com/GilbertXD/CSM/internal/executor/registry"
)

const (
	promptFileName       = "prompt.md"
	instructionsFileName = "instructions.md"
	assemblyFileName     = "assembly.json"
	maxInstructionBytes  = 256 << 10
)

var ErrResourceConflict = errors.New("managed resource conflict")

type resourceConflict struct{ resource string }

func (e resourceConflict) Error() string {
	return fmt.Sprintf("%v: duplicate %s", ErrResourceConflict, e.resource)
}
func (e resourceConflict) Unwrap() error     { return ErrResourceConflict }
func (e resourceConflict) ErrorCode() string { return "resource_conflict" }

func (in RunAssemblyInput) IsZero() bool {
	return in.Instructions == "" && in.RulesDir == "" && in.SkillsDir == "" && in.MCPFile == "" && len(in.Skills) == 0
}

type RunAssemblyInput struct {
	Skills       []string
	Instructions string
	RulesDir     string
	SkillsDir    string
	MCPFile      string
}

type assemblyFile struct {
	SHA256 string   `json:"sha256"`
	Layers []string `json:"layers"`
}

type assemblyManifest struct {
	SchemaVersion int                     `json:"schema_version"`
	Instance      string                  `json:"instance,omitempty"`
	Files         map[string]assemblyFile `json:"files"`
	MCPServers    map[string]string       `json:"mcp_servers,omitempty"`
}

// LoadSystemInstruction reads a prompt source without following links. The
// same text limit applies to an inline instruction and to the combined result.
func LoadSystemInstruction(inline, file string) (string, error) {
	if inline != "" && file != "" {
		return "", errors.New("choose one system instruction source")
	}
	if file != "" {
		parent, err := os.OpenRoot(filepath.Dir(file))
		if err != nil {
			return "", err
		}
		defer parent.Close()
		data, err := readBoundedText(parent, filepath.Base(file), false, maxInstructionBytes)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(string(data)) == "" {
			return "", errors.New("instruction file must contain nonblank text")
		}
		return string(data), nil
	}
	if len(inline) > maxInstructionBytes || !utf8.ValidString(inline) || (inline != "" && strings.TrimSpace(inline) == "") {
		return "", errors.New("instructions must be nonblank UTF-8 of at most 256 KiB")
	}
	return inline, nil
}

func readPrompt(dir *os.Root, enabled bool) (string, error) {
	if !enabled {
		if err := requireMissing(dir, promptFileName); err != nil {
			return "", errors.New("unexpected prompt.md in an instance with system instructions disabled")
		}
		return "", nil
	}
	data, err := readBoundedText(dir, promptFileName, true, maxInstructionBytes)
	if err != nil {
		return "", fmt.Errorf("read instance prompt.md: %w", err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return "", errors.New("enabled prompt.md must contain nonblank text")
	}
	return string(data), nil
}

// AssembleRun publishes the enabled Instance resources and temporary Run
// resources under a prepared private config directory while the caller holds
// its run lock. A nil instance supplies Run resources only.
func AssembleRun(configDir string, instance *Instance, input RunAssemblyInput, reg registry.Registration, auth registry.AuthSelector) (ResourceSnapshot, error) {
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
	if err := checkAssemblyEntries(dest, nil); err != nil {
		return ResourceSnapshot{}, err
	}
	stage, release, err := stagingDir(dest)
	if err != nil {
		return ResourceSnapshot{}, err
	}
	defer release()

	return assemble(configDir, dest, stage, instance, input, reg, auth)
}

// PreviewRun walks the same sources and computes the same manifest as AssembleRun.
// A nil stage suppresses directory creation, writes, and publication.
func PreviewRun(instance *Instance, input RunAssemblyInput, reg registry.Registration, auth registry.AuthSelector) (ResourceSnapshot, error) {
	return assemble("", nil, nil, instance, input, reg, auth)
}

func assemble(configDir string, dest, stage *os.Root, instance *Instance, input RunAssemblyInput, reg registry.Registration, auth registry.AuthSelector) (ResourceSnapshot, error) {
	if instance != nil && (instance.root == nil || instance.def.Executor != reg.Name) {
		return ResourceSnapshot{}, errors.New("assembly requires an open instance of the selected executor")
	}
	if _, err := LoadSystemInstruction(input.Instructions, ""); err != nil {
		return ResourceSnapshot{}, err
	}
	manifest := assemblyManifest{SchemaVersion: 1, Files: make(map[string]assemblyFile)}
	var prompts, promptLayers []string
	var baseline mcpDeclaration
	var baselineEnabled bool
	if instance != nil {
		manifest.Instance = instance.def.Name
		baseline, baselineEnabled = instance.mcp, instance.def.Resources.MCPEnabled
		if instance.def.Resources.PromptEnabled {
			prompts, promptLayers = append(prompts, instance.prompt), append(promptLayers, "instance")
		}
	}
	if input.Instructions != "" {
		prompts, promptLayers = append(prompts, input.Instructions), append(promptLayers, "run")
	}
	runMCP, err := readCreateMCP(input.MCPFile)
	if err != nil {
		return ResourceSnapshot{}, err
	}
	mcp, mcpLayers, enabled, err := mergeMCP(baseline, runMCP, baselineEnabled)
	if err != nil {
		return ResourceSnapshot{}, err
	}
	if err := validateMCPEnvironment(mcp, reg.EnvironmentContract, auth); err != nil {
		return ResourceSnapshot{}, err
	}
	policyResources := executor.ManagedResources{MCPEnabled: enabled}
	if mcp.raw != nil {
		policyResources.MCPFile = mcpFileName
	}
	if len(prompts) > 0 {
		policyResources.InstructionsFile = instructionsFileName
	}
	if input.RulesDir != "" {
		policyResources.RulesDir = rulesDirectory
	}
	if input.SkillsDir != "" || instance != nil && instance.def.Resources.SkillsEnabled {
		policyResources.SkillsDir = skillsDirectory
	}
	if err := executor.ValidatePolicy(reg.Capabilities, executor.Policy{}, policyResources); err != nil {
		return ResourceSnapshot{}, err
	}

	var snapshot ResourceSnapshot
	if len(prompts) > 0 {
		text, err := LoadSystemInstruction(strings.Join(prompts, "\n\n"), "")
		if err != nil {
			return ResourceSnapshot{}, err
		}
		data := []byte(text)
		if err := stageFile(stage, instructionsFileName, data); err != nil {
			return ResourceSnapshot{}, err
		}
		snapshot.InstructionsFile, snapshot.InstructionsDigest = filepath.Join(configDir, instructionsFileName), digestBytes(data)
		manifest.Files[instructionsFileName] = assemblyFile{SHA256: snapshot.InstructionsDigest, Layers: promptLayers}
	}
	if input.RulesDir != "" {
		digests, err := assembleRules(stage, input.RulesDir)
		if err != nil {
			return ResourceSnapshot{}, err
		}
		snapshot.RulesDir, snapshot.RuleDigests = filepath.Join(configDir, rulesDirectory), digests
		recordDigests(manifest.Files, rulesDirectory, "run", digests)
	}
	if policyResources.SkillsDir != "" {
		digests, err := assembleSkills(stage, instance, input.SkillsDir, input.Skills, manifest.Files)
		if err != nil {
			return ResourceSnapshot{}, err
		}
		snapshot.SkillsDir, snapshot.SkillDigests = filepath.Join(configDir, skillsDirectory), digests
	}
	if mcp.raw != nil {
		if err := stageFile(stage, mcpFileName, mcp.raw); err != nil {
			return ResourceSnapshot{}, err
		}
		snapshot.MCPFile, snapshot.MCPDigest = filepath.Join(configDir, mcpFileName), mcp.digest()
		snapshot.MCPEnabled, snapshot.MCPServerNames = enabled, mcp.names
		if enabled {
			for _, server := range mcp.config.Servers {
				snapshot.MCPTransports = append(snapshot.MCPTransports, server.Transport)
			}
			slices.Sort(snapshot.MCPTransports)
			snapshot.MCPTransports = slices.Compact(snapshot.MCPTransports)
		}
		manifest.MCPServers = mcpLayers
		manifest.Files[mcpFileName] = assemblyFile{SHA256: snapshot.MCPDigest, Layers: declarationLayers(mcpLayers, baseline, runMCP)}
	}
	data, err := json.Marshal(manifest)
	if err != nil || len(data) > maxJSONSize {
		return ResourceSnapshot{}, errors.New("assembly manifest exceeds the JSON limit or could not be encoded")
	}
	if err := stageFile(stage, assemblyFileName, data); err != nil {
		return ResourceSnapshot{}, err
	}
	snapshot.AssemblyDigest = digestBytes(data)
	if stage == nil {
		return snapshot, nil
	}
	if err := publishAssembly(dest, stage, snapshotNames(snapshot)); err != nil {
		return ResourceSnapshot{}, err
	}
	return snapshot, nil
}

func stageFile(stage *os.Root, name string, data []byte) error {
	if stage == nil {
		return nil
	}
	return writePrivateFile(stage, name, data)
}

// StageForMerge copies selected run inputs into a fresh staging directory
// before registered resources are added. Apply the same file, link and
// selection checks as final assembly. Keys are relative to the stage root.
func (in RunAssemblyInput) StageForMerge(stage *os.Root) (map[string]string, map[string]MCPServer, error) {
	files := map[string]assemblyFile{}
	if in.SkillsDir != "" {
		if _, err := assembleSkills(stage, nil, in.SkillsDir, in.Skills, files); err != nil {
			return nil, nil, err
		}
	}
	if in.RulesDir != "" {
		rules, err := assembleRules(stage, in.RulesDir)
		if err != nil {
			return nil, nil, err
		}
		recordDigests(files, rulesDirectory, "run", rules)
	}
	mcp, err := readCreateMCP(in.MCPFile)
	if err != nil {
		return nil, nil, err
	}
	digests := make(map[string]string, len(files))
	for name, f := range files {
		digests[name] = f.SHA256
	}
	return digests, mcp.config.Servers, nil
}

func assembleRules(stage *os.Root, source string) (map[string]string, error) {
	src, err := openDirectory(nil, source, false)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	if stage == nil {
		return readRules(src, nil, false)
	}
	if err := stage.Mkdir(rulesDirectory, 0o700); err != nil {
		return nil, err
	}
	dest, err := openDirectory(stage, rulesDirectory, true)
	if err != nil {
		return nil, err
	}
	defer dest.Close()
	digests, err := readRules(src, dest, false)
	return digests, errors.Join(err, syncSkillDirectories(dest))
}

func assembleSkills(stage *os.Root, instance *Instance, runSource string, selected []string, files map[string]assemblyFile) (map[string]string, error) {
	var dest *os.Root
	var err error
	if stage != nil {
		if err := stage.Mkdir(skillsDirectory, 0o700); err != nil {
			return nil, err
		}
		dest, err = openDirectory(stage, skillsDirectory, true)
		if err != nil {
			return nil, err
		}
		defer dest.Close()
	}
	digests := make(map[string]string)
	names := make(map[string]bool)
	for _, layer := range []string{"instance", "run"} {
		var source *os.Root
		if layer == "instance" && instance != nil && instance.def.Resources.SkillsEnabled {
			source, err = optionalSkills(instance.root, true)
		}
		if layer == "run" && runSource != "" {
			source, err = openDirectory(nil, runSource, false)
		}
		if err != nil {
			return nil, err
		}
		if source == nil {
			continue
		}
		var filter []string
		if layer == "run" {
			filter = selected
		}
		tree, err := copySkillLayer(source, dest, layer == "instance", names, filter)
		source.Close()
		if err != nil {
			return nil, err
		}
		recordDigests(files, skillsDirectory, layer, tree.digests)
		maps.Copy(digests, tree.digests)
	}
	if dest == nil {
		return digests, nil
	}
	return digests, syncSkillDirectories(dest)
}

func recordDigests(files map[string]assemblyFile, directory, layer string, digests map[string]string) {
	for name, digest := range digests {
		files[directory+"/"+name] = assemblyFile{SHA256: digest, Layers: []string{layer}}
	}
}

func mergeMCP(base, run mcpDeclaration, baseEnabled bool) (mcpDeclaration, map[string]string, bool, error) {
	layers := make(map[string]string)
	for _, name := range base.names {
		if _, duplicate := run.config.Servers[name]; duplicate {
			return mcpDeclaration{}, nil, false, resourceConflict{resource: "MCP server " + name}
		}
	}
	for _, name := range run.names {
		layers[name] = "run"
	}
	if run.raw != nil && (!baseEnabled || base.raw == nil) {
		return run, layers, true, nil
	}
	for _, name := range base.names {
		layers[name] = "instance"
	}
	if run.raw == nil {
		return base, layers, baseEnabled, nil
	}
	servers := maps.Clone(base.config.Servers)
	maps.Copy(servers, run.config.Servers)
	data, err := json.Marshal(MCPConfig{SchemaVersion: mcpSchemaVersion, Servers: servers})
	if err != nil || len(data) > maxJSONSize {
		return mcpDeclaration{}, nil, false, errors.New("merged MCP declaration exceeds the JSON limit or could not be encoded")
	}
	cfg, err := DecodeMCP(data)
	return mcpDeclaration{config: cfg, raw: data, names: slices.Sorted(maps.Keys(cfg.Servers))}, layers, true, err
}

func declarationLayers(names map[string]string, base, run mcpDeclaration) []string {
	var layers []string
	if slices.Contains(slices.Collect(maps.Values(names)), "instance") || base.raw != nil && run.raw == nil {
		layers = append(layers, "instance")
	}
	if run.raw != nil {
		layers = append(layers, "run")
	}
	return layers
}

func digestBytes(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func snapshotNames(snapshot ResourceSnapshot) []string {
	var names []string
	for _, entry := range []struct {
		path string
		ok   bool
	}{
		{instructionsFileName, snapshot.InstructionsFile != ""}, {rulesDirectory, snapshot.RulesDir != ""},
		{skillsDirectory, snapshot.SkillsDir != ""}, {mcpFileName, snapshot.MCPFile != ""},
		{assemblyFileName, snapshot.AssemblyDigest != ""},
	} {
		if entry.ok {
			names = append(names, entry.path)
		}
	}
	return names
}

func checkAssemblyEntries(root *os.Root, expected []string) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	if len(entries) != len(expected) {
		return errors.New("executor config directory contains unexpected or missing assembly entries")
	}
	for _, entry := range entries {
		if !slices.Contains(expected, entry.Name()) {
			return fmt.Errorf("unexpected executor config entry %q", entry.Name())
		}
	}
	return nil
}

func publishAssembly(dest, stage *os.Root, names []string) (err error) {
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
	for _, name := range names {
		if err := requireMissing(dest, name); err != nil {
			return err
		}
		if err := dest.Rename(filepath.Join(filepath.Base(stage.Name()), name), name); err != nil {
			return err
		}
		published = append(published, name)
	}
	return syncDirectory(dest, ".")
}

// ReadSnapshotInstruction returns the pinned instruction text from the
// run-local directory. Callers pass an empty value for an instruction-free run.
func ReadSnapshotInstruction(configDir string, snapshot ResourceSnapshot) (string, error) {
	if snapshot.InstructionsFile == "" && snapshot.InstructionsDigest == "" {
		return "", nil
	}
	dir, err := openDirectory(nil, configDir, true)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	return verifyInstructions(dir, snapshot)
}

func verifyInstructions(dir *os.Root, snapshot ResourceSnapshot) (string, error) {
	if snapshot.InstructionsFile == "" {
		if snapshot.InstructionsDigest != "" {
			return "", errors.New("instruction digest requires its snapshot file")
		}
		return "", nil
	}
	path, err := filepath.Abs(dir.Name())
	if err != nil || snapshot.InstructionsFile != filepath.Join(path, instructionsFileName) {
		return "", errors.New("invalid instruction snapshot path")
	}
	data, err := readBoundedText(dir, instructionsFileName, true, maxInstructionBytes)
	if err != nil || digestBytes(data) != snapshot.InstructionsDigest {
		return "", errors.New("instruction snapshot digest mismatch or invalid file")
	}
	return string(data), nil
}

// VerifySnapshot validates a run-local snapshot without opening the original
// Instance definition or the Run's temporary resource sources.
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
		return err
	}
	defer dir.Close()
	want := snapshotNames(snapshot)
	if err := checkAssemblyEntries(dir, want); err != nil {
		return err
	}
	if len(want) > 0 && snapshot.AssemblyDigest == "" {
		return errors.New("resource snapshot requires an assembly manifest")
	}
	if _, err := verifyInstructions(dir, snapshot); err != nil {
		return err
	}
	expectedDigests := make(map[string]string)
	if snapshot.InstructionsFile != "" {
		expectedDigests[instructionsFileName] = snapshot.InstructionsDigest
	}
	for _, tree := range []struct {
		name, path string
		digests    map[string]string
	}{{skillsDirectory, snapshot.SkillsDir, snapshot.SkillDigests}, {rulesDirectory, snapshot.RulesDir, snapshot.RuleDigests}} {
		if tree.path == "" && len(tree.digests) == 0 {
			continue
		}
		if tree.path != filepath.Join(configDir, tree.name) {
			return fmt.Errorf("invalid %s snapshot path", tree.name)
		}
		if err := verifyResourceTree(dir, tree.name, tree.digests); err != nil {
			return err
		}
		for name, digest := range tree.digests {
			expectedDigests[tree.name+"/"+name] = digest
		}
	}
	decl, err := optionalMCP(dir)
	if err != nil {
		return fmt.Errorf("verify MCP snapshot: %w", err)
	}
	if (snapshot.MCPEnabled && decl.raw == nil) || decl.digest() != snapshot.MCPDigest || !slices.Equal(decl.names, snapshot.MCPServerNames) ||
		(snapshot.MCPFile != "" && snapshot.MCPFile != filepath.Join(configDir, mcpFileName)) ||
		(decl.raw != nil) != (snapshot.MCPFile != "") {
		return errors.New("MCP snapshot declaration or SHA-256 digest mismatch")
	}
	if snapshot.MCPFile != "" {
		expectedDigests[mcpFileName] = snapshot.MCPDigest
	}
	if snapshot.AssemblyDigest == "" {
		return nil
	}
	data, err := readJSONFile(dir, assemblyFileName, true)
	if err != nil || digestBytes(data) != snapshot.AssemblyDigest {
		return errors.New("assembly manifest digest mismatch or invalid file")
	}
	return verifyAssemblyManifest(data, expectedDigests, snapshot.MCPServerNames)
}

func verifyResourceTree(dir *os.Root, name string, want map[string]string) error {
	root, err := openDirectory(dir, name, true)
	if err != nil {
		return err
	}
	defer root.Close()
	var digests map[string]string
	if name == skillsDirectory {
		var tree skillTree
		tree, err = readSkills(root, nil, true)
		digests = tree.digests
	} else {
		digests, err = readRules(root, nil, true)
	}
	if err != nil {
		return err
	}
	if !maps.Equal(digests, want) {
		return fmt.Errorf("%s snapshot SHA-256 digest mismatch", name)
	}
	return nil
}

func verifyAssemblyManifest(data []byte, expected map[string]string, servers []string) error {
	var manifest assemblyManifest
	if registry.DecodeConfig(data, &manifest) != nil || manifest.SchemaVersion != 1 || manifest.Files == nil ||
		len(manifest.Files) != len(expected) || len(manifest.MCPServers) != len(servers) ||
		manifest.Instance != "" && !registry.ValidName(manifest.Instance) {
		return errors.New("invalid assembly manifest")
	}
	validLayer := func(layer string) bool {
		return layer == "run" || layer == "instance" && manifest.Instance != ""
	}
	for name, digest := range expected {
		entry, exists := manifest.Files[name]
		if !exists || entry.SHA256 != digest || len(entry.Layers) == 0 || len(entry.Layers) > 2 ||
			!slices.IsSorted(entry.Layers) || (len(entry.Layers) == 2 && entry.Layers[0] == entry.Layers[1]) {
			return errors.New("assembly manifest does not match pinned resource digests")
		}
		for _, layer := range entry.Layers {
			if !validLayer(layer) || strings.HasPrefix(name, rulesDirectory+"/") && layer != "run" {
				return errors.New("invalid assembly layer provenance")
			}
		}
	}
	for _, server := range servers {
		layer := manifest.MCPServers[server]
		if !validLayer(layer) || !slices.Contains(manifest.Files[mcpFileName].Layers, layer) {
			return errors.New("invalid MCP assembly provenance")
		}
	}
	return nil
}
