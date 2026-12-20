package storage

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// DiskUsage reports logical bytes, including retained evidence. Neither usage
// nor cleanup follows links into a project, a linked checkout or user data.
type DiskUsage struct {
	Bytes   int64 `json:"bytes"`
	Trees   int64 `json:"worktree_bytes"`
	Scratch int64 `json:"scratch_bytes"`
	Tasks   int64 `json:"task_bytes"`
	Results int64 `json:"result_bytes"`
}

func (s *Store) Usage(ctx context.Context, id string) (DiskUsage, error) {
	var u DiskUsage
	dir, err := s.RunDir(id)
	if err != nil {
		return u, err
	}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		n := info.Size()
		u.Bytes += n
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		top, _, _ := strings.Cut(rel, "/")
		switch top {
		case "trees":
			u.Trees += n
		case "scratch":
			u.Scratch += n
		case "tasks":
			u.Tasks += n
		case "results":
			u.Results += n
		}
		return nil
	})
	return u, err
}

// CacheScope is derived from recorded attempts and task bindings, not from
// adapter-controlled paths. Paths are relative to the parent Run directory.
type CacheScope struct {
	Logs     map[string]bool
	Sessions map[string]bool
}
type CacheFile struct {
	Path string `json:"path"`
	Size int64  `json:"bytes"`
	SHA  string `json:"sha256"`
}

func readCacheFile(root *os.Root, name string) (CacheFile, error) {
	f, err := root.Open(name)
	if err != nil {
		return CacheFile{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return CacheFile{name, n, fmt.Sprintf("%x", h.Sum(nil))}, err
}

func (s *Store) CacheFiles(ctx context.Context, id string, scope CacheScope) ([]CacheFile, error) {
	dir, err := s.RunDir(id)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var files []CacheFile
	// Start at the Run root so WalkDir also sees symlinks replacing "tasks"
	// or an executor's parent. Do not enter scratch, worktrees or evidence.
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if name != "." && name != "tasks" && !strings.HasPrefix(name, "tasks/") {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !utf8.ValidString(name) {
			return nil
		}
		if !scope.Logs[name] {
			// tasks/<id>/executors/<scope>/sessions/<environment>/...
			parts := strings.SplitN(name, "/", 6)
			if len(parts) != 6 || !scope.Sessions[strings.Join(parts[:5], "/")] {
				return nil
			}
		}
		item, err := readCacheFile(root, name)
		if err == nil {
			files = append(files, item)
		}
		return err
	})
	return files, err
}

// RemoveCache rechecks each file immediately before unlinking. Never remove a
// directory recursively: a late or unknown file must survive a stale preview.
func (s *Store) RemoveCache(ctx context.Context, id string, files []CacheFile) error {
	dir, err := s.RunDir(id)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Every component must still be a real directory or regular leaf.
		for path := file.Path; path != "."; path = filepath.Dir(path) {
			st, err := root.Lstat(path)
			if err != nil || (path == file.Path && !st.Mode().IsRegular()) || (path != file.Path && !st.IsDir()) {
				return fmt.Errorf("cache path changed: %q", file.Path)
			}
		}
		current, err := readCacheFile(root, file.Path)
		if err != nil || current != file {
			return fmt.Errorf("cache file changed: %q", file.Path)
		}
		if err := root.Remove(file.Path); err != nil {
			return err
		}
	}
	return nil
}
