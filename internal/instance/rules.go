package instance

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/GilbertXD/CSM/sdk/go/hostfs"
)

const (
	rulesDirectory = "rules"
	maxRuleBytes   = 256 << 10
	maxRulesBytes  = 4 << 20
	maxRulesFiles  = 256
)

func validateRulePath(name string) error {
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00\r\n") {
		return errors.New("invalid managed rule path")
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(part, ".") {
			return errors.New("managed rule paths must exclude hidden names")
		}
	}

	return nil
}

// ValidateRule applies the same name, text and size limits before a rule
// is registered and when a set of rules is assembled for an executor.
func ValidateRule(name string, data []byte, count, total int) error {
	if err := validateRulePath(name); err != nil {
		return err
	}
	if ext := strings.ToLower(path.Ext(name)); ext != ".md" && ext != ".txt" {
		return errors.New("managed rules must be regular .md or .txt files")
	}
	if count > maxRulesFiles {
		return errors.New("managed rules exceed the file count limit")
	}
	if total > maxRulesBytes || len(data) > maxRuleBytes || !utf8.Valid(data) {
		return errors.New("managed rules require UTF-8, up to 256 KiB per file and 4 MiB in total")
	}
	return nil
}

func readRules(source, dest *os.Root, private bool) (map[string]string, error) {
	digests := make(map[string]string)
	empty := make(map[string]bool)
	bytesLeft := maxRulesBytes
	err := fs.WalkDir(source.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if entry.IsDir() {
			if err := validateRulePath(name); err != nil {
				return err
			}
			if private {
				info, err := source.Lstat(name)
				if err != nil || !hostfs.PrivateDir(filepath.Join(source.Name(), name), info) {
					return errors.New("managed rule directories must have mode 0700")
				}
				empty[name] = true
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return errors.New("managed rules must be regular .md or .txt files")
		}
		data, err := ReadResourceFile(source, name, private, int64(min(bytesLeft, maxRuleBytes)))
		if err != nil {
			return fmt.Errorf("read managed rule %q: %w", name, err)
		}
		if err := ValidateRule(name, data, len(digests)+1, maxRulesBytes-bytesLeft+len(data)); err != nil {
			return err
		}
		bytesLeft -= len(data)
		digests[name] = fmt.Sprintf("%x", sha256.Sum256(data))
		for parent := path.Dir(name); empty[parent]; parent = path.Dir(parent) {
			delete(empty, parent)
		}
		if dest != nil {
			if err := dest.MkdirAll(path.Dir(name), 0o700); err != nil {
				return err
			}
			return writePrivateFile(dest, name, data)
		}
		return nil
	})
	if err == nil && len(empty) != 0 {
		err = errors.New("rule snapshot has unexpected empty directories")
	}
	return digests, err
}

func readBoundedText(root *os.Root, name string, private bool, limit int) ([]byte, error) {
	data, err := ReadResourceFile(root, name, private, int64(limit))
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, errors.New("text must be bounded UTF-8")
	}
	return data, nil
}
