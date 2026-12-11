package resources

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/GilbertXD/CSM/sdk/go/isolation"
)

const maxFileSize = 8 << 20

// VerifyFile returns the bytes of a regular file matching a SHA-256 digest.
func VerifyFile(path, expectedSHA256 string) ([]byte, error) {
	file, err := isolation.OpenNoFollowRegular(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return verifiedBytes(file, expectedSHA256)
}

func verifiedBytes(file *os.File, digest string) ([]byte, error) {
	expected, err := hex.DecodeString(digest)
	if err != nil || len(expected) != sha256.Size || digest != strings.ToLower(digest) {
		return nil, errors.New("expected a lowercase SHA-256 hex digest")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileSize {
		return nil, errors.New("managed resource exceeds size limit")
	}
	if sha256.Sum256(data) != [sha256.Size]byte(expected) {
		return nil, errors.New("managed resource SHA-256 digest mismatch")
	}
	return data, nil
}

// VerifyTree requires an exact set of files identified by slash-separated
// relative paths and their digests. Empty directories are allowed.
func VerifyTree(dir string, expected map[string]string) error {
	return walkVerifiedTree(dir, expected, func(_ string, _ []byte) {})
}

func walkVerifiedTree(dir string, expected map[string]string, visit func(string, []byte)) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("managed snapshot must be a directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	found := 0
	err = verifyDirectory(root, info, "", expected, func(path string, data []byte) {
		found++
		visit(path, data)
	})
	if err == nil && found != len(expected) {
		return errors.New("managed snapshot is missing a verified file")
	}
	return err
}

func verifyDirectory(root *os.Root, info os.FileInfo, prefix string, expected map[string]string, visit func(string, []byte)) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("managed snapshot directory changed while opening")
	}
	for {
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if e := verifyEntry(root, entry, prefix+entry.Name(), expected, visit); e != nil {
				return e
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func verifyEntry(root *os.Root, entry fs.DirEntry, path string, expected map[string]string, visit func(string, []byte)) error {
	name := entry.Name()
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if info.IsDir() && entry.IsDir() {
		child, err := root.OpenRoot(name)
		if err != nil {
			return err
		}
		defer child.Close()
		return verifyDirectory(child, info, path+"/", expected, visit)
	}
	digest, ok := expected[path]
	if !ok || !entry.Type().IsRegular() || !singleLink(info) {
		return fmt.Errorf("unexpected managed resource entry %q", path)
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !singleLink(opened) || !os.SameFile(info, opened) {
		return errors.New("managed resource changed while opening")
	}
	data, err := verifiedBytes(file, digest)
	if err != nil {
		return fmt.Errorf("verify %q: %w", path, err)
	}
	visit(path, data)
	return nil
}

func singleLink(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && stat.Nlink == 1
}

func cleanRelative(path string) bool {
	return fs.ValidPath(path) && path != "." && filepath.IsLocal(path)
}
