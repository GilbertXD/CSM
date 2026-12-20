package instance

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/GilbertXD/CSM/internal/executor/registry"
	"github.com/GilbertXD/CSM/sdk/go/hostfs"
	"gopkg.in/yaml.v3"
)

const (
	skillsDirectory     = "skills"
	skillDocument       = "SKILL.md"
	maxFrontmatterBytes = 64 << 10
)

type skillTree struct {
	skills        []Skill
	digests       map[string]string
	documentNames map[string]bool
}

func readSkills(source, dest *os.Root, private bool, selected ...string) (skillTree, error) {
	tree := skillTree{skills: []Skill{}, digests: make(map[string]string), documentNames: make(map[string]bool)}
	if source == nil {
		return tree, nil
	}
	skills := make(map[string]*Skill)
	emptyDirs := make(map[string]bool)
	err := fs.WalkDir(source.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		skillName, relative, nested := strings.Cut(name, "/")
		if len(selected) > 0 && !slices.Contains(selected, skillName) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !safeSkillPath(name) {
			return fmt.Errorf("invalid skill path %q", name)
		}
		if entry.IsDir() {
			if private {
				info, err := source.Lstat(name)
				if err != nil {
					return err
				}
				if !hostfs.PrivateDir(filepath.Join(source.Name(), name), info) {
					return fmt.Errorf("skill directory %q requires 0700 permissions", name)
				}
				emptyDirs[name] = true
			}
			if !nested {
				skills[skillName] = &Skill{Name: skillName}
			}
			return nil
		}
		if !nested {
			return fmt.Errorf("skills/ must contain skill directories, found %q", name)
		}
		skill := skills[skillName]
		isDocument := relative == skillDocument
		digest, documentName, description, err := readSkillFile(source, dest, name, private, isDocument)
		if err != nil {
			return fmt.Errorf("invalid skill file %q: %w", name, err)
		}
		tree.digests[name] = digest
		for dir := path.Dir(name); emptyDirs[dir]; dir = path.Dir(dir) {
			delete(emptyDirs, dir)
		}
		skill.Files = append(skill.Files, relative)
		if isDocument {
			key := strings.ToLower(documentName)
			if tree.documentNames[key] {
				return resourceConflict{resource: "skill " + documentName}
			}
			tree.documentNames[key] = true
			skill.Description = description
		}
		return nil
	})
	if err != nil {
		return skillTree{}, err
	}
	if len(emptyDirs) != 0 {
		return skillTree{}, errors.New("skill snapshot contains an unexpected empty directory")
	}
	for _, name := range slices.Sorted(maps.Keys(skills)) {
		skill := skills[name]
		if skill.Description == "" {
			return skillTree{}, fmt.Errorf("skill %q is missing %s", name, skillDocument)
		}
		tree.skills = append(tree.skills, *skill)
	}
	return tree, nil
}

func safeSkillPath(name string) bool {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\\x00\r\n") {
		return false
	}
	skill, _, _ := strings.Cut(name, "/")
	if !registry.ValidName(skill) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

func readSkillFile(source, dest *os.Root, name string, private, document bool) (string, string, string, error) {
	input, err := openRegularFile(source, name, private)
	if err != nil {
		return "", "", "", err
	}
	defer input.Close()

	hash := sha256.New()
	var stream io.Reader = io.TeeReader(input, hash)
	var output *os.File
	if dest != nil {
		if err := dest.MkdirAll(path.Dir(name), 0o700); err != nil {
			return "", "", "", err
		}
		output, err = dest.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", "", "", err
		}
		defer output.Close()
		stream = io.TeeReader(stream, output)
	}

	var documentName, description string
	if document {
		documentName, description, err = SkillDescription(stream)
		if err != nil {
			return "", "", "", err
		}
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return "", "", "", err
	}
	if output != nil {
		if err := output.Sync(); err != nil {
			return "", "", "", err
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), documentName, description, nil
}

// SkillDescription validates the YAML header used for both import and assembly.
func SkillDescription(stream io.Reader) (string, string, error) {
	// The scanner can read beyond the frontmatter. The tee in the caller
	// includes those buffered bytes in the digest and any snapshot copy.
	scanner := bufio.NewScanner(io.LimitReader(stream, maxFrontmatterBytes))
	if !scanner.Scan() || strings.TrimRight(strings.TrimPrefix(scanner.Text(), "\uFEFF"), " \t") != "---" {
		return "", "", errors.New("SKILL.md requires YAML frontmatter")
	}
	var header bytes.Buffer
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimRight(line, " \t") == "---" {
			var metadata struct {
				Name        string `yaml:"name"`
				Description string `yaml:"description"`
			}
			if yaml.Unmarshal(header.Bytes(), &metadata) != nil || strings.TrimSpace(metadata.Name) == "" ||
				strings.TrimSpace(metadata.Description) == "" {
				return "", "", errors.New("SKILL.md frontmatter requires a name and description")
			}
			return strings.TrimSpace(metadata.Name), strings.TrimSpace(metadata.Description), nil
		}
		header.WriteString(line)
		header.WriteByte('\n')
	}
	return "", "", errors.New("SKILL.md frontmatter is missing its closing delimiter or exceeds 64 KiB")
}

func syncSkillDirectories(root *os.Root) error {
	return fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		return syncDirectory(root, name)
	})
}

func copySkillLayer(source, dest *os.Root, private bool, names map[string]bool, selected []string) (skillTree, error) {
	entries, err := fs.ReadDir(source.FS(), ".")
	if err != nil {
		return skillTree{}, err
	}
	for _, entry := range entries {
		if len(selected) > 0 && !slices.Contains(selected, entry.Name()) {
			continue
		}
		key := "dir:" + strings.ToLower(entry.Name())
		if entry.IsDir() && names[key] {
			return skillTree{}, resourceConflict{resource: "skill " + entry.Name()}
		}
		names[key] = true
	}
	tree, err := readSkills(source, dest, private, selected...)
	if err != nil {
		return skillTree{}, err
	}
	for _, s := range selected {
		if tree.digests[s+"/"+skillDocument] == "" {
			return skillTree{}, fmt.Errorf("missing selected skill %q", s)
		}
	}
	for name := range tree.documentNames {
		key := "name:" + name
		if names[key] {
			return skillTree{}, resourceConflict{resource: "skill " + name}
		}
		names[key] = true
	}
	return tree, nil
}
