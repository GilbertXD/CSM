package instance

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"unicode/utf8"
)

const (
	rulesDirectory = "rules"
	maxRuleBytes   = 256 << 10
	maxRulesBytes  = 4 << 20
	maxRulesFiles  = 256
)

func readRules(source, dest *os.Root, private bool) (map[string]string, error) {
	digests := make(map[string]string)
	empty := make(map[string]bool)
	bytesLeft := maxRulesBytes
	err := fs.WalkDir(source.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00\r\n") {
			return errors.New("invalid managed rule path")
		}
		for part := range strings.SplitSeq(name, "/") {
			if strings.HasPrefix(part, ".") {
				return errors.New("managed rule paths must exclude hidden names")
			}
		}
		if entry.IsDir() {
			if private {
				info, err := entry.Info()
				if err != nil || info.Mode() != os.ModeDir|0o700 {
					return errors.New("managed rule directories must have mode 0700")
				}
				empty[name] = true
			}
			return nil
		}
		ext := strings.ToLower(path.Ext(name))
		if !entry.Type().IsRegular() || ext != ".md" && ext != ".txt" {
			return errors.New("managed rules must be regular .md or .txt files")
		}
		if len(digests) >= maxRulesFiles {
			return errors.New("managed rules exceed the file count limit")
		}
		data, err := readBoundedText(source, name, private, min(bytesLeft, maxRuleBytes))
		if err != nil {
			return fmt.Errorf("read managed rule %q: %w", name, err)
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
	file, err := openRegularFile(root, name, private)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit || !utf8.Valid(data) {
		return nil, errors.New("text must be bounded UTF-8")
	}
	return data, nil
}
